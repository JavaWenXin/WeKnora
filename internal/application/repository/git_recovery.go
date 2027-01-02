package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type gitRecovery struct {
	TaskID     string `gorm:"primaryKey"`
	LeaseUntil *time.Time
	CursorJSON string `gorm:"column:cursor_json"`
	Digest     string
}

func (gitRecovery) TableName() string { return "git_recovery" }

func gitCheckpointRow(task *types.GitPreviewTask, c types.GitCheckpoint) (gitRecovery, error) {
	data, err := c.Cursor().ToJSON()
	if err != nil {
		return gitRecovery{}, err
	}
	return gitRecovery{TaskID: task.ID, CursorJSON: string(data), Digest: gitChangeDigest(task.ScopeDigest, -1, string(data))}, nil
}

func initGitCheckpoint(tx *gorm.DB, p *types.GitPreview, task *types.GitPreviewTask) error {
	row, err := gitCheckpointRow(task, types.GitCheckpoint{TaskID: task.ID, SHA: p.SHA, RulesDigest: p.RulesDigest, BindingVersion: p.BindingVersion})
	if err != nil {
		return err
	}
	until := time.Now().UTC().Add(GitLeaseDuration)
	row.LeaseUntil = &until
	return tx.Create(&row).Error
}

func (r *DataSourceRepository) LoadGitCheckpoint(ctx context.Context, p *types.GitPreview, task *types.GitPreviewTask) (types.GitCheckpoint, error) {
	var c types.GitCheckpoint
	err := r.gitCheckpoint(ctx, p, task, func(current types.GitCheckpoint) (types.GitCheckpoint, error) { c = current; return current, nil })
	return c, err
}

func (r *DataSourceRepository) SaveGitCheckpoint(ctx context.Context, p *types.GitPreview, task *types.GitPreviewTask, cursor *types.SyncCursor) error {
	next, err := types.ParseGitCheckpoint(cursor)
	if err != nil {
		return err
	}
	return r.gitCheckpoint(ctx, p, task, func(current types.GitCheckpoint) (types.GitCheckpoint, error) {
		if next.NextOrdinal < current.NextOrdinal {
			return current, types.ErrGitClaimInvalid
		}
		current.NextOrdinal = next.NextOrdinal
		if next != current {
			return current, types.ErrGitClaimInvalid
		}
		return next, nil
	})
}

func (r *DataSourceRepository) gitCheckpoint(ctx context.Context, p *types.GitPreview, task *types.GitPreviewTask, advance func(types.GitCheckpoint) (types.GitCheckpoint, error)) error {
	if p == nil || task == nil {
		return types.ErrGitClaimInvalid
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
		if err != nil {
			return err
		}
		a, err := authorizeGitPublication(ctx, tx, ds, task.ID)
		if err != nil {
			return err
		}
		if a.ID != p.ID || a.UserID != p.UserID || a.SHA != p.SHA || a.BindingVersion != p.BindingVersion || a.task.Generation != task.Generation || a.task.ScopeDigest != task.ScopeDigest || a.task.ChangeCount != task.ChangeCount {
			return types.ErrGitClaimInvalid
		}
		var row gitRecovery
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("task_id=?", task.ID).Take(&row).Error
		if err != nil {
			return err
		}
		var cursor types.SyncCursor
		if row.Digest != gitChangeDigest(a.task.ScopeDigest, -1, row.CursorJSON) || json.Unmarshal([]byte(row.CursorJSON), &cursor) != nil {
			return types.ErrGitPreviewInvalid
		}
		current, err := types.ParseGitCheckpoint(&cursor)
		if err != nil || current.TaskID != task.ID || current.SHA != a.SHA || current.BindingVersion != a.BindingVersion || current.NextOrdinal > task.ChangeCount || p.RulesDigest != "" && p.RulesDigest != current.RulesDigest {
			return types.ErrGitPreviewInvalid
		}
		next, err := advance(current)
		if err != nil {
			return err
		}
		if next.NextOrdinal > task.ChangeCount {
			return types.ErrGitClaimInvalid
		}
		start := current.NextOrdinal
		if next == current {
			start = 0
		}
		if next.NextOrdinal > start {
			var n int64
			if err := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal>=? AND ordinal<? AND status IN ?", task.ID, start, next.NextOrdinal, []string{"completed", "skipped"}).Count(&n).Error; err != nil {
				return err
			}
			if n != int64(next.NextOrdinal-start) {
				return types.ErrGitClaimInvalid
			}
		}
		if next == current {
			return nil
		}
		updated, err := gitCheckpointRow(a.task, next)
		if err != nil {
			return err
		}
		return gitCAS(tx.Model(&row).Where("digest=?", row.Digest).Updates(map[string]any{"cursor_json": updated.CursorJSON, "digest": updated.Digest, "progressed_at": time.Now().UTC()}))
	})
}

func recordGitAttempt(tx *gorm.DB, task string, ordinal int) error {
	if err := gitCAS(tx.Exec(`INSERT INTO git_publish_attempts(task_id,ordinal,generation,attempt,knowledge_id,intent_id,status,reason)
 SELECT r.task_id,r.ordinal,t.generation,r.attempt,r.knowledge_id,r.intent_id,r.status,r.reason
 FROM git_publish_results r JOIN git_preview_tasks t ON r.task_id=t.id WHERE r.task_id=? AND r.ordinal=?`, task, ordinal)); err != nil {
		return err
	}
	return touchGitProgress(tx, task)
}

var ErrGitCheckpoint = errors.New("git checkpoint failed")

func touchGitProgress(tx *gorm.DB, task string) error {
	if err := tx.Model(&gitRecovery{}).Where("task_id=?", task).Update("progressed_at", time.Now().UTC()).Error; err != nil {
		return errors.Join(ErrGitCheckpoint, err)
	}
	return nil
}

const GitLeaseDuration = 2 * time.Minute

func checkGitLease(tx *gorm.DB, id string, generation int) error {
	if generation <= 0 {
		return types.ErrGitClaimInvalid
	}
	var owner struct{ ID string }
	err := tx.Table("git_preview_tasks t").Select("t.id").Joins("JOIN git_recovery r ON r.task_id=t.id").Where("t.id=? AND t.status='running' AND t.generation=? AND r.lease_until>?", id, generation, time.Now().UTC()).Clauses(clause.Locking{Strength: "SHARE"}).Take(&owner).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return types.ErrGitClaimInvalid
	}
	return err
}

func (r *DataSourceRepository) RenewGitLease(ctx context.Context, id string, generation int) error {
	now := time.Now().UTC()
	return gitCAS(r.db.WithContext(ctx).Model(&gitRecovery{}).Where("task_id=? AND lease_until>? AND EXISTS (SELECT 1 FROM git_preview_tasks WHERE id=? AND generation=? AND status='running')", id, now, id, generation).Update("lease_until", now.Add(GitLeaseDuration)))
}

// 未写入的占用没有结果意图，须按同一路径核对可释放的明细。
func pendingGitClaim(db *gorm.DB) string {
	samePath := "CASE WHEN json_valid(gr.change_data) THEN json_extract(gr.change_data,'$.path') END=gp.path"
	if db.Dialector.Name() == "postgres" {
		samePath = "gr.path_digest=encode(sha256(convert_to(gp.path,'UTF8')),'hex')"
	}
	return `gp.intent_id<>'' AND (
 EXISTS (SELECT 1 FROM git_publish_results gr WHERE gr.task_id=gp.task_id AND gr.intent_id=gp.intent_id AND gr.status IN ('submitted','processing'))
 OR (NOT EXISTS (SELECT 1 FROM git_publish_results gr WHERE gr.task_id=gp.task_id AND gr.intent_id=gp.intent_id)
 AND EXISTS (SELECT 1 FROM git_publish_results gr WHERE gr.task_id=gp.task_id AND gr.intent_id='' AND gr.attempt=0
 AND (gr.status='queued' OR (gr.status='failed' AND gr.reason='task_invalid')) AND ` + samePath + `)))`
}

// 先在数据库中撤销过期执行权，再在事务外投递。投递中断后可再次认领。
func (r *DataSourceRepository) ReserveGitRecoveries(ctx context.Context) ([]types.GitPreviewTask, error) {
	db := r.db.WithContext(ctx)
	now := time.Now().UTC()
	var candidates []types.GitPreviewTask
	activeOrBlocked := `t.publication_version=1 AND (t.status IN ? OR (t.status IN ('failed','partial') AND EXISTS (
 SELECT 1 FROM git_publications gp WHERE gp.task_id=t.id AND ` + pendingGitClaim(db) + `)))`
	err := db.Table("git_preview_tasks t").Select("t.id,t.generation,t.status").
		Joins("JOIN git_previews p ON p.id=t.preview_id AND p.consumed_at IS NOT NULL").
		Joins("LEFT JOIN git_recovery r ON r.task_id=t.id").
		Where(activeOrBlocked, []string{"queued", "running", "processing"}).
		Where("r.lease_until<=? OR (r.lease_until IS NULL AND t.created_at<=?)", now, now.Add(-GitLeaseDuration)).
		Order("COALESCE(r.lease_until,t.created_at),t.id").Limit(32).Find(&candidates).Error
	if err != nil {
		return nil, err
	}
	var reserved []types.GitPreviewTask
	var scanErr error
	for _, t := range candidates {
		blocked := false
		err = db.Transaction(func(tx *gorm.DB) error {
			if t.Status == "failed" || t.Status == "partial" {
				if err := checkGitRecoveryAccess(ctx, tx, t.ID); err != nil {
					if !errors.Is(err, types.ErrGitClaimInvalid) && !errors.Is(err, types.ErrGitPreviewInvalid) && !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, datasource.ErrDataSourceNotFound) {
						return err
					}
					blocked = true
					return tx.Model(&gitRecovery{}).Where("task_id=? AND (lease_until<=? OR lease_until IS NULL)", t.ID, now).Update("lease_until", now.Add(GitLeaseDuration)).Error
				}
			}
			if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status=? AND generation=?", t.ID, t.Status, t.Generation).Updates(map[string]any{"generation": t.Generation + 1, "status": "queued", "finished_at": nil})); err != nil {
				return err
			}
			var row gitRecovery
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("task_id=?", t.ID).Take(&row).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				err = restoreGitCheckpoint(tx, t.ID)
				if errors.Is(err, types.ErrGitPreviewInvalid) {
					blocked = true
					if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=?", t.ID).Updates(gitTaskStatus("failed"))); err != nil {
						return err
					}
					return failGitResults(tx, t.ID, t.Generation+1, "task_invalid", []string{"queued"})
				}
				return err
			}
			if err != nil {
				return err
			}
			if row.LeaseUntil != nil && row.LeaseUntil.After(now) {
				return types.ErrGitClaimInvalid
			}
			return gitCAS(tx.Model(&row).Update("lease_until", now.Add(GitLeaseDuration)))
		})
		if errors.Is(err, types.ErrGitClaimInvalid) {
			continue
		}
		if err != nil {
			scanErr = errors.Join(scanErr, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if blocked {
			continue
		}
		t.Generation++
		t.Status = "queued"
		reserved = append(reserved, t)
	}
	return reserved, scanErr
}

func checkGitRecoveryAccess(ctx context.Context, tx *gorm.DB, id string) error {
	p, _, err := gitTaskHeader(tx.Where("t.id=?", id))
	if err != nil {
		return err
	}
	ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
	if err != nil {
		return err
	}
	a, err := authorizeGitTask(ctx, tx, ds, id)
	if err != nil {
		return err
	}
	var pending []struct{ Path, Status string }
	if err := tx.Table("git_publications gp").Select("gp.path,gr.status").
		Joins("LEFT JOIN git_publish_results gr ON gr.task_id=gp.task_id AND gr.intent_id=gp.intent_id").
		Where("gp.task_id=? AND "+pendingGitClaim(tx), id).Find(&pending).Error; err != nil {
		return err
	}
	for _, item := range pending {
		if item.Status == "" {
			return nil
		}
		c, _, err := a.change(tx, item.Path)
		if err != nil {
			return err
		}
		if c.RecoveryTaskID == "" {
			return nil
		}
		_, _, err = gitRecoveryOrigin(tx, ds, a.UserID, c.RecoveryTaskID, c.Path)
		if !errors.Is(err, ErrGitAuthorization) {
			return err
		}
	}
	return types.ErrGitClaimInvalid
}

func acquireGitLease(tx *gorm.DB, id string) error {
	result := tx.Model(&gitRecovery{}).Where("task_id=?", id).Update("lease_until", time.Now().UTC().Add(GitLeaseDuration))
	if result.Error != nil || result.RowsAffected > 0 {
		return result.Error
	}
	return restoreGitCheckpoint(tx, id)
}

func restoreGitCheckpoint(tx *gorm.DB, id string) error {
	p, t, err := gitTaskHeader(tx.Where("t.id=?", id))
	if err != nil {
		return err
	}
	original, _, err := loadGitPreview(tx, p)
	if err != nil {
		return err
	}
	if original.SHA != p.SHA || len(original.Changes) != t.ChangeCount {
		return types.ErrGitPreviewInvalid
	}
	if err := restoreGitPublishedSHA(tx, original, t); err != nil {
		return err
	}
	return initGitCheckpoint(tx, original, t)
}

// G04 的更新项未保存上一成功 SHA。替换可能已删除原文档，按绑定和成功明细核验。
func restoreGitPublishedSHA(tx *gorm.DB, p *types.GitPreview, task *types.GitPreviewTask) error {
	updates := make(map[string]int)
	for i, c := range p.Changes {
		if c.Kind == types.GitUpdated && c.BindingVersion > 0 {
			updates[c.Path] = i
		}
	}
	if len(updates) == 0 {
		return nil
	}
	return verifiedGitPublications(tx, p, func(name, sha string, version uint64) error {
		i, ok := updates[name]
		if !ok || p.Changes[i].BindingVersion != version {
			return nil
		}
		if err := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND path_digest=? AND published_sha='' AND status IN ('queued','submitted','processing')", task.ID, i, gitPathDigest(name)).Update("published_sha", sha).Error; err != nil {
			return err
		}
		return nil
	})
}

func verifiedGitPublications(tx *gorm.DB, p *types.GitPreview, visit func(string, string, uint64) error) error {
	var records []struct {
		types.GitPreviewTask                             `gorm:"embedded"`
		UserID, ConfigVersion, BindingVersion            string
		Path, BlobID, FileHash, ChangeData, ChangeDigest string
		Version                                          uint64
		Ordinal                                          int
	}
	err := tx.Table("git_publications gp").Select("gp.path,b.blob_id,gp.file_hash,b.version,t.*,v.user_id,v.config_version,v.binding_version,r.ordinal,r.change_data,r.change_digest").
		Joins("JOIN git_bindings b ON b.tenant_id=gp.tenant_id AND b.knowledge_base_id=gp.knowledge_base_id AND b.data_source_id=gp.data_source_id AND b.repo_url=gp.repo_url AND b.branch=gp.branch AND b.path=gp.path AND b.knowledge_id=gp.knowledge_id AND b.manually_modified=false").
		Joins("JOIN git_publish_results r ON r.knowledge_id=gp.knowledge_id AND r.external_id=gp.external_id AND (r.intent_id<>'' OR r.reason='renamed') AND r.status='completed' AND r.published_sha=gp.published_sha").
		Joins("JOIN git_preview_tasks t ON t.id=r.task_id AND t.commit_sha=gp.published_sha AND t.publication_version=1").
		Joins("JOIN git_previews v ON v.id=t.preview_id AND v.consumed_at IS NOT NULL AND v.tenant_id=gp.tenant_id AND v.knowledge_base_id=gp.knowledge_base_id AND v.data_source_id=gp.data_source_id").
		Where("gp.tenant_id=? AND gp.knowledge_base_id=? AND gp.data_source_id=? AND gp.knowledge_id<>'' AND gp.published_sha<>''", p.TenantID, p.KnowledgeBaseID, p.DataSourceID).Limit(types.GitPreviewEntryLimit).Find(&records).Error
	if err != nil {
		return err
	}
	for _, r := range records {
		scope := types.GitPreview{ID: r.PreviewID, TenantID: p.TenantID, KnowledgeBaseID: p.KnowledgeBaseID, DataSourceID: p.DataSourceID, UserID: r.UserID, ConfigVersion: r.ConfigVersion, BindingVersion: r.BindingVersion}
		if r.Ordinal < 0 || r.Ordinal >= r.ChangeCount || gitScopeDigest(&scope, &r.GitPreviewTask) != r.ScopeDigest {
			continue
		}
		row := gitResultRow{GitPublishResult: types.GitPublishResult{Ordinal: r.Ordinal}, ChangeData: r.ChangeData, ChangeDigest: r.ChangeDigest}
		if row.decode(r.ScopeDigest) != nil || row.Path != r.Path || row.BlobID != r.BlobID || row.FileHash != r.FileHash || row.BindingVersion != r.Version-1 {
			continue
		}
		if err := visit(r.Path, r.CommitSHA, r.Version); err != nil {
			return err
		}
	}
	return nil
}

// 原生文档和 submitted 在同一事务中写入，只有仍为 queued 的意图可以释放。
func releaseUnwrittenGitClaims(tx *gorm.DB, a *gitAuthorization) error {
	var pubs []gitPublication
	if err := tx.Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND task_id=? AND intent_id<>''", a.TenantID, a.KnowledgeBaseID, a.DataSourceID, a.task.ID).Where("NOT EXISTS (SELECT 1 FROM git_publish_results r WHERE r.task_id=git_publications.task_id AND r.intent_id=git_publications.intent_id)").Limit(a.task.ChangeCount).Find(&pubs).Error; err != nil {
		return err
	}
	for _, pub := range pubs {
		c, ordinal, err := a.change(tx, pub.Path)
		if err != nil {
			return err
		}
		if c.BlobID != pub.IntentBlob || c.FileHash != pub.IntentHash || c.BindingVersion != pub.BindingVersion || pub.IntentSHA != a.SHA {
			return types.ErrGitClaimInvalid
		}
		var count int64
		priorID := ""
		if c.RepairTarget() {
			priorID = pub.KnowledgeID
		}
		if err := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND (status='queued' OR (status='failed' AND reason='task_invalid')) AND knowledge_id=? AND intent_id='' AND attempt=0", a.task.ID, ordinal, priorID).Count(&count).Error; err != nil {
			return err
		}
		if count != 1 {
			continue
		}
		q := tx.Where("task_id=? AND intent_id=? AND external_id=?", a.task.ID, pub.IntentID, pub.ExternalID)
		if pub.KnowledgeID == "" {
			err = gitCAS(q.Delete(&gitPublication{}))
		} else {
			err = gitCAS(q.Model(&gitPublication{}).Updates(map[string]any{"intent_id": "", "intent_sha": "", "intent_hash": "", "intent_blob": ""}))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

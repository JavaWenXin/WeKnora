package repository

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type gitPublication struct {
	DisableApprovalPending                                           bool   `gorm:"<-:update"`
	DisabledTaskID                                                   string `gorm:"<-:update"`
	SourceURL                                                        string
	TargetVersion                                                    string
	IntentSHA, IntentBlob, IntentHash                                string
	BindingVersion                                                   uint64
	TenantID                                                         uint64
	KnowledgeBaseID, ExternalID, DataSourceID, RepoURL, Branch, Path string
	KnowledgeID, FileHash, PublishedSHA, IntentID, TaskID            string
}

func gitWriteLock(tx *gorm.DB, id string) error {
	if tx.Dialector.Name() != "sqlite" {
		return nil
	}
	return tx.Exec("UPDATE data_sources SET id=id WHERE id=?", id).Error
}

func (r *DataSourceRepository) ReadGitDocuments(ctx context.Context, ds *types.DataSource, bindings []types.GitBinding) (types.GitDocuments, error) {
	return gitPreviewDocuments(ctx, r.db.WithContext(ctx), ds, bindings)
}

func preserveGitTags(ds *types.DataSource) bool {
	var cfg types.DataSourceConfig
	return json.Unmarshal(ds.Config, &cfg) == nil && cfg.GitSync != nil && cfg.GitSync.Mode == "automatic"
}

func gitDocuments(db *gorm.DB, tenant uint64, kb string, preserveTags bool) (types.GitDocuments, error) {
	docs := types.GitDocuments{Names: map[string]bool{}, Hashes: map[string]bool{}, External: map[string][]string{}, ByID: map[string]types.GitDocument{}}
	const chunks = `SELECT 1 FROM chunks c WHERE c.tenant_id=knowledges.tenant_id
 AND c.knowledge_base_id=knowledges.knowledge_base_id AND c.knowledge_id=knowledges.id
 AND c.deleted_at IS NULL`
	rows, err := db.Table("knowledges").Select(`id,file_name,file_hash,channel,metadata,updated_at,enable_status,
 CASE WHEN channel=? AND parse_status=? AND pending_subtasks_count=0
 THEN EXISTS (`+chunks+`) AND NOT EXISTS (`+chunks+` AND (c.index_status IS NULL OR c.index_status<>'ready' OR c.is_enabled IS NOT TRUE))
 ELSE false END AS healthy,
 CASE WHEN enable_status='disabled' AND parse_status='completed' AND pending_subtasks_count=0
 THEN NOT EXISTS (`+chunks+` AND (c.is_enabled IS NOT TRUE OR c.index_status='processing')) ELSE false END AS rebuildable,
 EXISTS (`+chunks+` AND c.content_revision>0) AS edited_chunks,
 EXISTS (SELECT 1 FROM git_publish_results r WHERE r.knowledge_id=knowledges.id
 AND r.knowledge_id<>'' AND r.intent_id<>'' AND ((r.tags_manually_edited AND NOT ?) OR r.chunks_manually_edited)) AS manually_edited`, types.ConnectorTypeGitRepo, types.ParseStatusCompleted, preserveTags).Where("tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", tenant, kb).Rows()
	if err != nil {
		return docs, err
	}
	defer rows.Close()
	for rows.Next() {
		var k struct {
			ID, FileName, FileHash, Channel, EnableStatus      string
			Metadata                                           types.JSON
			UpdatedAt                                          time.Time
			EditedChunks, ManuallyEdited, Healthy, Rebuildable bool
		}
		if err := db.ScanRows(rows, &k); err != nil {
			return docs, err
		}
		type origin struct {
			Source   string `json:"datasource_id"`
			External string `json:"external_id"`
		}
		var m struct {
			origin
			PublishedSHA string `json:"published_sha"`
			BlobID       string `json:"blob_id"`
			SourceURL    string `json:"source_url"`
			RepoURL      string `json:"repo_url"`
			Branch       string `json:"branch"`
			Path         string `json:"path"`
		}
		var metadata any = &m.origin
		if k.Channel == types.ConnectorTypeGitRepo {
			metadata = &m
		}
		if len(k.Metadata) > 0 && json.Unmarshal(k.Metadata, metadata) != nil {
			return docs, types.ErrGitPreviewInvalid
		}
		docs.ByID[k.ID] = types.GitDocument{
			SourceID: m.Source, ExternalID: m.External, FileName: k.FileName, FileHash: k.FileHash, UpdatedAt: k.UpdatedAt,
			EditedChunks: k.EditedChunks, ManuallyEdited: k.ManuallyEdited, Healthy: k.Healthy && k.EnableStatus == "enabled", Enabled: k.EnableStatus == "enabled", Disabled: k.EnableStatus == "disabled", IndexReady: k.Healthy, Rebuildable: k.Rebuildable, Channel: k.Channel,
			PublishedSHA: m.PublishedSHA, BlobID: m.BlobID, SourceURL: m.SourceURL, RepoURL: m.RepoURL, Branch: m.Branch, Path: m.Path,
		}
		if m.External != "" {
			docs.External[m.External] = append(docs.External[m.External], k.ID)
		}
		if k.Channel == types.ConnectorTypeGitRepo || m.Source != "" {
			continue
		}
		docs.Names[k.FileName] = true
		docs.Hashes[k.FileHash] = true
	}
	return docs, rows.Err()
}

func lockGitPublication(tx *gorm.DB, tenant uint64, kb, source string) (*types.DataSource, error) {
	if tenant == 0 || kb == "" || source == "" {
		return nil, types.ErrGitClaimInvalid
	}
	if err := gitWriteLock(tx, source); err != nil {
		return nil, err
	}
	var ds types.DataSource
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=? AND knowledge_base_id=? AND type=? AND deleted_at IS NULL", source, tenant, kb, types.ConnectorTypeGitRepo).Take(&ds).Error; err != nil {
		return nil, err
	}
	// 与确认的 FOR SHARE 互斥，也覆盖暂时没有映射的路径。
	var row struct{ ID string }
	if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("id=? AND tenant_id=? AND deleted_at IS NULL", kb, tenant).Take(&row).Error; err != nil {
		return nil, err
	}
	return &ds, nil
}

type gitAuthorization struct {
	*types.GitPreview
	task *types.GitPreviewTask
}

func (a *gitAuthorization) change(tx *gorm.DB, name string) (types.GitChange, int, error) {
	var row gitResultRow
	err := tx.Table("git_publish_results").Select("ordinal,change_data,change_digest").Where("task_id=? AND path_digest<>'' AND path_digest=?", a.task.ID, gitPathDigest(name)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return types.GitChange{}, 0, types.ErrGitClaimInvalid
	}
	if err != nil {
		return types.GitChange{}, 0, err
	}
	if row.Ordinal < 0 || row.Ordinal >= a.task.ChangeCount || row.decode(a.task.ScopeDigest) != nil {
		return types.GitChange{}, 0, types.ErrGitClaimInvalid
	}
	c := row.GitChange
	if c.Path != name || (c.Kind != types.GitAdded && c.Kind != types.GitUpdated && !c.RepairTarget()) || len(c.FileHash) != 32 || len(c.BlobID) != 40 || !gitrepo.ValidPreviewPath(name) {
		return types.GitChange{}, 0, types.ErrGitClaimInvalid
	}
	if c.RepairTarget() && a.task.Status == "running" {
		var n int64
		if err := tx.Table("git_publish_attempts").Where("task_id=? AND ordinal=? AND generation<? AND status='failed' AND reason=?", a.task.ID, row.Ordinal, a.task.Generation, c.Reason).Count(&n).Error; err != nil {
			return types.GitChange{}, 0, err
		}
		if n == 0 {
			return types.GitChange{}, 0, types.ErrGitClaimInvalid
		}
	}
	return c, row.Ordinal, nil
}

func (r *DataSourceRepository) ClaimGitPath(ctx context.Context, scope *types.GitPreview, taskID, name string) (*types.GitClaim, error) {
	if scope == nil || taskID == "" {
		return nil, types.ErrGitClaimInvalid
	}
	var claim types.GitClaim
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, scope.TenantID, scope.KnowledgeBaseID, scope.DataSourceID)
		if err != nil {
			return err
		}
		p, err := authorizeGitPublication(ctx, tx, ds, taskID)
		if err != nil {
			return err
		}
		if scope.ExecutionGeneration != p.task.Generation || scope.ID != p.ID || scope.UserID != p.UserID {
			return types.ErrGitClaimInvalid
		}
		c, ordinal, err := p.change(tx, name)
		if err != nil {
			return err
		}
		repo, branch, err := gitrepo.BindingScope(ds)
		if err != nil {
			return err
		}
		external := gitrepo.ExternalID(repo, branch, name)
		bindings, err := gitBindings(tx.Where("path=?", name), ds)
		if err != nil {
			return err
		}
		var b types.GitBinding
		for _, row := range bindings {
			if row.ExternalID == external {
				b = row
				break
			}
		}
		candidates := tx.Where("file_name=? OR file_hash=? OR id=? OR CAST(metadata AS TEXT) LIKE ?", path.Base(c.Path), c.FileHash, b.KnowledgeID, "%"+external+"%")
		docs, err := gitDocuments(candidates, ds.TenantID, ds.KnowledgeBaseID, preserveGitTags(ds))
		if err != nil {
			return err
		}
		reason := gitrepo.Conflict(docs, ds.ID, external, b, c)
		target := b.KnowledgeID
		var replacement string
		if c.RecoveryTaskID != "" {
			old, err := gitRecoveryTarget(tx, ds, p, b, docs, c, true)
			if err != nil {
				return err
			}
			if old.BlobID == c.BlobID {
				return types.ErrGitClaimInvalid
			}
			target, replacement = old.KnowledgeID, old.KnowledgeID
		} else if !allowedGitWrite(c, reason, docs) {
			return &types.GitConflictError{Reason: reason}
		}
		if b.Version != c.BindingVersion || (c.Kind == types.GitAdded) != (b.KnowledgeID == "") {
			return types.ErrGitClaimInvalid
		}
		if b.KnowledgeID != "" {
			if reason != "target_missing" && docs.ByID[target].FileHash == "" {
				return &types.GitConflictError{Reason: "manually_modified"}
			}
			if err := checkGitManualEdits(tx, b.KnowledgeID, preserveGitTags(ds)); err != nil {
				return err
			}
		}
		if err := guardGitRepair(tx, ds, b, c, taskID, ordinal); err != nil {
			return err
		}
		pub := gitPublication{
			TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: ds.ID,
			ExternalID: external, RepoURL: repo, Branch: branch, Path: name,
			KnowledgeID: b.KnowledgeID, FileHash: b.FileHash, PublishedSHA: b.PublishedSHA,
			IntentID: uuid.NewString(), TaskID: taskID, IntentSHA: p.SHA,
			IntentBlob: c.BlobID, IntentHash: c.FileHash, BindingVersion: b.Version,
		}
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "knowledge_base_id"}, {Name: "external_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"intent_id", "intent_sha", "intent_blob", "intent_hash", "task_id", "binding_version"}),
			Where: clause.Where{Exprs: []clause.Expression{
				gorm.Expr("git_publications.intent_id='' AND git_publications.data_source_id=? AND git_publications.knowledge_id=?", ds.ID, b.KnowledgeID),
			}},
		}).Create(&pub)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return types.ErrGitSourceOccupied
		}
		claim = types.GitClaim{ReplacementID: replacement, Missing: reason == "target_missing" && replacement == "", TaskID: taskID, Generation: p.task.Generation, TargetUpdatedAt: docs.ByID[target].UpdatedAt, TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: ds.ID, ExternalID: external, IntentID: pub.IntentID, KnowledgeID: b.KnowledgeID}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &claim, nil
}

func (r *DataSourceRepository) CompleteGitPath(ctx context.Context, claim types.GitClaim, knowledgeID string) error {
	if knowledgeID == "" {
		return types.ErrGitClaimInvalid
	}
	return r.finishGitPath(ctx, claim, knowledgeID)
}

func (r *DataSourceRepository) AbortGitPath(ctx context.Context, claim types.GitClaim) error {
	return r.finishGitPath(ctx, claim, "")
}

func (r *DataSourceRepository) finishGitPath(ctx context.Context, c types.GitClaim, knowledgeID string) error {
	if c.IntentID == "" {
		return types.ErrGitClaimInvalid
	}
	var outcome error
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, c.TenantID, c.KnowledgeBaseID, c.DataSourceID)
		if err != nil {
			return err
		}
		match := func() *gorm.DB {
			return tx.Model(&gitPublication{}).Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND external_id=? AND intent_id=? AND knowledge_id=?", c.TenantID, c.KnowledgeBaseID, c.DataSourceID, c.ExternalID, c.IntentID, c.KnowledgeID)
		}
		var pub gitPublication
		if err := match().Take(&pub).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return types.ErrGitClaimInvalid
			}
			return err
		}
		p, err := authorizeGitPublication(ctx, tx, ds, pub.TaskID)
		if err != nil {
			return err
		}
		if p.task.Generation != c.Generation {
			return types.ErrGitClaimInvalid
		}
		if knowledgeID == "" && pub.PublishedSHA == "" {
			return match().Delete(&gitPublication{}).Error
		}
		values := map[string]any{"intent_id": "", "intent_sha": "", "intent_blob": "", "intent_hash": ""}
		if knowledgeID != "" {
			change, ordinal, err := p.change(tx, pub.Path)
			if err != nil {
				return err
			}
			if p.SHA != pub.IntentSHA || change.BlobID != pub.IntentBlob || change.FileHash != pub.IntentHash || change.BindingVersion != pub.BindingVersion {
				return types.ErrGitClaimInvalid
			}
			if change.RecoveryTaskID != "" {
				if _, _, err := gitRecoveryOrigin(tx, ds, p.UserID, change.RecoveryTaskID, change.Path); err != nil {
					if errors.Is(err, ErrGitAuthorization) {
						outcome = errors.Join(ErrGitHistoryPaused, err)
						return gitCAS(tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND intent_id=? AND knowledge_id=? AND status IN ('processing','submitted')", pub.TaskID, ordinal, pub.IntentID, knowledgeID).Update("reason", "task_invalid"))
					}
					return err
				}
			}
			if err := verifyGitProcessing(tx, pub, knowledgeID, preserveGitTags(ds)); err != nil {
				if !errors.Is(err, types.ErrGitNativeFailed) {
					return err
				}
				var failed types.Knowledge
				if err := tx.Select("updated_at").Where("id=? AND tenant_id=? AND knowledge_base_id=?", knowledgeID, c.TenantID, c.KnowledgeBaseID).Take(&failed).Error; err != nil {
					return err
				}
				if err := gitCAS(tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND intent_id=? AND knowledge_id=? AND status IN ('processing','submitted')", pub.TaskID, ordinal, pub.IntentID, knowledgeID).Updates(map[string]any{"status": "failed", "reason": "native_failed", "failed_version": failed.UpdatedAt.UTC().Format(time.RFC3339Nano)})); err != nil {
					return err
				}
				if err := recordGitAttempt(tx, pub.TaskID, ordinal); err != nil {
					return err
				}
				outcome = types.ErrGitNativeFailed
				if pub.PublishedSHA == "" {
					return gitCAS(match().Delete(&gitPublication{}))
				}
				return gitCAS(match().Updates(values))
			}
			rows, err := gitBindings(tx.Where("path=?", pub.Path), ds)
			if err != nil {
				return err
			}
			if len(rows) != 1 || rows[0].Version != pub.BindingVersion || rows[0].IntentID != pub.IntentID || rows[0].ManuallyModified {
				return types.ErrGitClaimInvalid
			}
			if err := saveGitBinding(tx, ds, pub, knowledgeID, values); err != nil {
				return err
			}
			if pub.DisableApprovalPending {
				values["disable_approval_pending"] = false
			}
			values["knowledge_id"], values["file_hash"], values["published_sha"] = knowledgeID, pub.IntentHash, pub.IntentSHA
		}
		result := match().Updates(values)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return types.ErrGitClaimInvalid
		}
		return nil
	})
	if err != nil {
		return err
	}
	return outcome
}

func authorizeGitPublication(ctx context.Context, tx *gorm.DB, ds *types.DataSource, taskID string) (*gitAuthorization, error) {
	a, err := authorizeGitTask(ctx, tx, ds, taskID)
	if err != nil {
		return nil, err
	}
	if a.task.Status != "running" {
		return nil, types.ErrGitClaimInvalid
	}
	if err := checkGitLease(tx, taskID, a.task.Generation); err != nil {
		return nil, err
	}
	return a, nil
}

var ErrGitHistoryPaused = errors.New("git recovery authorization unavailable")

var ErrGitAuthorization = errors.New("git publication authorization unavailable")

func authorizeGitTask(ctx context.Context, tx *gorm.DB, ds *types.DataSource, taskID string) (*gitAuthorization, error) {
	if err := types.AuthorizeTenantAPIKeyKnowledgeBases(ctx, ds.KnowledgeBaseID); err != nil {
		return nil, errors.Join(ErrGitAuthorization, err)
	}
	// 从已消费预览恢复操作者，避免信任调用方回传的身份。
	p, task, err := gitTaskHeader(tx.Where("t.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=?", taskID, ds.TenantID, ds.KnowledgeBaseID, ds.ID).Clauses(clause.Locking{Strength: "SHARE"}))
	if err != nil {
		return nil, err
	}
	if p.PublicationVersion != 1 {
		return nil, types.ErrGitClaimInvalid
	}
	if err := authorizeGitPolicy(ctx, tx, ds, p); err != nil {
		return nil, err
	}
	if err := authorizeGitActor(ctx, tx, ds, p, task.APIKeyID); err != nil {
		return nil, err
	}
	return &gitAuthorization{p, task}, nil
}

const GitAuthorizationFailed = "git_authorization_failed"

func authorizeGitPolicy(ctx context.Context, tx *gorm.DB, ds *types.DataSource, p *types.GitPreview) error {
	if ds.ErrorMessage == GitAuthorizationFailed {
		return errors.Join(ErrGitAuthorization, types.ErrGitClaimInvalid)
	}
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil {
		return types.ErrGitClaimInvalid
	}
	if cfg.GitSync == nil || cfg.GitSync.AuthorizedBy == p.UserID {
		return nil
	}
	owner := *p
	owner.UserID = cfg.GitSync.AuthorizedBy
	return authorizeGitActor(ctx, tx, ds, &owner, 0)
}

func authorizeGitActor(ctx context.Context, tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, keyID uint64) error {
	// 与 SetUserActive 及软删除互斥，成员状态和账号状态分别管理。
	var user types.User
	err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id").Where("id=? AND is_active=?", p.UserID, true).Take(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.Join(ErrGitAuthorization, types.ErrGitClaimInvalid)
	}
	if err != nil {
		return err
	}
	if err := lockGitPreviewMember(ctx, tx, p); err != nil {
		if errors.Is(err, datasource.ErrDataSourceNotFound) || errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.Join(ErrGitAuthorization, err)
		}
		return err
	}
	if keyID != 0 {
		var key types.TenantAPIKey
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id,tenant_id,scope_type,full_access,knowledge_base_ids,capabilities").Where("id=? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)", keyID, time.Now()).Take(&key).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.Join(ErrGitAuthorization, err)
			}
			return err
		}
		grant := types.TenantAPIKeyScope{KnowledgeBaseIDs: key.KnowledgeBaseIDs, Capabilities: key.Capabilities}
		if (!key.FullAccess && !grant.HasCapability(types.APIKeyCapabilityManageDataSources)) || !grant.AllowsKnowledgeBase(ds.KnowledgeBaseID) || (!key.IsPlatform() && key.TenantIDValue() != ds.TenantID) {
			return errors.Join(ErrGitAuthorization, types.ErrGitClaimInvalid)
		}
	}
	if p.ConfigVersion != gitrepo.ConfigVersion(ds, utils.GetMaxFileSize()) || ds.SyncDeletions || ds.SyncSchedule != "" {
		return errors.Join(ErrGitAuthorization, types.ErrGitClaimInvalid)
	}
	return nil
}

func saveGitBinding(tx *gorm.DB, ds *types.DataSource, pub gitPublication, id string, publication map[string]any) error {
	repo, branch, err := gitrepo.BindingScope(ds)
	if err != nil || repo != pub.RepoURL || branch != pub.Branch {
		return types.ErrGitClaimInvalid
	}
	var k types.Knowledge
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id,file_hash,file_name,metadata,channel,updated_at").Where("tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL", ds.TenantID, ds.KnowledgeBaseID, id).Take(&k).Error; err != nil {
		return err
	}
	m := k.GetMetadata()
	if k.Channel != types.ConnectorTypeGitRepo || k.FileHash != pub.IntentHash || k.FileName != path.Base(pub.Path) || m["datasource_id"] != ds.ID || m["external_id"] != pub.ExternalID {
		return types.ErrGitClaimInvalid
	}
	ids := []string{id}
	if pub.KnowledgeID != "" && pub.KnowledgeID != id {
		ids = append(ids, pub.KnowledgeID)
	}
	var revisions []int
	if err := tx.Table("chunks").Clauses(clause.Locking{Strength: "SHARE"}).
		Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id IN ? AND deleted_at IS NULL", ds.TenantID, ds.KnowledgeBaseID, ids).
		Pluck("content_revision", &revisions).Error; err != nil {
		return err
	}
	for _, revision := range revisions {
		if revision > 0 {
			return &types.GitConflictError{Reason: "manually_modified"}
		}
	}
	if pub.DisabledTaskID != "" {
		if err := gitCAS(tx.Table("git_disable_items").Where("task_id=? AND external_id=? AND knowledge_id=? AND binding_version=? AND path=? AND published_sha=? AND status='disabled' AND disabled_at IS NOT NULL", pub.DisabledTaskID, pub.ExternalID, pub.KnowledgeID, pub.BindingVersion, pub.Path, pub.PublishedSHA).Update("status", "restored")); err != nil {
			return err
		}
		publication["disabled_task_id"] = ""
	}
	publication["source_url"] = m["source_url"]
	publication["target_version"] = k.UpdatedAt.UTC().Format(time.RFC3339Nano)
	// G03 的 repo_url 按克隆地址读取，保留仓库名本身携带的 .git 后缀。
	if strings.HasSuffix(repo, ".git") {
		repo += ".git"
	}
	values := map[string]any{"knowledge_id": id, "blob_id": pub.IntentBlob, "processing_version": types.GitProcessingVersion, "version": pub.BindingVersion + 1, "repo_url": repo}
	if pub.KnowledgeID == "" {
		values["tenant_id"], values["knowledge_base_id"], values["data_source_id"] = ds.TenantID, ds.KnowledgeBaseID, ds.ID
		values["branch"], values["path"], values["manually_modified"] = branch, pub.Path, false
		return tx.Table("git_bindings").Create(values).Error
	}
	result := tx.Table("git_bindings").Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND knowledge_id=? AND branch=? AND path=? AND version=? AND manually_modified=false", ds.TenantID, ds.KnowledgeBaseID, ds.ID, pub.KnowledgeID, branch, pub.Path, pub.BindingVersion).Updates(values)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return types.ErrGitClaimInvalid
	}
	return nil
}

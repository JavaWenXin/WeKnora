package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type gitPreviewRecord struct {
	ID                                             string
	TenantID                                       uint64
	KnowledgeBaseID, DataSourceID, UserID          string
	ConfigVersion, BindingVersion, Payload, Digest string
	ExpiresAt                                      time.Time
	ConsumedAt                                     *time.Time
}

func (r gitPreviewRecord) checksum() string {
	r.Digest = ""
	r.ConsumedAt = nil
	r.ExpiresAt = r.ExpiresAt.UTC()
	b, _ := json.Marshal(r)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (r *DataSourceRepository) CheckGitPreviewMember(ctx context.Context, tenant uint64, user string) error {
	return checkGitPreviewMember(ctx, r.db, tenant, user)
}

func checkGitPreviewMember(ctx context.Context, db *gorm.DB, tenant uint64, user string) error {
	member, err := NewTenantMemberRepository(db).Get(ctx, user, tenant)
	if err != nil {
		return err
	}
	if member == nil || member.Status != types.TenantMemberStatusActive || !member.Role.HasPermission(types.TenantRoleAdmin) {
		return datasource.ErrDataSourceNotFound
	}
	return nil
}

func lockGitPreviewMember(ctx context.Context, tx *gorm.DB, p *types.GitPreview) error {
	// 来源锁等待结束后重读角色，并阻止成员降权与消费同时提交。SQLite 已持有写锁。
	if tx.Dialector.Name() == "postgres" {
		tx = tx.Clauses(clause.Locking{Strength: "SHARE", Options: "NOWAIT"})
	}
	return checkGitPreviewMember(ctx, tx, p.TenantID, p.UserID)
}

func (r *DataSourceRepository) SaveGitPreview(ctx context.Context, p *types.GitPreview) error {
	if len(p.ScopeRemoved) > 0 || p.CanDisable() || p.Automatic && p.Counts[types.GitPendingDisable] > 0 {
		count, err := gitPublicationCount(r.db.WithContext(ctx), p)
		if err != nil {
			return err
		}
		p.PublicationCount = count
	}
	if p.Automatic {
		if err := recordGitHistory(r.db.WithContext(ctx), p); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	row := gitPreviewRecord{
		ID: p.ID, TenantID: p.TenantID, KnowledgeBaseID: p.KnowledgeBaseID,
		DataSourceID: p.DataSourceID, UserID: p.UserID,
		ConfigVersion: p.ConfigVersion, BindingVersion: p.BindingVersion,
		ExpiresAt: p.ExpiresAt, Payload: string(payload),
	}
	row.Digest = row.checksum()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM git_previews WHERE consumed_at IS NULL AND expires_at <= ? AND NOT EXISTS (SELECT 1 FROM git_preview_tasks WHERE preview_id=git_previews.id)`, time.Now().UTC()).Error; err != nil {
			return err
		}
		var kb struct{ ID string }
		err = tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "SHARE"}).Select("id").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", p.KnowledgeBaseID, p.TenantID).Take(&kb).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return datasource.ErrDataSourceNotFound
		}
		if err != nil {
			return err
		}
		if err := lockGitPreviewMember(ctx, tx, p); err != nil {
			return err
		}
		return tx.Table("git_previews").Create(&row).Error
	})
}

func (r *DataSourceRepository) LoadGitPreview(ctx context.Context, scope *types.GitPreview) (*types.GitPreview, *types.GitPreviewTask, error) {
	if err := r.CheckGitPreviewMember(ctx, scope.TenantID, scope.UserID); err != nil {
		return nil, nil, err
	}
	return loadGitPreview(r.db.WithContext(ctx), scope)
}

func loadGitPreview(db *gorm.DB, scope *types.GitPreview) (*types.GitPreview, *types.GitPreviewTask, error) {
	var row gitPreviewRecord
	err := db.Table("git_previews").Where("id=? AND tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND user_id=?", scope.ID, scope.TenantID, scope.KnowledgeBaseID, scope.DataSourceID, scope.UserID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, datasource.ErrDataSourceNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	var p types.GitPreview
	if row.Digest != row.checksum() || json.Unmarshal([]byte(row.Payload), &p) != nil || p.ID != row.ID || !p.ExpiresAt.Equal(row.ExpiresAt) {
		return nil, nil, types.ErrGitPreviewInvalid
	}
	p.UserID, p.TenantID, p.KnowledgeBaseID, p.DataSourceID = row.UserID, row.TenantID, row.KnowledgeBaseID, row.DataSourceID
	p.ConfigVersion, p.BindingVersion = row.ConfigVersion, row.BindingVersion
	if row.ConsumedAt == nil {
		return &p, nil, nil
	}
	var task types.GitPreviewTask
	if err := db.Where("preview_id=?", p.ID).Take(&task).Error; err != nil {
		return nil, nil, err
	}
	if task.Status == types.GitTaskWaiting {
		task.Status = "queued"
	}
	task.CreatedAt = task.CreatedAt.UTC()
	return &p, &task, nil
}

func (r *DataSourceRepository) ReadGitBindings(ctx context.Context, tenant uint64, kb, source string) ([]types.GitBinding, error) {
	ds, err := r.FindByID(ctx, source)
	if err != nil {
		return nil, err
	}
	if tenant == 0 || kb == "" || ds.TenantID != tenant || ds.KnowledgeBaseID != kb || ds.Type != types.ConnectorTypeGitRepo {
		return nil, datasource.ErrDataSourceNotFound
	}
	return r.ReadGitBranchBindings(ctx, ds)
}

func (r *DataSourceRepository) ReadGitBranchBindings(ctx context.Context, ds *types.DataSource) ([]types.GitBinding, error) {
	_, branch, err := gitrepo.BindingScope(ds)
	if err != nil {
		return nil, err
	}
	db := r.db.WithContext(ctx)
	bindings, err := gitBindings(db, ds)
	if err != nil {
		return nil, err
	}
	byDoc := make(map[string]*types.GitBinding)
	for i := range bindings {
		b := &bindings[i]
		if b.Owned && b.KnowledgeID != "" && b.IntentID == "" && b.FileHash != "" {
			byDoc[b.KnowledgeID] = b
		}
	}
	if len(byDoc) == 0 {
		return bindings, nil
	}
	rows, err := db.Table("git_publications p").Select("r.knowledge_id,r.ordinal,r.change_data,r.change_digest,t.scope_digest").
		Joins("JOIN git_publish_results r ON r.knowledge_id=p.knowledge_id AND r.knowledge_id<>'' AND (r.intent_id<>'' OR r.reason='renamed') AND r.external_id=p.external_id AND r.status='completed' AND r.published_sha=p.published_sha").
		Joins("JOIN git_preview_tasks t ON t.id=r.task_id AND t.commit_sha=p.published_sha").
		Joins("JOIN git_previews v ON v.id=t.preview_id AND v.data_source_id=p.data_source_id AND v.tenant_id=p.tenant_id AND v.knowledge_base_id=p.knowledge_base_id").
		Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND p.branch=?", ds.TenantID, ds.KnowledgeBaseID, ds.ID, branch).Limit(types.GitPreviewEntryLimit).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row gitResultRow
		var scope string
		if err := rows.Scan(&row.KnowledgeID, &row.Ordinal, &row.ChangeData, &row.ChangeDigest, &scope); err != nil {
			return nil, err
		}
		b := byDoc[row.KnowledgeID]
		if b != nil && row.decode(scope) == nil && row.Path == b.Path && row.BlobID == b.BlobID && row.FileHash == b.FileHash {
			b.FingerprintVerified = true
		}
	}
	return bindings, rows.Err()
}

func gitBindings(db *gorm.DB, ds *types.DataSource) ([]types.GitBinding, error) {
	repo, branch, err := gitrepo.BindingScope(ds)
	if err != nil {
		return nil, err
	}
	type bindingRow struct {
		types.GitBinding `gorm:"embedded"`
		RepoURL, Branch  string
	}
	scope := func(table string) *gorm.DB {
		return db.Session(&gorm.Session{}).Table(table).Where("tenant_id=? AND knowledge_base_id=?", ds.TenantID, ds.KnowledgeBaseID)
	}
	var rows []bindingRow
	if err := scope("git_bindings").Where("data_source_id=? AND branch=?", ds.ID, branch).Limit(types.GitPreviewEntryLimit + 1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) > types.GitPreviewEntryLimit {
		return nil, types.ErrGitPreviewInvalid
	}
	// 旧地址可能带转义、非标准端口或 .git，先分批规范化地址，再按剩余配额读取映射。
	const batchSize = 256
	after := ""
	for {
		other := func() *gorm.DB { return scope("git_bindings").Where("data_source_id<>? AND branch=?", ds.ID, branch) }
		var urls []string
		if err := other().Distinct("repo_url").Where("repo_url>?", after).Order("repo_url").Limit(batchSize).Pluck("repo_url", &urls).Error; err != nil {
			return nil, err
		}
		var aliases []string
		for _, raw := range urls {
			if canonical, err := gitrepo.CanonicalRepoURL(raw); err == nil && canonical == repo {
				aliases = append(aliases, raw)
			}
		}
		if len(aliases) > 0 {
			var batch []bindingRow
			if err := other().Where("repo_url IN ?", aliases).Limit(types.GitPreviewEntryLimit + 1 - len(rows)).Find(&batch).Error; err != nil {
				return nil, err
			}
			rows = append(rows, batch...)
			if len(rows) > types.GitPreviewEntryLimit {
				return nil, types.ErrGitPreviewInvalid
			}
		}
		if len(urls) < batchSize {
			break
		}
		after = urls[len(urls)-1]
	}
	// G03 存量地址保留原值，按同一身份规则投影后检查重复。
	bindings := make([]types.GitBinding, 0, len(rows))
	byID := map[string]int{}
	for _, row := range rows {
		canonical, err := gitrepo.CanonicalRepoURL(row.RepoURL)
		if err != nil {
			return nil, types.ErrGitPreviewInvalid
		}
		if canonical != repo || row.Branch != branch {
			if row.DataSourceID == ds.ID {
				return nil, types.ErrGitPreviewInvalid
			}
			continue
		}
		row.ExternalID = gitrepo.ExternalID(repo, branch, row.Path)
		if _, ok := byID[row.ExternalID]; ok || row.DataSourceID == "" || row.KnowledgeID == "" || !gitrepo.ValidPreviewPath(row.Path) {
			return nil, types.ErrGitPreviewInvalid
		}
		row.Owned = row.DataSourceID == ds.ID
		byID[row.ExternalID] = len(bindings)
		bindings = append(bindings, row.GitBinding)
	}
	var pubs []gitPublication
	if err := scope("git_publications").Where("(repo_url=? OR data_source_id=?) AND branch=?", repo, ds.ID, branch).Limit(types.GitPreviewEntryLimit + 1).Find(&pubs).Error; err != nil {
		return nil, err
	}
	if len(pubs) > types.GitPreviewEntryLimit {
		return nil, types.ErrGitPreviewInvalid
	}
	autoDisabled := map[string]bool{}
	if slices.ContainsFunc(pubs, func(pub gitPublication) bool { return pub.DisabledTaskID != "" }) {
		var ids []string
		if err := db.Session(&gorm.Session{NewDB: true}).Table("git_disable_items d").Joins("JOIN git_publications g ON g.disabled_task_id=d.task_id AND g.knowledge_id=d.knowledge_id AND g.external_id=d.external_id").Where("g.tenant_id=? AND g.knowledge_base_id=? AND g.data_source_id=? AND d.status='disabled' AND d.reason IN ('source_deleted','scope_removed')", ds.TenantID, ds.KnowledgeBaseID, ds.ID).Pluck("d.knowledge_id", &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			autoDisabled[id] = true
		}
	}
	for _, pub := range pubs {
		if pub.RepoURL != repo || pub.Branch != branch || pub.ExternalID != gitrepo.ExternalID(repo, branch, pub.Path) {
			return nil, types.ErrGitPreviewInvalid
		}
		i, ok := byID[pub.ExternalID]
		if !ok {
			if pub.KnowledgeID != "" || pub.IntentID == "" || len(bindings) >= types.GitPreviewEntryLimit {
				return nil, types.ErrGitPreviewInvalid
			}
			i = len(bindings)
			bindings = append(bindings, types.GitBinding{Path: pub.Path, ExternalID: pub.ExternalID, DataSourceID: pub.DataSourceID, Owned: pub.DataSourceID == ds.ID})
		}
		b := &bindings[i]
		if b.DataSourceID != pub.DataSourceID || b.KnowledgeID != pub.KnowledgeID || b.Path != pub.Path {
			return nil, types.ErrGitPreviewInvalid
		}
		b.DisableApprovalPending = pub.DisableApprovalPending
		b.DisabledTaskID = pub.DisabledTaskID
		b.AutoDisabled = autoDisabled[b.KnowledgeID]
		b.SourceURL = pub.SourceURL
		b.TargetVersion = pub.TargetVersion
		b.IntentID, b.FileHash, b.PublishedSHA = pub.IntentID, pub.FileHash, pub.PublishedSHA
	}
	if len(bindings) > types.GitPreviewEntryLimit {
		return nil, types.ErrGitPreviewInvalid
	}
	slices.SortFunc(bindings, func(a, b types.GitBinding) int { return strings.Compare(a.Path, b.Path) })
	return bindings, nil
}

func (r *DataSourceRepository) ConsumeGitPreview(ctx context.Context, p *types.GitPreview, confirmRemoval bool, validate func(*types.DataSource, []types.GitBinding, types.GitDocuments) error, publish ...bool) (*types.GitPreviewTask, error) {
	var task *types.GitPreviewTask
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		waiting := false
		if !p.Automatic && len(publish) == 1 && publish[0] {
			var err error
			waiting, err = gitShouldWait(tx, p.DataSourceID, "")
			if err != nil {
				return err
			}
		}
		// SQLite 在第一次读取前取得写锁，避免两个读事务同时升级。
		if tx.Dialector.Name() == "sqlite" {
			if err := tx.Exec("UPDATE git_previews SET id=id WHERE id=?", p.ID).Error; err != nil {
				return err
			}
		}
		var ds types.DataSource
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=? AND knowledge_base_id=? AND type=? AND deleted_at IS NULL", p.DataSourceID, p.TenantID, p.KnowledgeBaseID, types.ConnectorTypeGitRepo).Take(&ds).Error
		if err != nil {
			return err
		}
		var kb struct{ ID string }
		err = tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "SHARE"}).Select("id").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", p.KnowledgeBaseID, p.TenantID).Take(&kb).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return datasource.ErrDataSourceNotFound
		}
		if err != nil {
			return err
		}
		if err := lockGitPreviewMember(ctx, tx, p); err != nil {
			return err
		}
		current, existing, err := loadGitPreview(tx, p)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.PublicationVersion == types.GitDisableTaskVersion {
				return types.ErrGitPreviewInvalid
			}
			task = existing
			return nil
		}
		if err := authorizeGitPolicy(ctx, tx, &ds, p); err != nil {
			return err
		}
		if !reflect.DeepEqual(current, p) || !p.Confirmable || p.ZeroMatches && !p.Automatic || len(p.Changes) == 0 || validate == nil {
			return types.ErrGitPreviewInvalid
		}
		if p.Counts[types.GitPendingDisable] > 0 && !confirmRemoval && !p.Automatic {
			return types.ErrGitRemovalRequired
		}
		rows, err := gitBindings(tx, &ds)
		if err != nil {
			return err
		}
		docs, err := gitPreviewDocuments(ctx, tx, &ds, rows)
		if err != nil {
			return err
		}
		if err := validate(&ds, rows, docs); err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		result := tx.Table("git_previews").Where("id=? AND consumed_at IS NULL AND expires_at > ?", p.ID, now).Update("consumed_at", now)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return types.ErrGitPreviewInvalid
		}
		task = &types.GitPreviewTask{ID: uuid.NewString(), PreviewID: p.ID, Status: "pending", ConfirmRemoval: confirmRemoval, CreatedAt: now}
		if len(publish) == 1 && publish[0] {
			if p.PublicationVersion != 1 {
				return types.ErrGitPreviewInvalid
			}
			task.Status = "queued"
			if key, ok := types.TenantAPIKeyScopeFromContext(ctx); ok {
				if key.KeyID == 0 {
					return types.ErrGitPreviewInvalid
				}
				task.APIKeyID = key.KeyID
			}
		}
		task.CommitSHA, task.ChangeCount = p.SHA, len(p.Changes)
		if task.Status == "queued" {
			task.PublicationVersion = p.PublicationVersion
			task.ScopeDigest = gitScopeDigest(p, task)
		}
		if err := createGitTask(tx, &ds, p, task); err != nil {
			return err
		}
		if task.Status != "queued" {
			return nil
		}
		previous := make(map[string]types.GitBinding, len(rows))
		for _, b := range rows {
			if b.Owned {
				previous[b.Path] = b
			}
		}
		if p.Automatic || p.Counts[types.GitRenamed] > 0 {
			if err := authorizeGitActor(ctx, tx, &ds, p, task.APIKeyID); err != nil {
				return err
			}
		}
		if p.Automatic {
			if err := authorizeGitVisibility(ctx, tx, &ds, p); err != nil {
				return err
			}
		}
		if err := trackGitDisableApproval(tx, p, previous); err != nil {
			return err
		}
		if !waiting {
			if err := restoreGitSelection(ctx, tx, &ds, p, task, previous); err != nil {
				return err
			}
		}
		results := make([]gitResultRow, len(p.Changes))
		for i, c := range p.Changes {
			repair := c.Kind == types.GitConflict && c.BlobID != "" && (c.Reason == "target_missing" || c.Reason == "target_unhealthy")
			status := "skipped"
			if c.Kind == types.GitRestore && c.RestoreTaskID != "" {
				status = "completed"
			}
			if repair {
				status = "failed"
			}
			if c.Kind == types.GitAdded || c.Kind == types.GitUpdated {
				status = "queued"
			}
			data, err := json.Marshal(c)
			if err != nil {
				return err
			}
			results[i].ChangeData = string(data)
			results[i].ChangeDigest = gitChangeDigest(task.ScopeDigest, i, string(data))
			if status == "queued" || repair {
				results[i].PathDigest = gitPathDigest(c.Path)
			}
			results[i].GitPublishResult = types.GitPublishResult{TaskID: task.ID, Ordinal: i, Status: status, Reason: c.Reason}
			if waiting && (c.Kind == types.GitRenamed || c.Kind == types.GitRestore) {
				results[i].Status, results[i].Reason = "queued", gitSelectionPending
			} else if c.Kind == types.GitRenamed {
				if err := renameGitDocument(tx, &ds, p, c, previous[c.PreviousPath], &results[i].GitPublishResult); err != nil {
					return err
				}
			}
			if c.RecoveryTaskID != "" {
				old, ok := docs.Recoveries[c.Path]
				if !ok || old.TaskID != c.RecoveryTaskID {
					return types.ErrGitClaimInvalid
				}
				if old.BlobID == c.BlobID {
					results[i].KnowledgeID = old.KnowledgeID
					results[i].Attempt = old.Attempt
					results[i].SourceURL = old.SourceURL
				}
			}
			if c.Kind == types.GitUpdated {
				results[i].PublishedSHA = previous[c.Path].PublishedSHA
			}
			if c.Kind == types.GitUnchanged || c.Kind == types.GitRestore || repair || p.Automatic && c.Kind == types.GitPendingDisable {
				b := previous[c.Path]
				results[i].KnowledgeID = b.KnowledgeID
				results[i].PublishedSHA = b.PublishedSHA
				results[i].SourceURL = b.SourceURL
			}
		}
		if err := tx.Table("git_publish_results").CreateInBatches(results, 50).Error; err != nil {
			return err
		}
		if err := initGitCheckpoint(tx, p, task); err != nil {
			return err
		}
		if waiting {
			return deferGitTask(tx, task)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

type gitResultRow struct {
	types.GitPublishResult
	PathDigest, ChangeData, ChangeDigest string
}

func gitPathDigest(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }

func gitScopeDigest(p *types.GitPreview, t *types.GitPreviewTask) string {
	data, _ := json.Marshal([]any{p.ID, p.TenantID, p.KnowledgeBaseID, p.DataSourceID, p.UserID, p.ConfigVersion, p.BindingVersion, t.ID, t.CommitSHA, t.ChangeCount, t.PublicationVersion, t.APIKeyID, t.ConfirmRemoval})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func gitChangeDigest(scope string, ordinal int, data string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", scope, ordinal, data))))
}

func (row *gitResultRow) decode(scope string) error {
	if row.ChangeDigest != gitChangeDigest(scope, row.Ordinal, row.ChangeData) || json.Unmarshal([]byte(row.ChangeData), &row.GitChange) != nil {
		return types.ErrGitPreviewInvalid
	}
	return nil
}

func gitTaskHeader(q *gorm.DB) (*types.GitPreview, *types.GitPreviewTask, error) {
	var h struct {
		types.GitPreviewTask
		TenantID                                                             uint64
		KnowledgeBaseID, DataSourceID, UserID, ConfigVersion, BindingVersion string
	}
	err := q.Table("git_previews AS p").Select("t.*,p.tenant_id,p.knowledge_base_id,p.data_source_id,p.user_id,p.config_version,p.binding_version").Joins("JOIN git_preview_tasks AS t ON t.preview_id=p.id").Where("p.consumed_at IS NOT NULL").Take(&h).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, datasource.ErrDataSourceNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	p := &types.GitPreview{ID: h.PreviewID, TenantID: h.TenantID, KnowledgeBaseID: h.KnowledgeBaseID, DataSourceID: h.DataSourceID, UserID: h.UserID, ConfigVersion: h.ConfigVersion, BindingVersion: h.BindingVersion, SHA: h.CommitSHA, PublicationVersion: h.PublicationVersion}
	h.CreatedAt = h.CreatedAt.UTC()
	if h.Status != "pending" && (h.PublicationVersion != 1 || h.ChangeCount < 1 || h.ChangeCount > 2*types.GitPreviewEntryLimit || h.ScopeDigest != gitScopeDigest(p, &h.GitPreviewTask)) {
		return nil, nil, types.ErrGitPreviewInvalid
	}
	return p, &h.GitPreviewTask, nil
}

func (r *DataSourceRepository) LoadGitTask(ctx context.Context, scope *types.GitPreview) (*types.GitPreviewTask, error) {
	if err := r.CheckGitPreviewMember(ctx, scope.TenantID, scope.UserID); err != nil {
		return nil, err
	}
	db := r.db.WithContext(ctx)
	_, task, err := gitTaskHeader(db.Where("p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND p.user_id=?", scope.ID, scope.TenantID, scope.KnowledgeBaseID, scope.DataSourceID, scope.UserID))
	if errors.Is(err, types.ErrGitPreviewInvalid) {
		disabled, _, e := loadDisableTask(db, scope)
		return disabled, e
	}
	if err != nil {
		return nil, err
	}
	if task.Status == "pending" && task.CommitSHA == "" {
		// G03 存量任务只展示原预览概要，不进入发布流程。
		p, _, err := loadGitPreview(db, scope)
		if err != nil {
			return nil, err
		}
		task.CommitSHA, task.ChangeCount = p.SHA, len(p.Changes)
	}
	return task, nil
}

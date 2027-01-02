package repository

import (
	"context"
	"reflect"
	"slices"
	"time"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func authorizeGitVisibility(ctx context.Context, tx *gorm.DB, ds *types.DataSource, p *types.GitPreview) error {
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil || cfg.GitSync == nil || cfg.GitSync.Mode != "automatic" || cfg.GitSync.AuthorizedBy == "" || !slices.Equal(p.Include, cfg.GitSync.Include) || !slices.Equal(p.Exclude, cfg.GitSync.Exclude) {
		return types.ErrGitPreviewInvalid
	}
	if (p.Guarded || p.Automatic && slices.ContainsFunc(p.Changes, func(c types.GitChange) bool { return c.Reason == "disable_after_index" })) && (cfg.GitSync.SyncDeletions == nil || !*cfg.GitSync.SyncDeletions) {
		return types.ErrGitPreviewInvalid
	}
	actor := *p
	actor.UserID = cfg.GitSync.AuthorizedBy
	return authorizeGitActor(ctx, tx, ds, &actor, 0)
}

func finishGitDisables(ctx context.Context, tx *gorm.DB, id, status string) error {
	var count int64
	if err := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND status='skipped' AND reason='disable_after_index'", id).Count(&count).Error; err != nil || count == 0 {
		return err
	}
	if status != "completed" {
		var blockers int64
		if err := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND status NOT IN ('completed','skipped','disabled') AND NOT (status='failed' AND attempt=0 AND reason IN ('target_missing','target_unhealthy'))", id).Count(&blockers).Error; err != nil || blockers != 0 {
			return err
		}
	}
	header, _, err := gitTaskHeader(tx.Where("t.id=?", id))
	if err != nil {
		return err
	}
	ds, err := lockGitPublication(tx, header.TenantID, header.KnowledgeBaseID, header.DataSourceID)
	if err != nil {
		return err
	}
	p, t, err := loadGitPreview(tx, header)
	if err != nil {
		return err
	}
	if t == nil || t.ID != id || !t.ConfirmRemoval || !p.Automatic || p.Guarded || t.CommitSHA != p.SHA {
		return types.ErrGitPreviewInvalid
	}
	if _, err := authorizeGitPublication(ctx, tx, ds, id); err != nil {
		return err
	}
	if err := authorizeGitVisibility(ctx, tx, ds, p); err != nil {
		return err
	}
	p.PublicationCount++
	current, err := gitPublicationCount(tx, p)
	if err != nil {
		return err
	}
	pending := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND status='skipped' AND reason='disable_after_index'", id)
	if current != p.PublicationCount {
		return pending.Update("reason", "preview_required").Error
	}
	rows, err := gitBindings(tx, ds)
	if err != nil {
		return err
	}
	selected := []types.GitChange{}
	for _, c := range p.Changes {
		if c.Kind == types.GitPendingDisable && c.Reason == "disable_after_index" {
			selected = append(selected, c)
		}
	}
	if int64(len(selected)) != count {
		return types.ErrGitPreviewInvalid
	}
	items, err := prepareGitDisable(tx, p, rows, selected)
	if err != nil {
		return err
	}
	if err := disableGitBatch(tx, ds, p, id, rows, selected, items, "source_deleted"); err != nil {
		return err
	}
	return pending.Updates(map[string]any{"status": "disabled", "reason": "source_deleted"}).Error
}

func disableGitBatch(tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, taskID string, rows []types.GitBinding, selected []types.GitChange, items []gitDisableItem, reason string) error {
	docs, err := gitDocuments(tx, p.TenantID, p.KnowledgeBaseID, true)
	if err != nil {
		return err
	}
	byPath := map[string]types.GitBinding{}
	for _, b := range rows {
		if b.Owned {
			byPath[b.Path] = b
		}
	}
	for _, c := range p.Changes {
		if reason == "scope_removed" || c.Kind != types.GitAdded {
			continue
		}
		b := byPath[c.Path]
		doc := docs.ByID[b.KnowledgeID]
		if b.PublishedSHA != p.SHA || b.BlobID != c.BlobID || !doc.Healthy || doc.SourceID != ds.ID || doc.ExternalID != b.ExternalID {
			return types.ErrGitPreviewInvalid
		}
	}
	for i := range items {
		item := &items[i]
		b := byPath[item.Path]
		if reason == "source_deleted" && b.DisableApprovalPending || gitrepo.Conflict(docs, ds.ID, b.ExternalID, b, selected[i]) != "" {
			return types.ErrGitPreviewInvalid
		}
		item.TaskID = taskID
		item.Status = "disabled"
		item.Reason = reason
	}
	if err := tx.CreateInBatches(items, 80).Error; err != nil {
		return err
	}
	if err := tx.Table("git_disable_items").Where("task_id=?", taskID).Update("disabled_at", time.Now().UTC()).Error; err != nil {
		return err
	}
	for batch := range slices.Chunk(items, 400) {
		if err := switchGitVisibility(tx, p, batch, "enabled", "disabled", taskID); err != nil {
			return err
		}
	}
	return nil
}

func (r *DataSourceRepository) ApplyGitScope(ctx context.Context, original, updated *types.DataSource, fields []string, p *types.GitPreview, digest func([]types.GitBinding) string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
		if err != nil {
			return err
		}
		saved, task, err := loadGitPreview(tx, p)
		if err != nil {
			return err
		}
		if ds.ErrorMessage == GitAuthorizationFailed && !slices.Contains(fields, "git_reauthorize") {
			return ErrGitAuthorization
		}
		if task != nil || !reflect.DeepEqual(saved, p) || !ds.UpdatedAt.Equal(original.UpdatedAt) || gitrepo.ConfigVersion(updated, utils.GetMaxFileSize()) != p.ConfigVersion || p.UserID != types.CallerFromContext(ctx).UserID || types.AuthorizeTenantAPIKeyKnowledgeBases(ctx, p.KnowledgeBaseID) != nil {
			return types.ErrGitPreviewInvalid
		}
		key, hasKey := types.TenantAPIKeyScopeFromContext(ctx)
		if hasKey && key.KeyID == 0 {
			return types.ErrGitPreviewInvalid
		}
		if err := authorizeGitActor(ctx, tx, updated, p, key.KeyID); err != nil {
			return err
		}
		rows, err := gitBindings(tx, ds)
		if err != nil {
			return err
		}
		if digest(rows) != p.BindingVersion {
			return types.ErrGitPreviewInvalid
		}
		rules, err := gitrepo.CompileRules(p.Include, p.Exclude)
		if err != nil {
			return err
		}
		selected := rules.RemovedFromScope(p.Changes)
		if len(selected) == 0 || len(selected) != len(p.ScopeRemoved) {
			return types.ErrGitPreviewInvalid
		}
		for i, c := range selected {
			if c.Path != p.ScopeRemoved[i] {
				return types.ErrGitPreviewInvalid
			}
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		if err := gitCAS(tx.Table("git_previews").Where("id=? AND consumed_at IS NULL AND expires_at>?", p.ID, now).Update("consumed_at", now)); err != nil {
			return err
		}
		task = &types.GitPreviewTask{ID: uuid.NewString(), PreviewID: p.ID, PublicationVersion: types.GitDisableTaskVersion, Generation: 1, CommitSHA: p.SHA, ChangeCount: len(selected), APIKeyID: key.KeyID, ConfirmRemoval: true, Status: "completed", CreatedAt: now}
		items, err := prepareGitDisable(tx, p, rows, selected)
		if err != nil {
			return err
		}
		for i := range items {
			items[i].TaskID = task.ID
		}
		task.ScopeDigest = disableDigest(p, task, items)
		if err := createGitTask(tx, ds, p, task); err != nil {
			return err
		}
		if err := disableGitBatch(tx, ds, p, task.ID, rows, selected, items, "scope_removed"); err != nil {
			return err
		}
		return (&DataSourceRepository{db: tx}).PatchSyncSettings(ctx, updated, ds.Config, fields)
	})
}

// 发布历史可以清理，停用审批随当前来源关联持久化。来源锁和预览摘要已在消费事务中核对。
func trackGitDisableApproval(tx *gorm.DB, p *types.GitPreview, previous map[string]types.GitBinding) error {
	if !p.Automatic {
		return nil
	}
	var hold, release []string
	for _, c := range p.Changes {
		b := previous[c.Path]
		switch {
		case c.Kind == types.GitPendingDisable && c.Reason == "approval_required" && !b.DisableApprovalPending:
			hold = append(hold, b.ExternalID)
		case c.Kind == types.GitUnchanged && b.DisableApprovalPending:
			release = append(release, b.ExternalID)
		}
	}
	update := func(ids []string, pending bool) error {
		for batch := range slices.Chunk(ids, 400) {
			res := tx.Table("git_publications").Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND external_id IN ? AND intent_id='' AND disable_approval_pending=?", p.TenantID, p.KnowledgeBaseID, p.DataSourceID, batch, !pending).Update("disable_approval_pending", pending)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != int64(len(batch)) {
				return types.ErrGitPreviewInvalid
			}
		}
		return nil
	}
	if err := update(hold, true); err != nil {
		return err
	}
	return update(release, false)
}

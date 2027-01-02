package repository

import (
	"context"
	"slices"
	"time"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/searchutil"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func restoreGitSelection(ctx context.Context, tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, t *types.GitPreviewTask, previous map[string]types.GitBinding) error {
	var items []gitDisableItem
	updates := make(map[string]bool)
	for _, c := range p.Changes {
		if c.RestoreTaskID == "" || c.Kind != types.GitRestore && c.Kind != types.GitUpdated {
			continue
		}
		b := previous[c.Path]
		if p.Automatic && !b.AutoDisabled || b.DisabledTaskID != c.RestoreTaskID || b.Version != c.BindingVersion || b.IntentID != "" || b.ManuallyModified || b.DataSourceID != ds.ID {
			return types.ErrGitPreviewInvalid
		}
		if c.Kind == types.GitRestore && (c.BlobID != b.BlobID || c.FileHash != b.FileHash || b.ProcessingVersion != types.GitProcessingVersion) {
			return types.ErrGitPreviewInvalid
		}
		updates[b.KnowledgeID] = c.Kind == types.GitUpdated
		items = append(items, gitDisableItem{TaskID: b.DisabledTaskID, ExternalID: b.ExternalID, KnowledgeID: b.KnowledgeID, TargetVersion: b.TargetVersion, BindingVersion: b.Version, Path: b.Path, PublishedSHA: b.PublishedSHA})
	}
	if len(items) == 0 {
		return nil
	}
	if err := authorizeGitActor(ctx, tx, ds, p, t.APIKeyID); err != nil {
		return err
	}
	for batch := range slices.Chunk(items, 400) {
		if err := lockDisableTargets(tx, p, batch, "disabled"); err != nil {
			return err
		}
		if err := restoreGitBatch(tx, p, batch, updates); err != nil {
			return err
		}
	}
	return nil
}

func restoreGitBatch(tx *gorm.DB, p *types.GitPreview, batch []gitDisableItem, updates map[string]bool) error {
	ids := make([]string, 0, len(batch))
	for _, item := range batch {
		ids = append(ids, item.KnowledgeID)
	}
	var stored []gitDisableItem
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("knowledge_id IN ? AND status='disabled' AND disabled_at IS NOT NULL", ids).Find(&stored).Error; err != nil {
		return err
	}
	byID := make(map[string]gitDisableItem, len(stored))
	for _, item := range stored {
		byID[item.KnowledgeID] = item
	}
	docs, err := gitDocuments(tx.Where("id IN ?", ids), p.TenantID, p.KnowledgeBaseID, p.Automatic)
	if err != nil {
		return err
	}
	var reuse []gitDisableItem
	ids = ids[:0]
	for _, item := range batch {
		saved := byID[item.KnowledgeID]
		doc := docs.ByID[item.KnowledgeID]
		if saved.TaskID != item.TaskID || saved.Path != item.Path || saved.ExternalID != item.ExternalID || saved.BindingVersion != item.BindingVersion || saved.PublishedSHA != item.PublishedSHA || !doc.Disabled || !doc.IndexReady && !(updates[item.KnowledgeID] && doc.Rebuildable) || doc.EditedChunks || doc.ManuallyEdited {
			return types.ErrGitPreviewInvalid
		}
		if !updates[item.KnowledgeID] {
			reuse = append(reuse, item)
			ids = append(ids, item.KnowledgeID)
		}
	}
	if len(reuse) == 0 {
		return nil
	}
	res := tx.Table("git_disable_items").Where("knowledge_id IN ? AND status='disabled'", ids).Update("status", "restored")
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != int64(len(ids)) {
		return types.ErrGitPreviewInvalid
	}
	return switchGitVisibility(tx, p, reuse, "disabled", "enabled", "")
}

func switchGitVisibility(tx *gorm.DB, p *types.GitPreview, items []gitDisableItem, from, to, marker string) error {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.KnowledgeID)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	docs := func() *gorm.DB {
		return tx.Table("knowledges").Where("tenant_id=? AND knowledge_base_id=? AND id IN ? AND deleted_at IS NULL AND channel=?", p.TenantID, p.KnowledgeBaseID, ids, types.ConnectorTypeGitRepo)
	}
	result := docs().Where("enable_status=?", from).Updates(map[string]any{"enable_status": to, "updated_at": now})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(len(items)) {
		return types.ErrGitPreviewInvalid
	}
	visibility := map[string]any{"disabled_task_id": marker, "target_version": now.Format(time.RFC3339Nano), "disable_approval_pending": false}
	result = tx.Table("git_publications").Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND knowledge_id IN ? AND intent_id=''", p.TenantID, p.KnowledgeBaseID, p.DataSourceID, ids).Updates(visibility)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(len(items)) {
		return types.ErrGitPreviewInvalid
	}
	var verified []types.Knowledge
	if err := docs().Select("id,channel,enable_status,updated_at").Find(&verified).Error; err != nil {
		return err
	}
	if len(verified) != len(items) {
		return types.ErrGitPreviewInvalid
	}
	for i := range verified {
		k := &verified[i]
		if k.EnableStatus != to || !k.UpdatedAt.Equal(now) || searchutil.IsDisabledGitKnowledge(k) != (to == "disabled") {
			return types.ErrGitPreviewInvalid
		}
	}
	return nil
}

const gitSelectionPending = "selection_pending"

func applyGitSelection(ctx context.Context, tx *gorm.DB, ds *types.DataSource, a *gitAuthorization) error {
	var pending []gitResultRow
	if err := tx.Table("git_publish_results").Where("task_id=? AND status='queued' AND reason=?", a.task.ID, gitSelectionPending).Find(&pending).Error; err != nil || len(pending) == 0 {
		return err
	}
	p, _, err := loadGitPreview(tx, a.GitPreview)
	if err != nil {
		return err
	}
	rows, err := gitBindings(tx, ds)
	if err != nil {
		return err
	}
	docs, err := gitPreviewDocuments(ctx, tx, ds, rows)
	if err != nil {
		return err
	}
	previous := make(map[string]types.GitBinding, len(rows))
	for _, b := range rows {
		previous[b.Path] = b
	}
	if err := restoreGitSelection(ctx, tx, ds, p, a.task, previous); err != nil {
		return err
	}
	repo, branch, err := gitrepo.BindingScope(ds)
	if err != nil {
		return err
	}
	for _, row := range pending {
		if row.decode(a.task.ScopeDigest) != nil {
			return types.ErrGitPreviewInvalid
		}
		updates := map[string]any{"status": "completed", "reason": row.GitChange.Reason}
		switch row.Kind {
		case types.GitRenamed:
			b := previous[row.PreviousPath]
			if _, exists := previous[row.Path]; exists || gitrepo.Conflict(docs, ds.ID, gitrepo.ExternalID(repo, branch, row.Path), types.GitBinding{}, row.GitChange) != "" || gitrepo.Conflict(docs, ds.ID, b.ExternalID, b, types.GitChange{Path: b.Path, Kind: types.GitPendingDisable}) != "" {
				return types.ErrGitPreviewInvalid
			}
			if err := renameGitDocument(tx, ds, p, row.GitChange, b, &row.GitPublishResult); err != nil {
				return err
			}
			updates["reason"], updates["knowledge_id"], updates["external_id"], updates["published_sha"], updates["source_url"] = row.Reason, row.KnowledgeID, row.ExternalID, row.PublishedSHA, row.SourceURL
		case types.GitRestore:
			if previous[row.Path].KnowledgeID != row.KnowledgeID {
				return types.ErrGitPreviewInvalid
			}
		default:
			return types.ErrGitPreviewInvalid
		}
		if err := gitCAS(tx.Table("git_publish_results").Where("task_id=? AND ordinal=? AND reason=?", a.task.ID, row.Ordinal, gitSelectionPending).Updates(updates)); err != nil {
			return err
		}
	}
	return nil
}

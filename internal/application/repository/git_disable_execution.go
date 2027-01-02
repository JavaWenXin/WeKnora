package repository

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func (r *DataSourceRepository) PendingGitDisables(ctx context.Context) ([]types.GitPreviewTask, error) {
	var tasks []types.GitPreviewTask
	err := r.db.WithContext(ctx).Where("publication_version=? AND status='queued'", types.GitDisableTaskVersion).Order("created_at,id").Limit(32).Find(&tasks).Error
	return tasks, err
}

func (r *DataSourceRepository) GitDisableSnapshot(ctx context.Context, id string, generation int) (*types.GitPreview, *types.GitPreviewTask, error) {
	tx := r.db.WithContext(ctx)
	var scope gitPreviewRecord
	err := tx.Table("git_previews p").Select("p.id,p.tenant_id,p.knowledge_base_id,p.data_source_id,p.user_id").Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").Where("t.id=? AND t.generation=? AND t.publication_version=? AND t.status='queued'", id, generation, types.GitDisableTaskVersion).Take(&scope).Error
	if err != nil {
		return nil, nil, err
	}
	p, t, err := loadGitPreview(tx, &types.GitPreview{ID: scope.ID, TenantID: scope.TenantID, KnowledgeBaseID: scope.KnowledgeBaseID, DataSourceID: scope.DataSourceID, UserID: scope.UserID})
	if err != nil {
		return nil, nil, err
	}
	if t == nil || t.ID != id || t.Generation != generation || t.Status != "queued" || !p.CanDisable() {
		return nil, nil, types.ErrGitPreviewInvalid
	}
	ds, err := r.FindByID(types.WithExecutionTenant(ctx, p.TenantID), p.DataSourceID)
	if err != nil {
		return nil, nil, err
	}
	if err := authorizeGitDisable(ctx, tx, ds, p, t.APIKeyID); err != nil {
		return nil, nil, err
	}
	return p, t, nil
}

func (r *DataSourceRepository) FailGitDisable(ctx context.Context, id string, generation int, reason string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&types.GitPreviewTask{}).Where("id=? AND publication_version=? AND generation=? AND status='queued'", id, types.GitDisableTaskVersion, generation).Updates(gitTaskStatus("failed"))
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		return tx.Table("git_disable_items").Where("task_id=? AND status='queued'", id).Updates(map[string]any{"status": "failed", "reason": reason}).Error
	})
}

func disableItems(tx *gorm.DB, p *types.GitPreview, t *types.GitPreviewTask) ([]gitDisableItem, error) {
	var items []gitDisableItem
	if err := tx.Where("task_id=?", t.ID).Order("ordinal").Find(&items).Error; err != nil {
		return nil, err
	}
	if t.PublicationVersion != types.GitDisableTaskVersion || len(items) == 0 || len(items) != t.ChangeCount || disableDigest(p, t, items) != t.ScopeDigest {
		return nil, types.ErrGitPreviewInvalid
	}
	return items, nil
}

func (r *DataSourceRepository) ApplyGitDisable(ctx context.Context, p *types.GitPreview, t *types.GitPreviewTask, validate func(*types.DataSource, []types.GitBinding, types.GitDocuments) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
		if err != nil {
			return err
		}
		current, task, err := loadGitPreview(tx, p)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, p) || !reflect.DeepEqual(task, t) || t.Status != "queued" || t.CommitSHA != p.SHA {
			return types.ErrGitPreviewInvalid
		}
		if err := authorizeGitDisable(ctx, tx, ds, p, t.APIKeyID); err != nil {
			return err
		}
		if p.Guarded {
			if err := authorizeGitVisibility(ctx, tx, ds, p); err != nil {
				return err
			}
		}
		items, err := disableItems(tx, p, t)
		if err != nil {
			return err
		}
		paths := make([]string, len(items))
		for i, item := range items {
			paths[i] = item.Path
		}
		selected, err := p.DisableSelection(paths)
		if err != nil {
			return err
		}
		rows, err := gitBindings(tx, ds)
		if err != nil {
			return err
		}
		expected, err := prepareGitDisable(tx, p, rows, selected)
		if err != nil {
			return err
		}
		for i := range expected {
			expected[i].TaskID = t.ID
			if expected[i] != items[i] {
				return types.ErrGitPreviewInvalid
			}
		}
		docs, err := gitPreviewDocuments(ctx, tx, ds, rows)
		if err != nil {
			return err
		}
		if err := validate(ds, rows, docs); err != nil {
			return err
		}
		if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status='queued' AND generation=?", t.ID, t.Generation).Updates(gitTaskStatus("completed"))); err != nil {
			return err
		}
		for batch := range slices.Chunk(items, 400) {
			if err := switchGitVisibility(tx, p, batch, "enabled", "disabled", t.ID); err != nil {
				return err
			}
		}
		reason := "manual_disable"
		if p.Guarded {
			reason = "source_deleted"
		}
		result := tx.Table("git_disable_items").Where("task_id=? AND status='queued'", t.ID).Updates(map[string]any{"status": "disabled", "reason": reason, "disabled_at": time.Now().UTC()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(items)) {
			return types.ErrGitClaimInvalid
		}
		return nil
	})
}

func loadDisableTask(tx *gorm.DB, scope *types.GitPreview) (*types.GitPreviewTask, []gitDisableItem, error) {
	p, t, err := loadGitPreview(tx, scope)
	if err != nil {
		return nil, nil, err
	}
	if t == nil || t.PublicationVersion != types.GitDisableTaskVersion {
		return nil, nil, types.ErrGitPreviewInvalid
	}
	items, err := disableItems(tx, p, t)
	if err != nil {
		return nil, nil, err
	}
	return t, items, nil
}

func retryGitDisable(ctx context.Context, tx *gorm.DB, ds *types.DataSource, scope *types.GitPreview, ordinal, generation int) (*types.GitPreviewTask, error) {
	p, t, err := loadGitPreview(tx, scope)
	if err != nil {
		return nil, err
	}
	if t == nil || t.PublicationVersion != types.GitDisableTaskVersion || t.Generation != generation || t.Status != "failed" || t.ChangeCount != 1 || ordinal != 0 {
		return nil, types.ErrGitClaimInvalid
	}
	key, has := types.TenantAPIKeyScopeFromContext(ctx)
	if has != (t.APIKeyID != 0) || has && key.KeyID != t.APIKeyID || types.AuthorizeTenantAPIKeyKnowledgeBases(ctx, ds.KnowledgeBaseID) != nil {
		return nil, types.ErrGitClaimInvalid
	}
	if err := authorizeGitDisable(ctx, tx, ds, p, t.APIKeyID); err != nil {
		return nil, err
	}
	items, err := disableItems(tx, p, t)
	if err != nil {
		return nil, err
	}
	item := items[0]
	if item.Status != "failed" || item.Reason != "verification_failed" {
		return nil, types.ErrGitClaimInvalid
	}
	var count int64
	if err := tx.Table("git_disable_items").Where("knowledge_id=? AND status IN ('queued','processing','verifying','disabled','restoring')", item.KnowledgeID).Count(&count).Error; err != nil {
		return nil, err
	}
	if count != 0 {
		return nil, types.ErrGitClaimInvalid
	}
	if err := gitCAS(tx.Table("git_disable_items").Where("task_id=? AND status='failed'", t.ID).Updates(map[string]any{"status": "queued", "reason": ""})); err != nil {
		return nil, err
	}
	if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status='failed' AND generation=?", t.ID, generation).Updates(map[string]any{"status": "queued", "finished_at": nil, "generation": generation + 1})); err != nil {
		return nil, err
	}
	t.Status = "queued"
	t.FinishedAt = nil
	t.Generation++
	return t, nil
}

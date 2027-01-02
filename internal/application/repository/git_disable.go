package repository

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type gitDisableItem struct {
	TaskID                        string
	Ordinal                       int
	Path, ExternalID, KnowledgeID string
	BindingVersion                uint64
	TargetVersion, PublishedSHA   string
	Status                        string `json:"-"`
	Reason                        string `json:"-"`
}

func authorizeGitDisable(ctx context.Context, tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, keyID uint64) error {
	if err := authorizeGitPolicy(ctx, tx, ds, p); err != nil {
		return err
	}
	return authorizeGitActor(ctx, tx, ds, p, keyID)
}

func disableDigest(p *types.GitPreview, t *types.GitPreviewTask, items []gitDisableItem) string {
	data, _ := json.Marshal(items)
	return gitChangeDigest(gitScopeDigest(p, t), -1, string(data))
}

func (r *DataSourceRepository) ConsumeGitDisable(ctx context.Context, p *types.GitPreview, paths []string, validate func(*types.DataSource, []types.GitBinding, types.GitDocuments) error) (*types.GitPreviewTask, error) {
	selected, err := p.DisableSelection(paths)
	if err != nil {
		return nil, err
	}
	caller := types.CallerFromContext(ctx)
	if caller.UserID != p.UserID || caller.TenantID != p.TenantID || !caller.Role.HasPermission(types.TenantRoleAdmin) || types.AuthorizeTenantAPIKeyKnowledgeBases(ctx, p.KnowledgeBaseID) != nil {
		return nil, datasource.ErrDataSourceNotFound
	}
	var keyID uint64
	if key, ok := types.TenantAPIKeyScopeFromContext(ctx); ok {
		if key.KeyID == 0 {
			return nil, types.ErrGitPreviewInvalid
		}
		keyID = key.KeyID
	}
	var task *types.GitPreviewTask
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		waiting, err := gitShouldWait(tx, p.DataSourceID, "")
		if err != nil {
			return err
		}
		ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
		if err != nil {
			return err
		}
		if err := authorizeGitDisable(ctx, tx, ds, p, keyID); err != nil {
			return err
		}
		current, existing, err := loadGitPreview(tx, p)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, p) {
			return types.ErrGitPreviewInvalid
		}
		if existing != nil {
			if existing.PublicationVersion != types.GitDisableTaskVersion || existing.APIKeyID != keyID || existing.ChangeCount != len(selected) {
				return types.ErrGitPreviewInvalid
			}
			var items []gitDisableItem
			if err := tx.Where("task_id=?", existing.ID).Order("ordinal").Find(&items).Error; err != nil {
				return err
			}
			if len(items) != len(selected) || disableDigest(p, existing, items) != existing.ScopeDigest {
				return types.ErrGitPreviewInvalid
			}
			for i, item := range items {
				if item.Path != selected[i].Path {
					return types.ErrGitPreviewInvalid
				}
			}
			task = existing
			return nil
		}
		if validate == nil || !time.Now().Before(p.ExpiresAt) {
			return types.ErrGitPreviewInvalid
		}
		rows, err := gitBindings(tx, ds)
		if err != nil {
			return err
		}
		items, err := prepareGitDisable(tx, p, rows, selected)
		if err != nil {
			return err
		}
		docs, err := gitPreviewDocuments(ctx, tx, ds, rows)
		if err != nil {
			return err
		}
		for _, item := range items {
			doc := docs.ByID[item.KnowledgeID]
			if !doc.Healthy || doc.EditedChunks || doc.ManuallyEdited || doc.SourceID != ds.ID || doc.ExternalID != item.ExternalID || doc.Path != item.Path || doc.PublishedSHA != item.PublishedSHA {
				return types.ErrGitPreviewInvalid
			}
		}
		if err := validate(ds, rows, docs); err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		res := tx.Table("git_previews").Where("id=? AND consumed_at IS NULL AND expires_at>?", p.ID, now).Update("consumed_at", now)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return types.ErrGitPreviewInvalid
		}
		task = &types.GitPreviewTask{ID: uuid.NewString(), PreviewID: p.ID, PublicationVersion: types.GitDisableTaskVersion, Generation: 1, CommitSHA: p.SHA, ChangeCount: len(items), APIKeyID: keyID, ConfirmRemoval: true, Status: "queued", CreatedAt: now}
		for i := range items {
			items[i].TaskID = task.ID
		}
		task.ScopeDigest = disableDigest(p, task, items)
		if err := createGitTask(tx, ds, p, task); err != nil {
			return err
		}
		res = tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(items, 90)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != int64(len(items)) {
			return types.ErrGitPreviewInvalid
		}
		if waiting {
			return deferGitTask(tx, task)
		}
		return nil
	})
	if errors.Is(err, ErrGitAuthorization) || errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, datasource.ErrDataSourceNotFound
	}
	var conflict *types.GitConflictError
	if errors.As(err, &conflict) {
		return nil, types.ErrGitPreviewInvalid
	}
	if err != nil {
		return nil, err
	}
	return task, nil
}

func gitPublicationCount(tx *gorm.DB, p *types.GitPreview) (int64, error) {
	var count int64
	// 历史清理不能让旧预览的发布计数再次匹配。两个计数必须来自同一数据库快照。
	err := tx.Raw(`SELECT (SELECT count(*) FROM git_preview_tasks t JOIN git_previews p ON p.id=t.preview_id
 WHERE p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND t.publication_version=1)
 + COALESCE((SELECT retired_count FROM git_retired_publications WHERE tenant_id=? AND knowledge_base_id=? AND data_source_id=?),0)`,
		p.TenantID, p.KnowledgeBaseID, p.DataSourceID, p.TenantID, p.KnowledgeBaseID, p.DataSourceID).Scan(&count).Error
	return count, err
}

func prepareGitDisable(tx *gorm.DB, p *types.GitPreview, rows []types.GitBinding, selected []types.GitChange) ([]gitDisableItem, error) {
	count, err := gitPublicationCount(tx, p)
	if err != nil {
		return nil, err
	}
	if count != p.PublicationCount {
		return nil, types.ErrGitPreviewInvalid
	}
	byPath := make(map[string]types.GitBinding, len(rows))
	for _, b := range rows {
		if b.Owned {
			byPath[b.Path] = b
		}
	}
	verified := make(map[string]bool)
	err = verifiedGitPublications(tx, p, func(name, sha string, version uint64) error {
		b := byPath[name]
		if b.PublishedSHA == sha && b.Version == version {
			verified[name] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, c := range p.Changes {
		if c.Kind == types.GitUnchanged && !verified[c.Path] {
			return nil, types.ErrGitPreviewInvalid
		}
	}
	items := make([]gitDisableItem, 0, len(selected))
	for i, c := range selected {
		b := byPath[c.Path]
		if !verified[c.Path] || b.DataSourceID != p.DataSourceID || b.Version != c.BindingVersion || b.IntentID != "" || b.ManuallyModified || b.TargetVersion == "" || !gitrepo.ValidPreviewPath(c.Path) {
			return nil, types.ErrGitPreviewInvalid
		}
		items = append(items, gitDisableItem{Ordinal: i, Path: b.Path, ExternalID: b.ExternalID, KnowledgeID: b.KnowledgeID, BindingVersion: b.Version, TargetVersion: b.TargetVersion, PublishedSHA: b.PublishedSHA, Status: "queued"})
	}
	for batch := range slices.Chunk(items, 400) {
		if err := lockDisableTargets(tx, p, batch, "enabled"); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func lockDisableTargets(tx *gorm.DB, p *types.GitPreview, items []gitDisableItem, status string) error {
	ids := make([]string, 0, len(items))
	versions := make(map[string]string, len(items))
	for _, item := range items {
		ids = append(ids, item.KnowledgeID)
		versions[item.KnowledgeID] = item.TargetVersion
	}
	var docs []types.Knowledge
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,title,file_name,folder_path,custom_metadata,metadata,updated_at").
		Where("id IN ? AND tenant_id=? AND knowledge_base_id=? AND channel=? AND enable_status=? AND parse_status='completed' AND pending_subtasks_count=0", ids, p.TenantID, p.KnowledgeBaseID, types.ConnectorTypeGitRepo, status).
		Order("id").Find(&docs).Error
	if err != nil {
		return err
	}
	if len(docs) != len(items) {
		return types.ErrGitPreviewInvalid
	}
	for i := range docs {
		k := &docs[i]
		if k.UpdatedAt.UTC().Format(time.RFC3339Nano) != versions[k.ID] {
			return types.ErrGitPreviewInvalid
		}
		if err := checkGitDocumentProperties(k); err != nil {
			return err
		}
	}
	// 持锁至完整预览重建结束；分块状态和人工修改由 gitDocuments 一次性核对。
	if tx.Dialector.Name() == "postgres" {
		if err := tx.Exec(`SELECT 1 FROM chunks WHERE tenant_id=? AND knowledge_base_id=? AND knowledge_id IN ? AND deleted_at IS NULL ORDER BY id FOR SHARE`, p.TenantID, p.KnowledgeBaseID, ids).Error; err != nil {
			return err
		}
	}
	return nil
}

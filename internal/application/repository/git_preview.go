package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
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
	return gitBindings(r.db.WithContext(ctx), ds)
}

func gitBindings(db *gorm.DB, ds *types.DataSource) ([]types.GitBinding, error) {
	var cfg types.DataSourceConfig
	if json.Unmarshal(ds.Config, &cfg) != nil {
		return nil, datasource.ErrInvalidConfig
	}
	url, _ := cfg.Settings["repo_url"].(string)
	branch, _ := cfg.Settings["branch"].(string)
	if url == "" || branch == "" {
		return nil, datasource.ErrInvalidConfig
	}
	var rows []struct {
		types.GitBinding `gorm:"embedded"`
		RepoURL, Branch  string
	}
	err := db.Table("git_bindings").Where("tenant_id=? AND knowledge_base_id=? AND (data_source_id=? OR (repo_url=? AND branch=?))", ds.TenantID, ds.KnowledgeBaseID, ds.ID, url, branch).Order("path").Limit(types.GitPreviewEntryLimit + 1).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) > types.GitPreviewEntryLimit {
		return nil, types.ErrGitPreviewInvalid
	}
	bindings := make([]types.GitBinding, 0, len(rows))
	for i, row := range rows {
		if row.RepoURL != url || row.Branch != branch || row.DataSourceID == "" || row.KnowledgeID == "" || row.Path == "" || i > 0 && rows[i-1].Path == row.Path {
			return nil, types.ErrGitPreviewInvalid
		}
		row.Owned = row.DataSourceID == ds.ID
		bindings = append(bindings, row.GitBinding)
	}
	return bindings, nil
}

func (r *DataSourceRepository) ConsumeGitPreview(ctx context.Context, p *types.GitPreview, confirmRemoval bool, validate func(*types.DataSource, []types.GitBinding) error) (*types.GitPreviewTask, error) {
	var task *types.GitPreviewTask
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
			task = existing
			return nil
		}
		if !reflect.DeepEqual(current, p) || !p.Confirmable || p.ZeroMatches || len(p.Changes) == 0 || validate == nil {
			return types.ErrGitPreviewInvalid
		}
		if p.Counts[types.GitPendingDisable] > 0 && !confirmRemoval {
			return types.ErrGitRemovalRequired
		}
		// SHARE 同时保护尚无映射的路径。并发写入时立即失败，避免与映射写事务互等。
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("LOCK TABLE git_bindings IN SHARE MODE NOWAIT").Error; err != nil {
				return err
			}
		}
		rows, err := gitBindings(tx, &ds)
		if err != nil {
			return err
		}
		if err := validate(&ds, rows); err != nil {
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
		return tx.Create(task).Error
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

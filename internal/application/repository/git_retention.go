package repository

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const gitHistoryDays = 90

// 当前发布、成功指纹、人工修改、停用及故障恢复仍依赖原任务和文件结果。
const retiredGitTasks = `t.status IN ('completed','partial','failed') AND COALESCE(t.finished_at,t.created_at) < ?
 AND NOT EXISTS (SELECT 1 FROM git_publications g WHERE g.task_id=t.id)
 AND NOT EXISTS (SELECT 1 FROM git_recovery c WHERE c.task_id=t.id AND c.lease_until>?)
 AND NOT EXISTS (SELECT 1 FROM git_disable_items d WHERE d.task_id=t.id AND d.status NOT IN ('restored','failed'))
 AND NOT EXISTS (SELECT 1 FROM git_disable_items d WHERE d.task_id=t.id AND d.reason='verification_failed')
 AND NOT EXISTS (SELECT 1 FROM git_publish_results r WHERE r.task_id=t.id AND (
    r.status IN ('submitted','queued','processing','uncertain') OR r.chunks_manually_edited OR r.tags_manually_edited
    OR (r.status='failed' AND (r.intent_id<>'' OR r.reason IN ('submission_failed','native_failed','write_rejected','claim_failed','invalid_content','target_missing','target_unhealthy')))
    OR EXISTS (SELECT 1 FROM git_publications g WHERE g.tenant_id=p.tenant_id AND g.knowledge_base_id=p.knowledge_base_id
      AND g.data_source_id=p.data_source_id AND g.external_id=r.external_id AND g.knowledge_id=r.knowledge_id
      AND g.published_sha=r.published_sha AND r.status='completed')))`

func (r *DataSourceRepository) CleanupGitHistory(ctx context.Context, now time.Time) error {
	const batch = 100
	now = now.UTC()
	for {
		var rows []struct {
			ID, PreviewID, KnowledgeBaseID, DataSourceID string
			TenantID                                     uint64
			PublicationVersion                           int
		}
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := gitWriteLock(tx, ""); err != nil {
				return err
			}
			q := tx.Table("git_preview_tasks t").Select("t.id,t.preview_id,t.publication_version,p.tenant_id,p.knowledge_base_id,p.data_source_id").Joins("JOIN git_previews p ON p.id=t.preview_id").Where(retiredGitTasks, now.AddDate(0, 0, -gitHistoryDays), now)
			if tx.Dialector.Name() == "postgres" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE", Table: clause.Table{Name: "t"}, Options: "SKIP LOCKED"})
			}
			if err := q.Order("t.created_at,t.id").Limit(batch).Find(&rows).Error; err != nil || len(rows) == 0 {
				return err
			}
			tasks, previews := make([]string, len(rows)), make([]string, len(rows))
			for i, row := range rows {
				tasks[i], previews[i] = row.ID, row.PreviewID
				if row.PublicationVersion != 1 {
					continue
				}
				if err := tx.Exec(`INSERT INTO git_retired_publications (tenant_id,knowledge_base_id,data_source_id,retired_count) VALUES (?,?,?,1)
 ON CONFLICT (tenant_id,knowledge_base_id,data_source_id) DO UPDATE SET retired_count=git_retired_publications.retired_count+1`, row.TenantID, row.KnowledgeBaseID, row.DataSourceID).Error; err != nil {
					return err
				}
			}
			for _, table := range []string{"git_publish_attempts", "git_publish_results", "git_disable_items", "git_recovery"} {
				if err := tx.Exec("DELETE FROM "+table+" WHERE task_id IN ?", tasks).Error; err != nil {
					return err
				}
			}
			if err := tx.Exec("DELETE FROM git_preview_tasks WHERE id IN ?", tasks).Error; err != nil {
				return err
			}
			return tx.Exec("DELETE FROM git_previews WHERE id IN ?", previews).Error
		})
		if err != nil || len(rows) < batch {
			return err
		}
	}
}

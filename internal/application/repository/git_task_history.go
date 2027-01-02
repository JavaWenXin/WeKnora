package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func gitTaskStatus(status string) map[string]any {
	fields := map[string]any{"status": status}
	switch status {
	case "completed", "partial", "failed":
		fields["finished_at"] = time.Now().UTC()
	}
	return fields
}

func sourceGitTasks(tx *gorm.DB, ds *types.DataSource) *gorm.DB {
	return tx.Table("git_previews p").Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").
		Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=?", ds.TenantID, ds.KnowledgeBaseID, ds.ID).
		Where("p.consumed_at IS NOT NULL AND t.publication_version IN (1,?) AND t.status<>'pending'", types.GitDisableTaskVersion)
}

func createGitTask(tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, t *types.GitPreviewTask) error {
	t.TriggerType, t.AuthorizedBy = types.GitTriggerManual, p.UserID
	if p.Automatic {
		if err := attachGitPublication(tx, ds, p, t); err != nil {
			return err
		}
	}
	if t.Status == "completed" {
		t.FinishedAt = &t.CreatedAt
	}
	var prior []string
	if err := sourceGitTasks(tx, ds).Where("t.publication_version=1").Order("t.created_at DESC,t.id DESC").Limit(1).Pluck("t.commit_sha", &prior).Error; err != nil {
		return err
	}
	if len(prior) > 0 {
		t.FromSHA = prior[0]
	}
	return tx.Create(t).Error
}

func (r *DataSourceRepository) GitHistory(ctx context.Context, ds *types.DataSource, page, size int) (*types.GitHistory, error) {
	user := types.CallerFromContext(ctx).UserID
	if err := r.CheckGitPreviewMember(ctx, ds.TenantID, user); err != nil {
		return nil, err
	}
	tx := r.db.WithContext(ctx)
	view := &types.GitHistory{Tasks: []types.GitHistoryTask{}, Alerts: []string{}}
	q := recentGitTasks(tx, ds)
	if err := q.Count(&view.Total).Error; err != nil {
		return nil, err
	}
	var rows []struct {
		types.GitHistoryTask            `gorm:"embedded"`
		CountsJSON                      string
		PublicationVersion, ChangeCount int
	}
	metadata := `json_extract(p.payload,'$.counts') AS counts_json,json_extract(p.payload,'$.rewritten_from') AS rewritten_from`
	if tx.Dialector.Name() == "postgres" {
		metadata = `p.payload::jsonb->>'counts' AS counts_json,p.payload::jsonb->>'rewritten_from' AS rewritten_from`
	}
	if err := q.Select(`t.id,t.preview_id,t.created_at,t.finished_at,t.status,t.trigger_type AS trigger,
 COALESCE(NULLIF(t.authorized_by,''),p.user_id) AS authorized_by,t.commit_sha AS sha,t.from_sha,
 t.publication_version,t.change_count,` + metadata).
		Order("t.created_at DESC,t.id DESC").Limit(size).Offset((page - 1) * size).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.PublicationVersion == types.GitDisableTaskVersion {
			row.Counts = map[string]int{types.GitPendingDisable: row.ChangeCount}
		} else if err := json.Unmarshal([]byte(row.CountsJSON), &row.Counts); err != nil {
			return nil, err
		}
		if row.Status == types.GitTaskWaiting {
			row.Status = "queued"
		}
		view.Tasks = append(view.Tasks, row.GitHistoryTask)
	}
	if err := gitHistoryResults(tx, view.Tasks); err != nil {
		return nil, err
	}
	alerts, err := r.GitAlerts(ctx, ds)
	view.Alerts = alerts
	return view, err
}

func gitHistoryResults(tx *gorm.DB, tasks []types.GitHistoryTask) error {
	if len(tasks) == 0 {
		return nil
	}
	ids := make([]string, len(tasks))
	byID := make(map[string]map[string]int, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].ID
		tasks[i].Results = make(map[string]int)
		byID[ids[i]] = tasks[i].Results
	}
	var results []struct {
		TaskID, Status string
		Total          int
	}
	err := tx.Raw(`SELECT task_id,status,count(*) AS total FROM git_publish_results WHERE task_id IN ? GROUP BY task_id,status
 UNION ALL SELECT d.task_id,d.status,count(*) AS total FROM git_disable_items d
 JOIN git_preview_tasks t ON t.id=d.task_id WHERE d.task_id IN ? AND t.publication_version=? GROUP BY d.task_id,d.status`, ids, ids, types.GitDisableTaskVersion).Scan(&results).Error
	if err != nil {
		return err
	}
	for _, result := range results {
		byID[result.TaskID][result.Status] += result.Total
	}
	return nil
}

func (r *DataSourceRepository) GitAlerts(ctx context.Context, ds *types.DataSource) ([]string, error) {
	tx := r.db.WithContext(ctx)
	alerts := []string{}
	switch ds.ErrorMessage {
	case GitAuthorizationFailed, types.GitRetryExhausted, types.GitCheckFailure:
		alerts = append(alerts, ds.ErrorMessage)
	case "", types.GitRetryPending:
	default:
		if ds.Status == types.DataSourceStatusPaused {
			alerts = append(alerts, "git_paused")
		}
	}
	var pending bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM git_publications WHERE tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND disable_approval_pending=true)`, ds.TenantID, ds.KnowledgeBaseID, ds.ID).Scan(&pending).Error; err != nil {
		return nil, err
	}
	if pending {
		alerts = append(alerts, "approval_required")
	}
	latest := sourceGitTasks(tx, ds).Select("t.id").Where("t.publication_version=1 AND t.status IN ('completed','partial','failed')").Order("t.created_at DESC,t.id DESC").Limit(1)
	kind := `json_extract(change_data,'$.kind')`
	if tx.Dialector.Name() == "postgres" {
		kind = `change_data::jsonb->>'kind'`
	}
	var conflicts []int
	if err := tx.Table("git_publish_results").Where("task_id IN (?)", latest).Where("status='uncertain' OR (status<>'completed' AND "+kind+"='conflict')").Limit(1).Pluck("ordinal", &conflicts).Error; err != nil {
		return nil, err
	}
	if len(conflicts) > 0 {
		alerts = append(alerts, "conflict")
	}
	return alerts, nil
}

func recentGitTasks(tx *gorm.DB, ds *types.DataSource) *gorm.DB {
	return sourceGitTasks(tx, ds).Where("COALESCE(t.finished_at,t.created_at)>=? OR t.status IN ('queued','running','processing','waiting')", time.Now().UTC().AddDate(0, 0, -gitHistoryDays))
}

func (r *DataSourceRepository) GitHistoryTask(ctx context.Context, ds *types.DataSource, previewID string) (*types.GitPreviewTask, error) {
	if err := r.CheckGitPreviewMember(ctx, ds.TenantID, types.CallerFromContext(ctx).UserID); err != nil {
		return nil, err
	}
	db := r.db.WithContext(ctx)
	var row struct {
		types.GitPreviewTask
		UserID string
	}
	if err := recentGitTasks(db, ds).Where("p.id=?", previewID).Select("t.*,p.user_id").Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, datasource.ErrDataSourceNotFound
		}
		return nil, err
	}
	if row.PublicationVersion == types.GitDisableTaskVersion {
		scope := &types.GitPreview{ID: previewID, TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: ds.ID, UserID: row.UserID}
		task, _, err := loadDisableTask(db, scope)
		return task, err
	}
	_, task, err := gitTaskHeader(db.Where("t.id=?", row.ID))
	return task, err
}

func attachGitPublication(tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, t *types.GitPreviewTask) error {
	var check types.GitCheckState
	if json.Unmarshal(ds.LastSyncResult, &check) != nil || check.Lease == "" || check.Active == nil || check.Active.Target != p.SHA || check.Active.Version != p.ConfigVersion {
		return types.ErrGitClaimInvalid
	}
	t.TriggerType, t.AuthorizedBy = check.Trigger, check.AuthorizedBy
	check.Active, check.Retry = nil, nil
	check.TaskID, check.SHA, check.Version, check.Status = t.ID, p.SHA, p.ConfigVersion, types.GitCheckPublishing
	return saveGitCheck(tx, ds, check)
}

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func gitCAS(q *gorm.DB) error {
	if q.Error != nil {
		return q.Error
	}
	if q.RowsAffected != 1 {
		return types.ErrGitClaimInvalid
	}
	return nil
}

func (r *DataSourceRepository) GitTaskPreviewBefore(ctx context.Context, scope *types.GitPreview, before *types.GitPreviewTask) (string, error) {
	q := r.db.WithContext(ctx).Table("git_previews p").Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").
		Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND p.user_id=? AND p.consumed_at IS NOT NULL AND t.status<>'pending' AND t.publication_version IN (1,?)", scope.TenantID, scope.KnowledgeBaseID, scope.DataSourceID, scope.UserID, types.GitDisableTaskVersion)
	if before != nil {
		q = q.Where("t.status IN ('partial','failed') AND (t.created_at,t.id)<(?,?)", before.CreatedAt, before.ID)
	}
	var ids []string
	if err := q.Order("t.created_at DESC,t.id DESC").Limit(1).Pluck("p.id", &ids).Error; err != nil {
		return "", err
	}
	if len(ids) == 0 {
		if before == nil {
			return "", datasource.ErrDataSourceNotFound
		}
		return "", nil
	}
	return ids[0], nil
}

func (r *DataSourceRepository) StartGitTask(ctx context.Context, id, from string, generation int) (*types.GitPreview, *types.GitPreviewTask, error) {
	if from != "queued" && from != "processing" {
		return nil, nil, types.ErrGitClaimInvalid
	}
	var p *types.GitPreview
	var task types.GitPreviewTask
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "sqlite" {
			if err := tx.Exec("UPDATE git_preview_tasks SET id=id WHERE id=? AND status=?", id, from).Error; err != nil {
				return err
			}
		}
		var scope gitPreviewRecord
		if err := tx.Table("git_previews p").Select("p.tenant_id,p.knowledge_base_id,p.data_source_id").Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").Where("t.id=? AND t.status=? AND t.generation=?", id, from, generation).Take(&scope).Error; err != nil {
			return err
		}
		ds, err := lockGitPublication(tx, scope.TenantID, scope.KnowledgeBaseID, scope.DataSourceID)
		if err != nil {
			return err
		}
		if err := gitCAS(tx.Model(&task).Where("id=? AND status=? AND generation=?", id, from, generation).Updates(map[string]any{"status": "running", "generation": generation + 1})); err != nil {
			return err
		}
		if err := acquireGitLease(tx, id); err != nil {
			return err
		}
		auth, err := authorizeGitPublication(ctx, tx, ds, id)
		if err != nil {
			return err
		}
		p, task = auth.GitPreview, *auth.task
		p.ExecutionGeneration = task.Generation
		if from == "queued" {
			if err := applyGitSelection(ctx, tx, ds, auth); err != nil {
				return err
			}
		}
		if from == "queued" && generation > 0 {
			return releaseUnwrittenGitClaims(tx, auth)
		}
		return nil
	})
	return p, &task, err
}

func (r *DataSourceRepository) CheckGitExecution(ctx context.Context, p *types.GitPreview, id string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
		if err != nil {
			return err
		}
		current, err := authorizeGitPublication(ctx, tx, ds, id)
		if err != nil {
			return err
		}
		if current.task.Generation != p.ExecutionGeneration || current.ID != p.ID || current.UserID != p.UserID || current.SHA != p.SHA {
			return types.ErrGitClaimInvalid
		}
		return nil
	})
}

func (r *DataSourceRepository) GitResults(ctx context.Context, task *types.GitPreviewTask, start, count int) ([]types.GitPublishResult, error) {
	if task == nil || start < 0 || count < 1 || count > 100 || start > task.ChangeCount-count {
		return nil, types.ErrGitPreviewInvalid
	}
	if task.PublicationVersion == types.GitDisableTaskVersion {
		var rows []gitDisableItem
		if err := r.db.WithContext(ctx).Where("task_id=? AND ordinal>=?", task.ID, start).Order("ordinal").Limit(count).Find(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) != count {
			return nil, types.ErrGitPreviewInvalid
		}
		out := make([]types.GitPublishResult, count)
		for i, row := range rows {
			out[i] = types.GitPublishResult{TaskID: task.ID, Ordinal: row.Ordinal, KnowledgeID: row.KnowledgeID, PublishedSHA: row.PublishedSHA, Status: row.Status, Reason: row.Reason, Retryable: task.ChangeCount == 1 && row.Status == "failed" && row.Reason == "verification_failed", GitChange: types.GitChange{Kind: types.GitPendingDisable, Path: row.Path, BindingVersion: row.BindingVersion}}
		}
		return out, nil
	}
	var rows []gitResultRow
	err := r.db.WithContext(ctx).Table("git_publish_results").Where("task_id=? AND ordinal>=?", task.ID, start).Order("ordinal").Limit(count).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) != count {
		return nil, types.ErrGitPreviewInvalid
	}
	out := make([]types.GitPublishResult, count)
	for i := range rows {
		if rows[i].Ordinal != start+i || rows[i].decode(task.ScopeDigest) != nil {
			return nil, types.ErrGitPreviewInvalid
		}
		out[i] = rows[i].GitPublishResult
	}
	return out, nil
}

func (r *DataSourceRepository) GitProgress(ctx context.Context, id string, start, count int) ([]types.GitPublishResult, error) {
	if start < 0 || count < 1 || count > 100 {
		return nil, types.ErrGitPreviewInvalid
	}
	var rows []types.GitPublishResult
	err := r.db.WithContext(ctx).Select("task_id,ordinal,status,attempt,knowledge_id,previous_id,external_id,intent_id").Where("task_id=? AND ordinal>=? AND ordinal<?", id, start, start+count).Order("ordinal").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) != count {
		return nil, types.ErrGitPreviewInvalid
	}
	return rows, nil
}

func (r *DataSourceRepository) SetGitResult(ctx context.Context, item types.GitPublishResult, from string, generation int) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkGitLease(tx, item.TaskID, generation); err != nil {
			return err
		}
		q := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND status=?", item.TaskID, item.Ordinal, from)
		if from == "submitted" {
			q = q.Where("attempt=?", item.Attempt)
		}
		if err := gitCAS(q.Updates(map[string]any{"status": item.Status, "reason": item.Reason, "attempt": item.Attempt})); err != nil {
			return err
		}
		return recordGitAttempt(tx, item.TaskID, item.Ordinal)
	})
}

func (r *DataSourceRepository) FinishGitTask(ctx context.Context, id, from, status, reason string, generation int) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if from == "running" && reason == "" && (status == "completed" || status == "failed" || status == "partial") {
			if err := finishGitDisables(ctx, tx, id, status); err != nil {
				return err
			}
		}
		if from == "running" {
			if err := checkGitLease(tx, id, generation); err != nil {
				return err
			}
		}
		if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status=? AND generation=?", id, from, generation).Updates(gitTaskStatus(status))); err != nil {
			return err
		}
		if from == "running" && reason == "" && (status == "partial" || status == "failed" || status == "completed") {
			if err := finishGitRetry(tx, id, generation, status); err != nil {
				return err
			}
		}
		if status == "completed" {
			return recordGitSyncSuccess(tx, id)
		}
		if reason == "" {
			return nil
		}
		if reason == GitAuthorizationFailed {
			if err := pauseGitTask(tx, id); err != nil {
				return err
			}
			reason = "task_invalid"
		}
		if reason == "task_invalid" {
			if err := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND status IN ('submitted','processing')", id).Update("reason", reason).Error; err != nil {
				return err
			}
		}
		return failGitResults(tx, id, generation, reason, []string{"queued"})
	})
}

func (r *DataSourceRepository) FailGitQueued(ctx context.Context, task *types.GitPreviewTask, reason string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkGitLease(tx, task.ID, task.Generation); err != nil {
			return err
		}
		if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status='running' AND generation=?", task.ID, task.Generation).UpdateColumn("status", "running")); err != nil {
			return err
		}
		return failGitResults(tx, task.ID, task.Generation, reason, []string{"queued"})
	})
}

func failGitResults(tx *gorm.DB, id string, generation int, reason string, pending []string) error {
	history := tx.Exec(`INSERT INTO git_publish_attempts(task_id,ordinal,generation,attempt,knowledge_id,intent_id,status,reason)
 SELECT task_id,ordinal,?,attempt,knowledge_id,intent_id,'failed',? FROM git_publish_results WHERE task_id=? AND status IN ?`, generation, reason, id, pending)
	if history.Error != nil {
		return history.Error
	}
	result := tx.Model(&types.GitPublishResult{}).Where("task_id=? AND status IN ?", id, pending).Updates(map[string]any{"status": "failed", "reason": reason})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != history.RowsAffected {
		return types.ErrGitClaimInvalid
	}
	return touchGitProgress(tx, id)
}

type gitWriteKey struct{}

func WithGitWrite(ctx context.Context, c types.GitClaim, ordinal int) context.Context {
	return context.WithValue(ctx, gitWriteKey{}, gitWrite{GitClaim: c, ordinal: ordinal})
}

func WithGitResume(ctx context.Context, c types.GitClaim, ordinal int) context.Context {
	return context.WithValue(ctx, gitWriteKey{}, gitWrite{GitClaim: c, ordinal: ordinal, resume: true})
}

type gitWrite struct {
	resume bool
	types.GitClaim
	ordinal int
}

func guardGitWrite(ctx context.Context, tx *gorm.DB, before, after *types.Knowledge) error {
	w, ok := ctx.Value(gitWriteKey{}).(gitWrite)
	target := w.KnowledgeID
	if w.ReplacementID != "" {
		target = w.ReplacementID
	}
	if !ok || w.IntentID == "" || after.TenantID != w.TenantID || after.KnowledgeBaseID != w.KnowledgeBaseID || after.Channel != types.ConnectorTypeGitRepo || (before == nil) != (target == "" || w.Missing) {
		return types.ErrGitClaimInvalid
	}
	ds, err := lockGitPublication(tx, w.TenantID, w.KnowledgeBaseID, w.DataSourceID)
	if err != nil {
		return err
	}
	var pub gitPublication
	if err := tx.Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND external_id=? AND intent_id=? AND knowledge_id=?", w.TenantID, w.KnowledgeBaseID, w.DataSourceID, w.ExternalID, w.IntentID, w.KnowledgeID).Take(&pub).Error; err != nil {
		return err
	}
	p, err := authorizeGitPublication(ctx, tx, ds, pub.TaskID)
	if err != nil {
		return err
	}
	c, ordinal, err := p.change(tx, pub.Path)
	if err != nil {
		return err
	}
	if p.task.Generation != w.Generation || ordinal != w.ordinal || p.SHA != pub.IntentSHA || c.BindingVersion != pub.BindingVersion || c.BlobID != pub.IntentBlob || c.FileHash != pub.IntentHash {
		return types.ErrGitClaimInvalid
	}
	if !validGitTarget(after, pub) {
		return types.ErrGitClaimInvalid
	}
	if (c.RecoveryTaskID != "" && w.ReplacementID == "") || (c.RecoveryTaskID == "" && w.ReplacementID != "") {
		return types.ErrGitClaimInvalid
	}
	if (c.RepairTarget() || c.RecoveryTaskID != "") && before != nil {
		if err := lockParseAttempt(tx, before.ID); err != nil {
			return err
		}
	}
	if before != nil {
		var current types.Knowledge
		if before.ID != target || !before.UpdatedAt.Equal(w.TargetUpdatedAt) {
			return types.ErrGitClaimInvalid
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,updated_at,channel,file_name,file_hash,metadata").Where("tenant_id=? AND knowledge_base_id=? AND id=?", w.TenantID, w.KnowledgeBaseID, target).Take(&current).Error; err != nil {
			return err
		}
		if current.Channel != types.ConnectorTypeGitRepo || !current.UpdatedAt.Equal(w.TargetUpdatedAt) {
			return types.ErrGitClaimInvalid
		}
		if err := checkGitManualEdits(tx, target, preserveGitTags(ds)); err != nil {
			return err
		}
		if err := lockGitChunks(tx, w.TenantID, w.KnowledgeBaseID, target, false); err != nil {
			return err
		}
	}
	rows, err := gitBindings(tx.Where("path=?", pub.Path), ds)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return types.ErrGitClaimInvalid
	}
	b := rows[0]
	if b.IntentID != w.IntentID || b.Version != c.BindingVersion || b.KnowledgeID != w.KnowledgeID || b.ExternalID != w.ExternalID {
		return types.ErrGitClaimInvalid
	}
	if err := guardGitRepair(tx, ds, b, c, pub.TaskID, ordinal); err != nil {
		return err
	}
	b.IntentID = ""
	docs, err := gitDocuments(tx.Where("file_name=? OR file_hash=? OR id=? OR CAST(metadata AS TEXT) LIKE ?", after.FileName, after.FileHash, w.KnowledgeID, "%"+w.ExternalID+"%"), w.TenantID, w.KnowledgeBaseID, preserveGitTags(ds))
	if err != nil {
		return err
	}
	if c.RecoveryTaskID != "" {
		old, err := gitRecoveryTarget(tx, ds, p, b, docs, c, true)
		if err != nil {
			return err
		}
		if old.KnowledgeID != target || old.BlobID == c.BlobID || w.Missing {
			return types.ErrGitClaimInvalid
		}
	} else if reason := gitrepo.Conflict(docs, ds.ID, w.ExternalID, b, c); !allowedGitWrite(c, reason, docs) || w.Missing != (reason == "target_missing") {
		return &types.GitConflictError{Reason: reason}
	}
	if err := gitCAS(tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND status='queued'", pub.TaskID, w.ordinal).Updates(map[string]any{"status": "submitted", "knowledge_id": after.ID, "previous_id": w.KnowledgeID, "external_id": w.ExternalID, "intent_id": w.IntentID, "source_url": after.GetMetadata()["source_url"]})); err != nil {
		return err
	}
	return recordGitAttempt(tx, pub.TaskID, w.ordinal)
}

func validGitTarget(k *types.Knowledge, p gitPublication) bool {
	m := k.GetMetadata()
	return k.Channel == types.ConnectorTypeGitRepo && k.FileHash == p.IntentHash && k.FileName == path.Base(p.Path) && m["datasource_id"] == p.DataSourceID && m["external_id"] == p.ExternalID && m["published_sha"] == p.IntentSHA && m["blob_id"] == p.IntentBlob && m["repo_url"] == p.RepoURL && m["branch"] == p.Branch && m["path"] == p.Path && m["source_url"] != ""
}

func gitDocumentResult(tx *gorm.DB, id string) *gorm.DB {
	// 未变更的预览也会引用同一文档，只有实际写入的结果带有意图 ID。
	return tx.Model(&types.GitPublishResult{}).Where("knowledge_id=? AND knowledge_id<>'' AND intent_id<>''", id)
}

func checkGitManualEdits(tx *gorm.DB, id string, preserveTags bool) error {
	var result struct{ TagsManuallyEdited, ChunksManuallyEdited bool }
	if err := gitDocumentResult(tx, id).Select("tags_manually_edited,chunks_manually_edited").Order("chunks_manually_edited DESC,tags_manually_edited DESC").Take(&result).Error; err != nil {
		return err
	}
	if result.TagsManuallyEdited && !preserveTags || result.ChunksManuallyEdited {
		return &types.GitConflictError{Reason: "manually_modified"}
	}
	return nil
}

func lockGitChunks(tx *gorm.DB, tenant uint64, kb, id string, indexed bool) error {
	fields := "content_revision"
	if indexed {
		fields += ",index_status,is_enabled"
	}
	var chunks []struct {
		ContentRevision int
		IndexStatus     string
		IsEnabled       bool
	}
	if err := tx.Table("chunks").Clauses(clause.Locking{Strength: "SHARE"}).Select(fields).Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id=? AND deleted_at IS NULL", tenant, kb, id).Find(&chunks).Error; err != nil {
		return err
	}
	if indexed && len(chunks) == 0 {
		return types.ErrGitClaimInvalid
	}
	for _, c := range chunks {
		if c.ContentRevision > 0 {
			return &types.GitConflictError{Reason: "manually_modified"}
		}
		if indexed && c.IndexStatus == "processing" {
			return types.ErrGitProcessing
		}
		if indexed && (!c.IsEnabled || c.IndexStatus != "ready") {
			return types.ErrGitClaimInvalid
		}
	}
	return nil
}

func checkGitDocumentEdits(tx *gorm.DB, k *types.Knowledge, preserveTags bool) error {
	if err := checkGitDocumentProperties(k); err != nil {
		return err
	}
	return checkGitManualEdits(tx, k.ID, preserveTags)
}

func checkGitDocumentProperties(k *types.Knowledge) error {
	// Git 文件以原文件名在根目录创建，原生解析会改 updated_at，但不会改这些人工属性。
	var custom map[string]any
	if k.Title != k.FileName || k.FolderPath != "" || k.GetMetadata()[types.GitManualDescriptionKey] != "" ||
		len(k.CustomMetadata) > 0 && (json.Unmarshal(k.CustomMetadata, &custom) != nil || len(custom) > 0) {
		return &types.GitConflictError{Reason: "manually_modified"}
	}
	return nil
}

func verifyGitProcessing(tx *gorm.DB, pub gitPublication, id string, preserveTags bool) error {
	if err := lockParseAttempt(tx, id); err != nil {
		return err
	}
	var item types.GitPublishResult
	if err := tx.Where("task_id=? AND intent_id=? AND knowledge_id=? AND previous_id=? AND external_id=? AND status IN ('processing','submitted')", pub.TaskID, pub.IntentID, id, pub.KnowledgeID, pub.ExternalID).Take(&item).Error; err != nil {
		return err
	}
	var k types.Knowledge
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,file_hash,file_name,title,folder_path,custom_metadata,metadata,channel,parse_status,pending_subtasks_count,enable_status,updated_at").Where("tenant_id=? AND knowledge_base_id=? AND id=?", pub.TenantID, pub.KnowledgeBaseID, id).Take(&k).Error; err != nil {
		return err
	}
	if !validGitTarget(&k, pub) || item.SourceURL != k.GetMetadata()["source_url"] || item.Attempt <= 0 {
		return types.ErrGitClaimInvalid
	}
	if id == pub.KnowledgeID {
		if err := verifyGitReparse(tx, item); err != nil {
			return err
		}
	}
	if err := checkGitDocumentEdits(tx, &k, preserveTags); err != nil {
		return err
	}
	var root, embedding types.KnowledgeProcessingSpan
	spans := func() *gorm.DB {
		return tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("attempt,status").Where("knowledge_id=?", id)
	}
	if err := spans().Where("kind=?", types.SpanKindRoot).Order("attempt DESC").Take(&root).Error; err != nil {
		return err
	}
	if root.Attempt != item.Attempt {
		return types.ErrGitClaimInvalid
	}
	if k.ParseStatus == types.ParseStatusFailed || k.ParseStatus == types.ParseStatusCancelled || root.Status == types.SpanStatusFailed || root.Status == types.SpanStatusCancelled {
		return types.ErrGitNativeFailed
	}
	if k.ParseStatus != types.ParseStatusCompleted || root.Status != types.SpanStatusDone {
		return types.ErrGitProcessing
	}
	// 原生超时清理不再扫描已解析完成的文档。
	stalled := time.Since(k.UpdatedAt) >= 2*time.Hour
	if k.PendingSubtasksCount != 0 {
		if stalled {
			return types.ErrGitClaimInvalid
		}
		return types.ErrGitProcessing
	}
	if k.EnableStatus != "enabled" {
		return types.ErrGitClaimInvalid
	}
	if err := spans().Where("attempt=? AND kind=? AND name=?", item.Attempt, types.SpanKindStage, types.StageEmbedding).Order("id DESC").Take(&embedding).Error; err != nil {
		return err
	}
	if embedding.Status != types.SpanStatusDone {
		return types.ErrGitNativeFailed
	}
	if err := lockGitChunks(tx, pub.TenantID, pub.KnowledgeBaseID, id, true); err != nil {
		if errors.Is(err, types.ErrGitProcessing) && stalled {
			return types.ErrGitClaimInvalid
		}
		return err
	}
	if err := gitCAS(tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND status=?", pub.TaskID, item.Ordinal, item.Status).Updates(map[string]any{"status": "completed", "reason": "", "failed_version": "", "attempt": item.Attempt, "published_sha": pub.IntentSHA})); err != nil {
		return err
	}
	return recordGitAttempt(tx, pub.TaskID, item.Ordinal)
}

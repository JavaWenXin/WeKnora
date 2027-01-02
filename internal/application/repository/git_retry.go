package repository

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"time"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func allowedGitWrite(c types.GitChange, reason string, docs types.GitDocuments) bool {
	if c.RepairTarget() {
		return reason == c.Reason && (reason != "target_missing" || !docs.Names[path.Base(c.Path)])
	}
	return reason == "" || reason == "manual_name" && c.CreateSeparate
}

func (r *DataSourceRepository) RetryGitResult(ctx context.Context, scope *types.GitPreview, ordinal, generation int) (*types.GitPreviewTask, error) {
	if scope == nil || ordinal < 0 || generation <= 0 || scope.UserID == "" || scope.UserID != types.CallerFromContext(ctx).UserID {
		return nil, types.ErrGitClaimInvalid
	}
	var task *types.GitPreviewTask
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		waiting, err := gitShouldWait(tx, scope.DataSourceID, scope.ID)
		if err != nil {
			return err
		}
		ds, err := lockGitPublication(tx, scope.TenantID, scope.KnowledgeBaseID, scope.DataSourceID)
		if err != nil {
			return err
		}
		_, t, err := gitTaskHeader(tx.Where("p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND p.user_id=?", scope.ID, ds.TenantID, ds.KnowledgeBaseID, ds.ID, scope.UserID))
		if errors.Is(err, types.ErrGitPreviewInvalid) {
			task, err = retryGitDisable(ctx, tx, ds, scope, ordinal, generation)
			if err == nil && waiting {
				return deferGitTask(tx, task)
			}
			return err
		}
		if err != nil {
			return err
		}
		if t.Generation != generation || ordinal >= t.ChangeCount || (t.Status != "failed" && t.Status != "partial") {
			return types.ErrGitClaimInvalid
		}
		a, err := authorizeGitRetry(ctx, tx, ds, t)
		if err != nil {
			return err
		}
		if err := queueGitFileRetry(tx, ds, a, ordinal, nil); err != nil {
			return err
		}
		task, err = queueGitRetry(tx, t)
		if err == nil && waiting {
			return deferGitTask(tx, task)
		}
		return err
	})
	return task, err
}

func queueGitFileRetry(tx *gorm.DB, ds *types.DataSource, a *gitAuthorization, ordinal int, evidence *gitRetryEvidence) error {
	t := a.task
	var row gitResultRow
	if err := tx.Table("git_publish_results").Where("task_id=? AND ordinal=?", t.ID, ordinal).Take(&row).Error; err != nil {
		return err
	}
	if row.decode(t.ScopeDigest) != nil || !(row.CanRetry() || interruptedGit(row.GitPublishResult)) {
		return types.ErrGitClaimInvalid
	}
	_, attempt, err := checkGitRetry(tx, ds, a, row.GitPublishResult, evidence)
	if err != nil {
		return err
	}
	if row.RepairTarget() && row.Reason == row.GitChange.Reason && row.Attempt == 0 {
		var recorded int64
		if err := tx.Table("git_publish_attempts").Where("task_id=? AND ordinal=? AND status='failed' AND reason=?", t.ID, ordinal, row.Reason).Count(&recorded).Error; err != nil {
			return err
		}
		if recorded == 0 {
			if err := recordGitAttempt(tx, t.ID, ordinal); err != nil {
				return err
			}
		}
	}
	status, reason := "queued", row.RetryReason()
	if interruptedGit(row.GitPublishResult) {
		status, reason = "submitted", ""
	}
	if err := gitCAS(tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND status=?", t.ID, ordinal, row.Status).Updates(map[string]any{"status": status, "attempt": attempt, "reason": reason})); err != nil {
		return err
	}
	return nil
}

func queueGitRetry(tx *gorm.DB, t *types.GitPreviewTask) (*types.GitPreviewTask, error) {
	generation := t.Generation
	if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND generation=? AND status=?", t.ID, generation, t.Status).Updates(map[string]any{"generation": generation + 1, "status": "queued", "finished_at": nil})); err != nil {
		return nil, err
	}
	if err := acquireGitLease(tx, t.ID); err != nil {
		return nil, err
	}
	t.Generation++
	t.Status = "queued"
	t.FinishedAt = nil
	return t, nil
}

func authorizeGitRetry(ctx context.Context, tx *gorm.DB, ds *types.DataSource, t *types.GitPreviewTask) (*gitAuthorization, error) {
	if key, ok := types.TenantAPIKeyScopeFromContext(ctx); ok && (key.KeyID == 0 || key.KeyID != t.APIKeyID) {
		return nil, types.ErrGitClaimInvalid
	}
	a, err := authorizeGitTask(ctx, tx, ds, t.ID)
	if err != nil {
		return nil, err
	}
	if a.UserID != types.CallerFromContext(ctx).UserID || a.task.Generation != t.Generation || a.task.Status != t.Status || t.Generation <= 0 || (t.Status != "failed" && t.Status != "partial") {
		return nil, types.ErrGitClaimInvalid
	}
	var pending []struct {
		Ordinal              int
		Status, Reason, Path string
	}
	if err := tx.Table("git_publish_results gr").Select("gr.ordinal,gr.status,gr.reason,gp.path").
		Joins("LEFT JOIN git_publications gp ON gp.task_id=gr.task_id AND gp.intent_id=gr.intent_id AND gp.intent_id<>'' AND gp.external_id=gr.external_id").
		Where("gr.task_id=? AND (gr.status IN ('queued','processing','submitted') OR gr.reason='preview_required')", t.ID).Find(&pending).Error; err != nil {
		return nil, err
	}
	history := make(gitHistoryAuth)
	for _, item := range pending {
		if item.Status == "queued" || item.Reason != "task_invalid" || item.Path == "" {
			return nil, types.ErrGitClaimInvalid
		}
		c, ordinal, err := a.change(tx, item.Path)
		if err != nil {
			return nil, err
		}
		if ordinal != item.Ordinal || c.RecoveryTaskID == "" {
			return nil, types.ErrGitClaimInvalid
		}
		_, _, err = history.origin(tx, ds, a.UserID, c.RecoveryTaskID, c.Path)
		if err == nil {
			return nil, types.ErrGitClaimInvalid
		}
		if !errors.Is(err, ErrGitAuthorization) {
			return nil, err
		}
	}
	return a, nil
}

func (r *DataSourceRepository) MarkGitRetries(ctx context.Context, ds *types.DataSource, t *types.GitPreviewTask, rows []types.GitPublishResult) {
	if t.Status != "failed" && t.Status != "partial" {
		return
	}
	tx := r.db.WithContext(ctx)
	var a *gitAuthorization
	var evidence *gitRetryEvidence
	for i := range rows {
		if !rows[i].CanRetry() && !interruptedGit(rows[i]) {
			continue
		}
		if a == nil {
			var err error
			err = tx.Transaction(func(locked *gorm.DB) error {
				var authErr error
				a, authErr = authorizeGitRetry(ctx, locked, ds, t)
				return authErr
			})
			if err != nil {
				return
			}
			paths := make([]string, 0, len(rows))
			for _, row := range rows {
				if row.CanRetry() {
					paths = append(paths, row.Path)
				}
			}
			bindings, err := gitBindings(tx.Where("path IN ?", paths), ds)
			if err != nil {
				return
			}
			docs, err := gitDocuments(tx, ds.TenantID, ds.KnowledgeBaseID, preserveGitTags(ds))
			if err != nil {
				return
			}
			evidence = newGitRetryEvidence(bindings, docs)
		}
		_, _, err := checkGitRetry(tx, ds, a, rows[i], evidence)
		rows[i].Retryable = err == nil
	}
}

type gitRetryEvidence struct {
	lock     bool
	bindings map[string]types.GitBinding
	docs     types.GitDocuments
}

func newGitRetryEvidence(bindings []types.GitBinding, docs types.GitDocuments) *gitRetryEvidence {
	evidence := &gitRetryEvidence{bindings: make(map[string]types.GitBinding, len(bindings)), docs: docs}
	for _, b := range bindings {
		evidence.bindings[b.ExternalID] = b
	}
	return evidence
}

func checkGitRetry(tx *gorm.DB, ds *types.DataSource, a *gitAuthorization, row types.GitPublishResult, evidence *gitRetryEvidence) (gitPublication, int, error) {
	var pub gitPublication
	c, i, err := a.change(tx, row.Path)
	if err != nil {
		return pub, 0, err
	}
	if i != row.Ordinal || c != row.GitChange || row.TaskID != a.task.ID {
		return pub, 0, types.ErrGitClaimInvalid
	}
	repo, branch, err := gitrepo.BindingScope(ds)
	if err != nil {
		return pub, 0, err
	}
	external := gitrepo.ExternalID(repo, branch, c.Path)
	if interruptedGit(row) {
		if external != row.ExternalID {
			return pub, 0, types.ErrGitClaimInvalid
		}
		if c.RecoveryTaskID != "" {
			_, old, err := gitRecoveryOrigin(tx, ds, a.UserID, c.RecoveryTaskID, c.Path)
			if err != nil {
				return pub, 0, err
			}
			if old.ExternalID != external || old.PreviousID != row.PreviousID || old.BindingVersion != c.BindingVersion || old.BlobID == c.BlobID {
				return pub, 0, types.ErrGitClaimInvalid
			}
		}
		return pub, 0, verifyUnstartedGit(tx, a, row, nil, preserveGitTags(ds))
	}
	lock := evidence == nil || evidence.lock
	var b types.GitBinding
	var docs types.GitDocuments
	if evidence != nil {
		b = evidence.bindings[external]
		docs = evidence.docs
	} else {
		bindings, err := gitBindings(tx.Where("path=?", c.Path), ds)
		if err != nil {
			return pub, 0, err
		}

		for _, v := range bindings {
			if v.ExternalID == external {
				b = v
			}
		}
	}
	if b.IntentID != "" || b.ManuallyModified || b.Version != c.BindingVersion || b.DataSourceID != "" && !b.Owned || (c.Kind == types.GitAdded) != (b.KnowledgeID == "") || b.PublishedSHA != row.PublishedSHA {
		return pub, 0, types.ErrGitClaimInvalid
	}
	if b.KnowledgeID != "" {
		if err := checkGitManualEdits(tx, b.KnowledgeID, preserveGitTags(ds)); err != nil {
			return pub, 0, err
		}
	}
	if evidence == nil {
		docs, err = gitDocuments(tx.Where("file_name=? OR file_hash=? OR id IN ? OR CAST(metadata AS TEXT) LIKE ?", path.Base(c.Path), c.FileHash, []string{b.KnowledgeID, row.KnowledgeID}, "%"+external+"%"), ds.TenantID, ds.KnowledgeBaseID, preserveGitTags(ds))
		if err != nil {
			return pub, 0, err
		}
	}
	pub = gitPublication{TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: ds.ID, RepoURL: repo, Branch: branch, ExternalID: external, Path: c.Path, KnowledgeID: b.KnowledgeID, FileHash: b.FileHash, PublishedSHA: b.PublishedSHA, BindingVersion: b.Version, TaskID: a.task.ID, IntentID: uuid.NewString(), IntentSHA: a.SHA, IntentBlob: c.BlobID, IntentHash: c.FileHash}
	if c.RecoveryTaskID != "" && row.IntentID == "" {
		old, err := gitRecoveryTarget(tx, ds, a, b, docs, c, lock)
		if err != nil {
			return pub, 0, err
		}
		if old.BlobID != c.BlobID {
			return pub, 0, nil
		}
		if old.KnowledgeID != row.KnowledgeID || old.Attempt != row.Attempt || old.SourceURL != row.SourceURL {
			return pub, 0, types.ErrGitClaimInvalid
		}
		return pub, old.Attempt, nil
	}
	if c.RecoveryTaskID != "" {
		_, old, err := gitRecoveryOrigin(tx, ds, a.UserID, c.RecoveryTaskID, c.Path)
		if err != nil {
			return pub, 0, err
		}
		if old.ExternalID != row.ExternalID || old.PreviousID != row.PreviousID || old.BindingVersion != c.BindingVersion {
			return pub, 0, types.ErrGitClaimInvalid
		}
	}
	native := row.RetryReason() == "native_failed"
	if native {
		ids := docs.External[external]
		if row.ExternalID != external || row.PreviousID != b.KnowledgeID || len(ids) != 1 || ids[0] != row.KnowledgeID || docs.Hashes[c.FileHash] || (b.KnowledgeID != row.KnowledgeID && docs.ByID[b.KnowledgeID].Channel != "") {
			return pub, 0, types.ErrGitClaimInvalid
		}
	} else {
		reason := gitrepo.Conflict(docs, ds.ID, external, b, c)
		if !allowedGitWrite(c, reason, docs) || c.RepairTarget() && row.KnowledgeID != b.KnowledgeID {
			return pub, 0, types.ErrGitClaimInvalid
		}
		if c.RepairTarget() {
			attempt, err := verifyGitRepairBase(tx, ds, b, row, lock)
			return pub, attempt, err
		}
		return pub, 0, nil
	}
	k, root, err := gitRetryDocument(tx, ds, row.KnowledgeID, lock)
	if err != nil {
		return pub, 0, err
	}
	if root.Attempt != row.Attempt || !validGitTarget(&k, pub) || row.SourceURL != k.GetMetadata()["source_url"] || row.FailedVersion != k.UpdatedAt.UTC().Format(time.RFC3339Nano) {
		return pub, 0, types.ErrGitClaimInvalid
	}
	if k.ParseStatus == types.ParseStatusCompleted && root.Status == types.SpanStatusDone {
		var stage types.KnowledgeProcessingSpan
		if err := tx.Where("knowledge_id=? AND attempt=? AND kind=? AND name=?", k.ID, row.Attempt, types.SpanKindStage, types.StageEmbedding).Order("id DESC").Take(&stage).Error; err != nil {
			return pub, 0, err
		}
		if stage.Status != types.SpanStatusFailed && stage.Status != types.SpanStatusCancelled && stage.Status != types.SpanStatusSkipped {
			return pub, 0, types.ErrGitClaimInvalid
		}
	}
	return pub, root.Attempt, nil
}

func gitRetryDocument(tx *gorm.DB, ds *types.DataSource, id string, lock bool) (types.Knowledge, types.KnowledgeProcessingSpan, error) {
	var k types.Knowledge
	var root types.KnowledgeProcessingSpan
	if lock {
		if err := lockParseAttempt(tx, id); err != nil {
			return k, root, err
		}
	}

	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=? AND knowledge_base_id=?", id, ds.TenantID, ds.KnowledgeBaseID).Take(&k).Error; err != nil {
		return k, root, err
	}
	if err := checkGitDocumentEdits(tx, &k, preserveGitTags(ds)); err != nil {
		return k, root, err
	}
	if err := lockGitChunks(tx, ds.TenantID, ds.KnowledgeBaseID, k.ID, false); err != nil {
		return k, root, err
	}
	if k.FilePath == "" || k.PendingSubtasksCount != 0 || k.IsManual() || k.ParseStatus != types.ParseStatusCompleted && k.ParseStatus != types.ParseStatusFailed && k.ParseStatus != types.ParseStatusCancelled {
		return k, root, types.ErrGitClaimInvalid
	}

	if err := tx.Where("knowledge_id=? AND kind=?", k.ID, types.SpanKindRoot).Order("attempt DESC").Take(&root).Error; err != nil {
		return k, root, err
	}
	if root.Attempt <= 0 || root.Status != types.SpanStatusDone && root.Status != types.SpanStatusFailed && root.Status != types.SpanStatusCancelled {
		return k, root, types.ErrGitClaimInvalid
	}
	var processing int64
	if err := tx.Table("chunks").Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id=? AND deleted_at IS NULL AND index_status='processing'", ds.TenantID, ds.KnowledgeBaseID, k.ID).Count(&processing).Error; err != nil {
		return k, root, err
	}
	if processing != 0 {
		return k, root, types.ErrGitProcessing
	}
	return k, root, nil
}

func verifyGitRepairBase(tx *gorm.DB, ds *types.DataSource, b types.GitBinding, row types.GitPublishResult, lock bool) (int, error) {
	if !b.Owned || b.KnowledgeID == "" || b.KnowledgeID != row.KnowledgeID || b.Version != row.BindingVersion || b.SourceURL != row.SourceURL || b.PublishedSHA != row.PublishedSHA || b.ManuallyModified {
		return 0, types.ErrGitClaimInvalid
	}
	var original struct {
		Result      gitResultRow `gorm:"embedded"`
		ScopeDigest string
	}
	if err := tx.Table("git_publish_results r").Select("r.*,t.scope_digest").Joins("JOIN git_preview_tasks t ON t.id=r.task_id AND t.commit_sha=r.published_sha").Joins("JOIN git_previews p ON p.id=t.preview_id AND p.consumed_at IS NOT NULL").Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND r.knowledge_id=? AND r.external_id=? AND r.status='completed' AND r.published_sha=? AND r.intent_id<>''", ds.TenantID, ds.KnowledgeBaseID, ds.ID, b.KnowledgeID, b.ExternalID, b.PublishedSHA).Order("r.attempt DESC").Take(&original).Error; err != nil {
		return 0, err
	}
	if original.Result.decode(original.ScopeDigest) != nil || original.Result.Attempt <= 0 || original.Result.SourceURL != b.SourceURL || original.Result.BlobID != b.BlobID || original.Result.FileHash != b.FileHash || original.Result.Path != row.Path || original.Result.BindingVersion+1 != b.Version {
		return 0, types.ErrGitClaimInvalid
	}
	if row.GitChange.Reason == "target_missing" {
		var live int64
		if err := tx.Model(&types.Knowledge{}).Where("tenant_id=? AND id=?", ds.TenantID, b.KnowledgeID).Count(&live).Error; err != nil {
			return 0, err
		}
		if live != 0 {
			return 0, types.ErrGitClaimInvalid
		}
		return 0, nil
	}
	k, root, err := gitRetryDocument(tx, ds, b.KnowledgeID, lock)
	if err != nil {
		return 0, err
	}
	if root.Attempt != original.Result.Attempt || k.UpdatedAt.UTC().Format(time.RFC3339Nano) != b.TargetVersion || k.EnableStatus != "enabled" {
		return 0, types.ErrGitClaimInvalid
	}
	if row.BlobID != b.BlobID {
		return 0, nil
	}
	return root.Attempt, nil
}

func guardGitRepair(tx *gorm.DB, ds *types.DataSource, b types.GitBinding, c types.GitChange, task string, ordinal int) error {
	if !c.RepairTarget() {
		return nil
	}
	var row types.GitPublishResult
	if err := tx.Where("task_id=? AND ordinal=? AND status='queued' AND attempt=0 AND intent_id=''", task, ordinal).Take(&row).Error; err != nil {
		return err
	}
	row.GitChange = c
	n, err := verifyGitRepairBase(tx, ds, b, row, true)
	if err != nil {
		return err
	}
	if n != 0 {
		return types.ErrGitClaimInvalid
	}
	return nil
}

type gitReparseKey struct{}
type gitReparse struct {
	scope types.GitPreview
	row   types.GitPublishResult
	url   string
}

func WithGitReparse(ctx context.Context, p *types.GitPreview, row types.GitPublishResult, url string) context.Context {
	return context.WithValue(ctx, gitReparseKey{}, gitReparse{*p, row, url})
}

func (w gitReparse) begin(ctx context.Context, tx *gorm.DB, k *types.Knowledge) error {
	p, row := w.scope, w.row
	ds, err := lockGitPublication(tx, p.TenantID, p.KnowledgeBaseID, p.DataSourceID)
	if err != nil {
		return err
	}
	a, err := authorizeGitPublication(ctx, tx, ds, row.TaskID)
	if err != nil {
		return err
	}
	if a.task.Generation != p.ExecutionGeneration || a.ID != p.ID || a.UserID != p.UserID || k.ID != row.KnowledgeID || k.TenantID != p.TenantID || k.KnowledgeBaseID != p.KnowledgeBaseID || w.url == "" {
		return types.ErrGitClaimInvalid
	}
	pub, n, err := checkGitRetry(tx, ds, a, row, nil)
	if err != nil {
		return err
	}
	if n <= 0 || n != row.Attempt {
		return types.ErrGitClaimInvalid
	}
	if pub.KnowledgeID == "" {
		if err := tx.Create(&pub).Error; err != nil {
			return err
		}
	} else {
		if err := gitCAS(tx.Model(&gitPublication{}).Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND external_id=? AND knowledge_id=? AND intent_id=''", p.TenantID, p.KnowledgeBaseID, p.DataSourceID, pub.ExternalID, pub.KnowledgeID).Updates(map[string]any{"task_id": pub.TaskID, "intent_id": pub.IntentID, "intent_sha": pub.IntentSHA, "intent_hash": pub.IntentHash, "intent_blob": pub.IntentBlob, "binding_version": pub.BindingVersion})); err != nil {
			return err
		}
	}
	if row.SourceURL != w.url {
		if row.Reason != "target_unhealthy" && row.RecoveryTaskID == "" {
			return types.ErrGitClaimInvalid
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(k.Metadata, &m); err != nil {
			return err
		}
		m["source_url"], _ = json.Marshal(w.url)
		m["published_sha"], _ = json.Marshal(p.SHA)
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if err := gitCAS(tx.Model(&types.Knowledge{}).Where("id=? AND tenant_id=? AND knowledge_base_id=? AND updated_at=?", k.ID, k.TenantID, k.KnowledgeBaseID, k.UpdatedAt).UpdateColumn("metadata", types.JSON(data))); err != nil {
			return err
		}
	}
	if err := gitCAS(tx.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=? AND status='queued' AND attempt=? AND knowledge_id=? AND intent_id=? AND reason=?", row.TaskID, row.Ordinal, n, k.ID, row.IntentID, row.Reason).Updates(map[string]any{"status": "processing", "attempt": n + 1, "external_id": pub.ExternalID, "previous_id": pub.KnowledgeID, "intent_id": pub.IntentID, "reason": "", "source_url": w.url})); err != nil {
		return err
	}
	return recordGitAttempt(tx, row.TaskID, row.Ordinal)
}

func verifyGitReparse(tx *gorm.DB, row types.GitPublishResult) error {
	if row.Attempt < 2 {
		return types.ErrGitClaimInvalid
	}
	var count int64
	err := tx.Table("git_publish_attempts").Where("task_id=? AND ordinal=? AND attempt=? AND status='processing' AND knowledge_id=? AND intent_id=?", row.TaskID, row.Ordinal, row.Attempt, row.KnowledgeID, row.IntentID).Count(&count).Error
	if err != nil {
		return err
	}
	if count != 1 {
		return types.ErrGitClaimInvalid
	}
	return nil
}

func interruptedGit(row types.GitPublishResult) bool {
	return row.Status == "uncertain" && row.Reason == "completion_unverified" && row.Attempt == 0 && row.IntentID != "" && row.KnowledgeID != "" && (row.Kind == types.GitAdded || row.Kind == types.GitUpdated || row.RepairTarget())
}

func verifyUnstartedGit(tx *gorm.DB, a *gitAuthorization, row types.GitPublishResult, expected *types.Knowledge, preserveTags bool) error {
	var pub gitPublication
	if err := tx.Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND task_id=? AND intent_id=? AND external_id=? AND knowledge_id=?", a.TenantID, a.KnowledgeBaseID, a.DataSourceID, a.task.ID, row.IntentID, row.ExternalID, row.PreviousID).Take(&pub).Error; err != nil {
		return err
	}
	if pub.IntentID == "" || pub.IntentSHA != a.SHA || pub.Path != row.Path || pub.IntentBlob != row.BlobID || pub.IntentHash != row.FileHash || pub.BindingVersion != row.BindingVersion || row.Attempt != 0 {
		return types.ErrGitClaimInvalid
	}
	var k types.Knowledge
	if err := tx.Where("tenant_id=? AND knowledge_base_id=? AND id=?", a.TenantID, a.KnowledgeBaseID, row.KnowledgeID).Take(&k).Error; err != nil {
		return err
	}
	if !validGitTarget(&k, pub) || k.GetMetadata()["source_url"] != row.SourceURL || k.ParseStatus != "pending" || k.EnableStatus != "disabled" || k.PendingSubtasksCount != 0 || k.FilePath == "" || k.FileSize != row.Size || k.UpdatedAt.Before(k.CreatedAt) {
		return types.ErrGitClaimInvalid
	}
	if expected != nil && (!expected.UpdatedAt.Equal(k.UpdatedAt) || expected.FilePath != k.FilePath || expected.FileHash != k.FileHash || expected.FileName != k.FileName || expected.FileType != k.FileType) {
		return types.ErrGitClaimInvalid
	}
	if err := checkGitDocumentEdits(tx, &k, preserveTags); err != nil {
		return err
	}
	var submitted struct{ RecordedAt time.Time }
	err := tx.Table("git_publish_attempts").Select("recorded_at").Where(`task_id=? AND ordinal=? AND knowledge_id=? AND intent_id=? AND status='submitted' AND attempt=0
 AND NOT EXISTS(SELECT 1 FROM knowledge_processing_spans WHERE knowledge_id=?) AND NOT EXISTS(SELECT 1 FROM chunks WHERE knowledge_id=?) AND NOT EXISTS(SELECT 1 FROM git_bindings WHERE knowledge_id=?)`, row.TaskID, row.Ordinal, k.ID, row.IntentID, k.ID, k.ID, k.ID).Order("recorded_at").Take(&submitted).Error
	if err != nil {
		return err
	}
	// 旧版分别读取两个时间戳，提交事务开始后发生的修改不属于创建过程。
	if !k.UpdatedAt.Equal(k.CreatedAt) && k.UpdatedAt.After(submitted.RecordedAt) {
		return types.ErrGitClaimInvalid
	}
	return nil
}

func transientGitFiles(tx *gorm.DB, id string) *gorm.DB {
	return tx.Table("git_publish_results").Where("task_id=? AND status='failed' AND reason IN ?", id, []string{"native_failed", "submission_failed"})
}

func finishGitRetry(tx *gorm.DB, id string, generation int, status string) error {
	p, _, err := gitTaskHeader(tx.Where("t.id=?", id))
	if err != nil {
		return err
	}
	var ds types.DataSource
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=?", p.DataSourceID, p.TenantID).Take(&ds).Error; err != nil {
		return err
	}
	var st types.GitCheckState
	if len(ds.LastSyncResult) > 0 && json.Unmarshal(ds.LastSyncResult, &st) != nil {
		return types.ErrGitClaimInvalid
	}
	if p.ConfigVersion != gitrepo.ConfigVersion(&ds, utils.GetMaxFileSize()) || ds.ErrorMessage == GitAuthorizationFailed {
		return nil
	}
	if status == "completed" {
		if st.TaskID != id {
			return nil
		}
		st.Retry = nil
		ds.ErrorMessage = ""
		st.Status = status
		return saveGitCheck(tx, &ds, st)
	}
	var count int64
	if err := transientGitFiles(tx, id).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 && (st.Retry == nil || st.Retry.TaskID != id) {
		return nil
	}
	if st.Retry != nil && st.Retry.TaskID != id {
		st.Retry = nil
	}
	st.Status = status
	st.TaskID = id
	if count == 0 {
		st.Retry = nil
		ds.ErrorMessage = types.GitCheckFailure
	} else {
		ds.ErrorMessage = scheduleGitRetry(&st, time.Now(), types.GitRetry{TaskID: id, Generation: generation, GitCheckActor: types.GitCheckActor{User: p.UserID}, Version: p.ConfigVersion})
	}
	return saveGitCheck(tx, &ds, st)
}

func reserveGitRetry(ctx context.Context, tx *gorm.DB, ds *types.DataSource, retry *types.GitRetry) (*types.GitPreviewTask, error) {
	p, t, err := gitTaskHeader(tx.Where("t.id=? AND p.data_source_id=? AND p.tenant_id=? AND p.knowledge_base_id=?", retry.TaskID, ds.ID, ds.TenantID, ds.KnowledgeBaseID))
	if err != nil {
		return nil, err
	}
	if t.Generation != retry.Generation || (t.Status != "partial" && t.Status != "failed") {
		return nil, nil
	}
	var newer int64
	if err := tx.Table("git_preview_tasks t").Joins("JOIN git_previews p ON p.id=t.preview_id").Where("p.data_source_id=? AND t.created_at>? AND t.publication_version=1", ds.ID, t.CreatedAt).Count(&newer).Error; err != nil || newer > 0 {
		return nil, err
	}
	ctx = types.WithCaller(ctx, types.Caller{UserID: p.UserID, TenantID: p.TenantID})
	a, err := authorizeGitRetry(ctx, tx, ds, t)
	if err != nil {
		return nil, err
	}
	var ordinals []int
	if err := transientGitFiles(tx, t.ID).Pluck("ordinal", &ordinals).Error; err != nil {
		return nil, err
	}
	bindings, err := gitBindings(tx, ds)
	if err != nil {
		return nil, err
	}
	docs, err := gitDocuments(tx, ds.TenantID, ds.KnowledgeBaseID, preserveGitTags(ds))
	if err != nil {
		return nil, err
	}
	evidence := newGitRetryEvidence(bindings, docs)
	evidence.lock = true
	queued := false
	for _, ordinal := range ordinals {
		err := queueGitFileRetry(tx, ds, a, ordinal, evidence)
		var conflict *types.GitConflictError
		if errors.Is(err, ErrGitAuthorization) {
			return nil, err
		}
		if errors.As(err, &conflict) || errors.Is(err, types.ErrGitClaimInvalid) || errors.Is(err, types.ErrGitProcessing) || errors.Is(err, types.ErrGitSourceOccupied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		queued = true
	}
	if !queued {
		return nil, nil
	}
	return queueGitRetry(tx, t)
}

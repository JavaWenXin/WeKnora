package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/hibiken/asynq"
)

var errGitFileRejected = errors.New("git file rejected before persistence")

func fileCreationRejection(channel string, err error) error {
	if channel == types.ConnectorTypeGitRepo {
		return errors.Join(errGitFileRejected, err)
	}
	return err
}

type gitExecutorStore interface {
	MarkGitRetries(context.Context, *types.DataSource, *types.GitPreviewTask, []types.GitPublishResult)
	RetryGitResult(context.Context, *types.GitPreview, int, int) (*types.GitPreviewTask, error)
	ReserveGitRecoveries(context.Context) ([]types.GitPreviewTask, error)
	RenewGitLease(context.Context, string, int) error
	FailGitQueued(context.Context, *types.GitPreviewTask, string) error
	LoadGitCheckpoint(context.Context, *types.GitPreview, *types.GitPreviewTask) (types.GitCheckpoint, error)
	SaveGitCheckpoint(context.Context, *types.GitPreview, *types.GitPreviewTask, *types.SyncCursor) error
	interfaces.GitPublicationRepository
	CheckGitExecution(context.Context, *types.GitPreview, string) error
	GitTaskPreviewBefore(context.Context, *types.GitPreview, *types.GitPreviewTask) (string, error)
	StartGitTask(context.Context, string, string, int) (*types.GitPreview, *types.GitPreviewTask, error)
	FinishGitTask(context.Context, string, string, string, string, int) error
	LoadGitTask(context.Context, *types.GitPreview) (*types.GitPreviewTask, error)
	GitProgress(context.Context, string, int, int) ([]types.GitPublishResult, error)
	GitResults(context.Context, *types.GitPreviewTask, int, int) ([]types.GitPublishResult, error)
	SetGitResult(context.Context, types.GitPublishResult, string, int) error
}

func (s *DataSourceService) RetryGit(ctx context.Context, id, preview string, ordinal, generation int) (*types.GitPreviewTask, error) {
	store, ok := s.dsRepo.(gitExecutorStore)
	if !ok {
		return nil, errGitBindings
	}
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if ds.ID != id || ds.Type != types.ConnectorTypeGitRepo {
		return nil, datasource.ErrDataSourceNotFound
	}
	scope := &types.GitPreview{ID: preview, UserID: types.CallerFromContext(ctx).UserID, TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: id}
	task, err := store.RetryGitResult(ctx, scope, ordinal, generation)
	if err != nil {
		var conflict *types.GitConflictError
		if gitExecutionRejected(err) || errors.As(err, &conflict) || errors.Is(err, types.ErrGitSourceOccupied) || errors.Is(err, types.ErrGitProcessing) {
			return nil, types.ErrGitPreviewInvalid
		}
		return nil, err
	}
	s.dispatchGit(task, false)
	return task, nil
}

func (s *DataSourceService) GetGitTask(ctx context.Context, id, preview string, page, size int) (*types.GitTaskView, error) {
	store, ok := s.dsRepo.(gitExecutorStore)
	if !ok {
		return nil, errGitBindings
	}
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if ds.Type != types.ConnectorTypeGitRepo || ds.ID != id {
		return nil, datasource.ErrDataSourceNotFound
	}
	user := types.CallerFromContext(ctx).UserID
	scope := &types.GitPreview{ID: preview, UserID: user, TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: id}
	if preview == "" {
		scope.ID, err = store.GitTaskPreviewBefore(ctx, scope, nil)
		if err != nil {
			return nil, err
		}
	}
	t, err := store.LoadGitTask(ctx, scope)
	shared := errors.Is(err, datasource.ErrDataSourceNotFound)
	if shared {
		history, ok := store.(interface {
			GitHistoryTask(context.Context, *types.DataSource, string) (*types.GitPreviewTask, error)
		})
		if !ok {
			return nil, err
		}
		t, err = history.GitHistoryTask(ctx, ds, preview)
	}
	if err != nil {
		return nil, err
	}
	if t.Status == types.GitTaskWaiting {
		t.Status = "queued"
	}
	v := &types.GitTaskView{GitPreviewTask: *t, SHA: t.CommitSHA, Total: t.ChangeCount, Page: page, PageSize: size, Results: []types.GitPublishResult{}}
	if t.Status == "pending" || page < 1 || size < 1 || size > 100 || page-1 > t.ChangeCount/size {
		return v, nil
	}
	start := (page - 1) * size
	if start >= t.ChangeCount {
		return v, nil
	}
	v.Results, err = store.GitResults(ctx, t, start, min(size, t.ChangeCount-start))
	if err != nil {
		return nil, err
	}
	if !shared {
		v.PreviousFailedPreviewID, err = store.GitTaskPreviewBefore(ctx, scope, t)
		if err != nil {
			return nil, err
		}
		if t.PublicationVersion != types.GitDisableTaskVersion {
			store.MarkGitRetries(ctx, ds, t, v.Results)
		}
	}
	for i := range v.Results {
		r := &v.Results[i]
		if shared {
			r.Retryable = false
		}

		if r.Reason == "disable_after_index" && (t.Status == "failed" || t.Status == "partial") {
			r.Reason = "index_unverified"
		}
		r.RetrievalInterrupted = r.Status != "completed" && (r.Reason == "target_missing" || r.Reason == "target_unhealthy" || r.Kind == types.GitConflict && r.RepairTarget() || r.PublishedSHA != "" && (r.IntentID != "" || r.Status == "uncertain"))
	}
	return v, nil
}

type gitJob struct {
	Disable         bool   `json:"disable,omitempty"`
	CheckpointRetry bool   `json:"checkpoint_retry,omitempty"`
	Generation      int    `json:"generation"`
	ID              string `json:"task_id"`
	Check           bool   `json:"check"`
}

func (s *DataSourceService) dispatchGit(t *types.GitPreviewTask, check bool) {
	if t.Status == types.GitTaskWaiting {
		t.Status = "queued"
		return
	}
	_ = s.enqueueGit(gitJob{ID: t.ID, Disable: t.PublicationVersion == types.GitDisableTaskVersion, Check: check, Generation: t.Generation})
}

func (s *DataSourceService) enqueueGit(job gitJob) error {
	data, _ := json.Marshal(job)
	opts := []asynq.Option{asynq.Queue(types.QueueSync), asynq.MaxRetry(0), asynq.Timeout(2 * time.Hour)}
	if job.Check || job.CheckpointRetry {
		opts = append(opts, asynq.ProcessIn(3*time.Second))
	}
	if s.taskEnqueuer == nil {
		return errGitBindings
	}
	_, err := s.taskEnqueuer.Enqueue(asynq.NewTask(types.TypeGitPublication, data, opts...))
	return err
}

func (s *DataSourceService) ProcessGitPublication(ctx context.Context, t *asynq.Task) error {
	var job gitJob
	if json.Unmarshal(t.Payload(), &job) != nil || job.ID == "" {
		return types.ErrGitClaimInvalid
	}
	store, ok := s.dsRepo.(gitExecutorStore)
	if !ok {
		return errGitBindings
	}
	if job.Disable {
		return s.processGitDisable(ctx, job)
	}
	from := "queued"
	if job.Check {
		from = "processing"
	}
	p, task, err := store.StartGitTask(ctx, job.ID, from, job.Generation)
	if err != nil {
		if gitAccessLost(err) {
			return store.FinishGitTask(context.WithoutCancel(ctx), job.ID, from, "failed", repository.GitAuthorizationFailed, job.Generation)
		}
		if !gitExecutionRejected(err) {
			return err
		}
		_ = store.FinishGitTask(context.WithoutCancel(ctx), job.ID, from, "failed", "task_invalid", job.Generation)
		return nil
	}
	ctx, stop := maintainGitLease(ctx, store, task)
	defer stop()
	checkpointFailure := func(cause error) error {
		retryCtx := context.WithoutCancel(ctx)
		if err := store.FinishGitTask(retryCtx, task.ID, "running", from, "", task.Generation); err != nil {
			return errors.Join(cause, err)
		}
		if !job.CheckpointRetry {
			job.Generation = task.Generation
			job.CheckpointRetry = true
			_ = s.enqueueGit(job)
		}
		return cause
	}
	fail := func(reason string) error {
		err := store.FinishGitTask(context.WithoutCancel(ctx), task.ID, "running", "failed", reason, task.Generation)
		if errors.Is(err, repository.ErrGitCheckpoint) {
			return checkpointFailure(err)
		}
		return err
	}
	ctx = types.WithExecutionTenant(ctx, p.TenantID)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: p.TenantID, UserID: p.UserID, Role: types.TenantRoleAdmin})
	ctx = context.WithValue(ctx, types.UserIDContextKey, p.UserID)
	tenant, err := s.tenantRepo.GetTenantByID(ctx, p.TenantID)
	if err != nil && !gitExecutionRejected(err) {
		return err
	}
	if err != nil || tenant == nil || tenant.ID != p.TenantID {
		return fail("tenant_invalid")
	}
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, p.KnowledgeBaseID)
	if err != nil && !gitExecutionRejected(err) {
		return err
	}
	if err != nil || kb == nil || kb.ID != p.KnowledgeBaseID {
		return fail("knowledge_base_invalid")
	}
	granted, err := access.WithKBTaskWrite(ctx, kb, p.TenantID)
	if err != nil {
		return fail("knowledge_base_invalid")
	}
	cp, err := store.LoadGitCheckpoint(granted, p, task)
	if gitAccessLost(err) {
		return fail(repository.GitAuthorizationFailed)
	}
	if err != nil {
		if !errors.Is(err, types.ErrGitClaimInvalid) && !errors.Is(err, types.ErrGitPreviewInvalid) {
			return checkpointFailure(err)
		}
		return fail("task_invalid")
	}
	if !job.Check {
		var batch []types.GitPublishResult
		for start := cp.NextOrdinal; start < task.ChangeCount; start += 100 {
			rows, err := store.GitResults(ctx, task, start, min(100, task.ChangeCount-start))
			if err != nil {
				if !gitExecutionRejected(err) {
					return err
				}
				return fail("results_unavailable")
			}
			for _, row := range rows {
				batch = append(batch, row)
				if row.Status != "queued" {
					continue
				}
				if row.Kind != types.GitAdded && row.Kind != types.GitUpdated && !row.RepairTarget() {
					return fail("task_invalid")
				}
			}
		}
		if err := s.submitGit(granted, store, p, task, cp, batch); err != nil {
			if gitAccessLost(err) {
				return fail(repository.GitAuthorizationFailed)
			}
			if errors.Is(err, repository.ErrGitCheckpoint) {
				return checkpointFailure(err)
			}
			if !errors.Is(err, errGitRead) {
				if !gitExecutionRejected(err) {
					return err
				}
				return fail("submission_failed")
			}
			reason := "submission_failed"
			if errors.Is(err, datasource.ErrGitPreviewRequired) {
				reason = "preview_required"
			}
			if err := store.FailGitQueued(ctx, task, reason); err != nil {
				return checkpointFailure(err)
			}
		}
	}
	next := 0
	waiting, failed, success := false, false, false
	for start := 0; start < task.ChangeCount; start += 100 {
		rows, err := store.GitProgress(ctx, task.ID, start, min(100, task.ChangeCount-start))
		if err != nil {
			if !gitExecutionRejected(err) {
				return err
			}
			return fail("results_unavailable")
		}
		for _, row := range rows {
			if row.Ordinal == next && (row.Status == "completed" || row.Status == "skipped") {
				next++
			}
			switch row.Status {
			case "completed":
				success = true
			case "failed", "uncertain":
				failed = true
			case "skipped":
				continue
			case "submitted", "processing":
				claim := types.GitClaim{Generation: task.Generation, TenantID: p.TenantID, KnowledgeBaseID: p.KnowledgeBaseID, DataSourceID: p.DataSourceID, IntentID: row.IntentID, KnowledgeID: row.PreviousID, ExternalID: row.ExternalID}
				var err error
				if row.Status == "submitted" && row.Attempt == 0 {
					claim.TaskID = task.ID
					native, ok := s.knowledgeService.(interface {
						resumeGitFile(context.Context, *types.KnowledgeBase, string) error
					})
					if !ok {
						return fail("submission_failed")
					}
					err = native.resumeGitFile(repository.WithGitResume(granted, claim, row.Ordinal), kb, row.KnowledgeID)
					if err == nil {
						row.Status, row.Attempt, row.Reason = "processing", 1, ""
						if err := store.SetGitResult(ctx, row, "submitted", task.Generation); err != nil {
							return checkpointFailure(err)
						}
						waiting = true
						continue
					}
				} else {
					err = store.CompleteGitPath(ctx, claim, row.KnowledgeID)
				}
				if errors.Is(err, repository.ErrGitHistoryPaused) {
					failed = true
					continue
				}
				if gitAccessLost(err) {
					return fail(repository.GitAuthorizationFailed)
				}
				if errors.Is(err, repository.ErrGitCheckpoint) {
					return checkpointFailure(err)
				}
				if err == nil {
					if row.Ordinal == next {
						next++
					}
					success = true
					continue
				}
				if errors.Is(err, types.ErrGitProcessing) {
					waiting = true
					continue
				}
				if errors.Is(err, types.ErrGitNativeFailed) {
					failed = true
					continue
				}
				prior := row.Status
				var conflict *types.GitConflictError
				if !gitExecutionRejected(err) && !errors.As(err, &conflict) {
					return err
				}
				row.Status, row.Reason = "uncertain", "completion_unverified"
				if errors.As(err, &conflict) {
					row.Reason = conflict.Reason
				}
				if err := store.SetGitResult(ctx, row, prior, task.Generation); err != nil {
					if errors.Is(err, repository.ErrGitCheckpoint) {
						return checkpointFailure(err)
					}
					return fail("result_not_saved")
				}
				failed = true
			default:
				return fail("submission_unverified")
			}
		}
	}
	status := "completed"
	if failed {
		status = "failed"
		if success {
			status = "partial"
		}
	}
	if waiting {
		status = "processing"
	}
	if next > cp.NextOrdinal {
		cp.NextOrdinal = next
		if err := store.SaveGitCheckpoint(granted, p, task, cp.Cursor()); err != nil {
			if gitAccessLost(err) {
				return fail(repository.GitAuthorizationFailed)
			}
			return checkpointFailure(err)
		}
	}
	if err := store.FinishGitTask(ctx, task.ID, "running", status, "", task.Generation); err != nil {
		return err
	}
	if waiting {
		task.Status = status
		s.dispatchGit(task, true)
	}
	return nil
}

func (s *DataSourceService) submitGit(ctx context.Context, store gitExecutorStore, p *types.GitPreview, task *types.GitPreviewTask, cp types.GitCheckpoint, batch []types.GitPublishResult) error {
	pending := make(map[string]types.GitPublishResult)
	for _, row := range batch {
		if row.Status == "queued" {
			pending[row.Path] = row
		}
	}
	if len(pending) == 0 {
		return nil
	}
	source, err := s.gitSource(ctx, p.DataSourceID)
	if err != nil {
		return err
	}
	limit := utils.GetMaxFileSize()
	load := func(ctx context.Context) (*types.DataSourceConfig, error) {
		if err := store.CheckGitExecution(ctx, p, task.ID); err != nil {
			return nil, err
		}
		fresh, err := source.load(ctx)
		if err != nil {
			return nil, err
		}
		if source.current.KnowledgeBaseID != p.KnowledgeBaseID || gitrepo.ConfigVersion(source.current, limit) != p.ConfigVersion {
			return nil, types.ErrGitPreviewInvalid
		}
		return fresh, nil
	}
	cfg, err := load(ctx)
	if err != nil {
		return err
	}
	read := func(ctx context.Context, selected map[string]string) (map[string][]byte, error) {
		var reloadErr error
		reload := func(ctx context.Context) (*types.DataSourceConfig, error) {
			fresh, err := load(ctx)
			reloadErr = err
			return fresh, err
		}
		files, err := s.gitCache.ReadConfirmed(ctx, p.TenantID, p.DataSourceID, reload, p.SHA, selected, limit)
		if reloadErr != nil {
			return nil, reloadErr
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, errors.Join(errGitRead, err)
		}
		return files, nil
	}
	stream := gitrepo.NewConfirmedConnector(cfg, cp, batch, read)
	h := &gitPublicationStream{svc: s, store: store, preview: p, task: task, pending: pending, limit: limit, checkpoint: cp}
	_, err = stream.FetchStream(ctx, cfg, cp.Cursor(), h)
	return err
}

var errGitRead = errors.New("git snapshot read failed")

type gitPublicationStream struct {
	svc        *DataSourceService
	store      gitExecutorStore
	preview    *types.GitPreview
	task       *types.GitPreviewTask
	pending    map[string]types.GitPublishResult
	limit      int64
	checkpoint types.GitCheckpoint
}

func (h *gitPublicationStream) Checkpoint(ctx context.Context, cursor *types.SyncCursor) error {
	cp, err := types.ParseGitCheckpoint(cursor)
	if err != nil {
		return err
	}
	if cp == h.checkpoint {
		return nil
	}
	if err := h.store.SaveGitCheckpoint(ctx, h.preview, h.task, cursor); err != nil {
		return errors.Join(repository.ErrGitCheckpoint, err)
	}
	h.checkpoint = cp
	return nil
}

func (h *gitPublicationStream) Emit(ctx context.Context, item types.FetchedItem) error {
	row, ok := h.pending[item.Metadata["path"]]
	if !ok || row.BlobID != item.Metadata["blob_id"] || h.preview.SHA != item.Metadata["published_sha"] {
		return types.ErrGitPreviewInvalid
	}
	delete(h.pending, row.Path)
	store, p, task := h.store, h.preview, h.task.ID
	i, c := row.Ordinal, row.GitChange
	result := types.GitPublishResult{TaskID: task, Ordinal: i, Status: "failed", Reason: "invalid_content", Attempt: row.Attempt}
	if len(item.Content) == 0 || int64(len(item.Content)) > h.limit {
		return store.SetGitResult(ctx, result, "queued", h.task.Generation)
	}
	if row.Reason == "native_failed" || (row.Reason == "target_unhealthy" || row.RecoveryTaskID != "") && row.Attempt > 0 {
		return h.reparse(ctx, row, item)
	}
	claim, err := store.ClaimGitPath(ctx, p, task, c.Path)
	if gitAccessLost(err) {
		return err
	}
	if err != nil {
		if errors.Is(err, types.ErrGitProcessing) && row.RepairTarget() {
			result.Reason = row.GitChange.Reason
			return store.SetGitResult(ctx, result, "queued", h.task.Generation)
		}
		result.Reason = "claim_failed"
		var conflict *types.GitConflictError
		if errors.As(err, &conflict) {
			result.Status, result.Reason = "skipped", conflict.Reason
		} else if !gitExecutionRejected(err) && !errors.Is(err, types.ErrGitSourceOccupied) {
			return err
		}
		return store.SetGitResult(ctx, result, "queued", h.task.Generation)
	}
	k, err := h.svc.writeGitDocument(repository.WithGitWrite(ctx, *claim, i), *claim, &item)
	if gitAccessLost(err) {
		return err
	}
	if err != nil || k == nil {
		result.Status, result.Reason = "uncertain", "write_unverified"
		var conflict *types.GitConflictError
		if errors.As(err, &conflict) || errors.Is(err, types.ErrGitClaimInvalid) || errors.Is(err, errGitFileRejected) || errors.Is(err, types.ErrGitProcessing) && row.RepairTarget() {
			if store.AbortGitPath(ctx, *claim) == nil {
				result.Status, result.Reason = "failed", "write_rejected"
				if errors.Is(err, types.ErrGitProcessing) {
					result.Reason = row.GitChange.Reason
				}
				if conflict != nil {
					result.Status, result.Reason = "skipped", conflict.Reason
				}
			}
		}
		return store.SetGitResult(ctx, result, "queued", h.task.Generation)
	}
	result.Status, result.Reason, result.Attempt = "processing", "", k.CreationAttempt
	if k.CreationAttempt <= 0 {
		result.Status, result.Reason = "uncertain", "attempt_missing"
	}
	return store.SetGitResult(ctx, result, "submitted", h.task.Generation)
}

func (s *DataSourceService) writeGitDocument(ctx context.Context, claim types.GitClaim, item *types.FetchedItem) (*types.Knowledge, error) {
	if item.ExternalID != claim.ExternalID || len(item.Content) == 0 {
		return nil, types.ErrGitClaimInvalid
	}
	metadata := item.Metadata
	metadata["datasource_id"] = claim.DataSourceID
	name := item.FileName
	if claim.ReplacementID != "" {
		return s.knowledgeService.ReplaceKnowledgeFromDataSource(ctx, claim.ReplacementID, item, metadata, nil, types.ConnectorTypeGitRepo)
	}
	if claim.KnowledgeID != "" && !claim.Missing {
		return s.knowledgeService.ReplaceKnowledgeFromDataSource(ctx, claim.KnowledgeID, item, metadata, nil, types.ConnectorTypeGitRepo)
	}
	fh, err := bytesToFileHeader(item.Content, item.FileName)
	if err != nil {
		return nil, fileCreationRejection(types.ConnectorTypeGitRepo, err)
	}
	return s.knowledgeService.CreateKnowledgeFromFile(ctx, claim.KnowledgeBaseID, fh, metadata, nil, name, nil, types.ConnectorTypeGitRepo, nil)
}

func (h *gitPublicationStream) reparse(ctx context.Context, row types.GitPublishResult, item types.FetchedItem) error {
	_, err := h.svc.knowledgeService.ReparseKnowledge(repository.WithGitReparse(ctx, h.preview, row, item.Metadata["source_url"]), row.KnowledgeID, nil)
	if gitAccessLost(err) {
		return err
	}
	rows, readErr := h.store.GitResults(ctx, h.task, row.Ordinal, 1)
	if readErr != nil {
		return readErr
	}
	if rows[0].Status == "processing" {
		return nil
	}
	if errors.Is(err, repository.ErrGitCheckpoint) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	row.Status = "failed"
	if row.RecoveryTaskID != "" && row.IntentID == "" && rows[0].Status == "queued" && err != nil {
		row.Reason = "submission_failed"
	}
	var conflict *types.GitConflictError
	if errors.As(err, &conflict) {
		row.Status, row.Reason = "uncertain", conflict.Reason
	} else if gitExecutionRejected(err) && !errors.Is(err, repository.ErrGitAuthorization) || err == nil {
		row.Status, row.Reason = "uncertain", "completion_unverified"
	}
	return h.store.SetGitResult(ctx, row, "queued", h.task.Generation)
}

func (s *DataSourceService) GitHistory(ctx context.Context, id string, page, size int) (*types.GitHistory, error) {
	if page < 1 || size < 1 || size > 100 || page > 1_000_000 {
		return nil, datasource.ErrInvalidConfig
	}
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if ds.ID != id || ds.Type != types.ConnectorTypeGitRepo {
		return nil, datasource.ErrDataSourceNotFound
	}
	store, ok := s.dsRepo.(interface {
		GitHistory(context.Context, *types.DataSource, int, int) (*types.GitHistory, error)
	})
	if !ok {
		return nil, errGitBindings
	}
	return store.GitHistory(ctx, ds, page, size)
}

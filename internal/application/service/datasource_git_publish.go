package service

import (
	"context"
	"encoding/json"
	"errors"
	"path"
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
	interfaces.GitPublicationRepository
	CheckGitExecution(context.Context, *types.GitPreview, string) error
	LatestGitTaskPreview(context.Context, uint64, string, string, string) (string, error)
	StartGitTask(context.Context, string, string, int) (*types.GitPreview, *types.GitPreviewTask, error)
	FinishGitTask(context.Context, string, string, string, string, int) error
	LoadGitTask(context.Context, *types.GitPreview) (*types.GitPreviewTask, error)
	GitProgress(context.Context, string, int, int) ([]types.GitPublishResult, error)
	GitResults(context.Context, *types.GitPreviewTask, int, int) ([]types.GitPublishResult, error)
	SetGitResult(context.Context, types.GitPublishResult, string) error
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
	if preview == "" {
		preview, err = store.LatestGitTaskPreview(ctx, ds.TenantID, ds.KnowledgeBaseID, id, user)
		if err != nil {
			return nil, err
		}
	}
	t, err := store.LoadGitTask(ctx, &types.GitPreview{ID: preview, UserID: user, TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: id})
	if err != nil {
		return nil, err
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
	return v, nil
}

type gitJob struct {
	Generation int    `json:"generation"`
	ID         string `json:"task_id"`
	Check      bool   `json:"check"`
}

func (s *DataSourceService) dispatchGit(ctx context.Context, t *types.GitPreviewTask, check bool) {
	data, _ := json.Marshal(gitJob{ID: t.ID, Check: check, Generation: t.Generation})
	opts := []asynq.Option{asynq.Queue(types.QueueSync), asynq.MaxRetry(0), asynq.Timeout(2 * time.Hour)}
	if check {
		opts = append(opts, asynq.ProcessIn(3*time.Second))
	}
	if s.taskEnqueuer != nil {
		if _, err := s.taskEnqueuer.Enqueue(asynq.NewTask(types.TypeGitPublication, data, opts...)); err == nil {
			return
		}
	}
	store, ok := s.dsRepo.(gitExecutorStore)
	if ok && store.FinishGitTask(context.WithoutCancel(ctx), t.ID, t.Status, "failed", "enqueue_failed", t.Generation) == nil {
		t.Status = "failed"
	}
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
	from := "queued"
	if job.Check {
		from = "processing"
	}
	p, task, err := store.StartGitTask(ctx, job.ID, from, job.Generation)
	if err != nil {
		_ = store.FinishGitTask(context.WithoutCancel(ctx), job.ID, from, "failed", "task_invalid", job.Generation)
		return nil
	}
	fail := func(reason string) error {
		return store.FinishGitTask(context.WithoutCancel(ctx), task.ID, "running", "failed", reason, task.Generation)
	}
	ctx = types.WithExecutionTenant(ctx, p.TenantID)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: p.TenantID, UserID: p.UserID, Role: types.TenantRoleAdmin})
	ctx = context.WithValue(ctx, types.UserIDContextKey, p.UserID)
	tenant, err := s.tenantRepo.GetTenantByID(ctx, p.TenantID)
	if err != nil || tenant == nil || tenant.ID != p.TenantID {
		return fail("tenant_invalid")
	}
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, p.KnowledgeBaseID)
	if err != nil || kb == nil || kb.ID != p.KnowledgeBaseID {
		return fail("knowledge_base_invalid")
	}
	granted, err := access.WithKBTaskWrite(ctx, kb, p.TenantID)
	if err != nil {
		return fail("knowledge_base_invalid")
	}
	if !job.Check {
		// 仅初次提交在锁外构造一次完整文件选择，后续检查只读进度。
		for start := 0; start < task.ChangeCount; start += 100 {
			rows, err := store.GitResults(ctx, task, start, min(100, task.ChangeCount-start))
			if err != nil {
				return fail("results_unavailable")
			}
			for _, row := range rows {
				p.Changes = append(p.Changes, row.GitChange)
			}
		}
		if err := s.submitGit(granted, store, p, task.ID); err != nil {
			return fail("submission_failed")
		}
	}
	waiting, failed, success := false, false, false
	for start := 0; start < task.ChangeCount; start += 100 {
		rows, err := store.GitProgress(ctx, task.ID, start, min(100, task.ChangeCount-start))
		if err != nil {
			return fail("results_unavailable")
		}
		for _, row := range rows {
			switch row.Status {
			case "completed":
				success = true
			case "failed", "uncertain":
				failed = true
			case "skipped":
				continue
			case "processing":
				claim := types.GitClaim{TenantID: p.TenantID, KnowledgeBaseID: p.KnowledgeBaseID, DataSourceID: p.DataSourceID, IntentID: row.IntentID, KnowledgeID: row.PreviousID, ExternalID: row.ExternalID}
				err := store.CompleteGitPath(ctx, claim, row.KnowledgeID)
				if err == nil {
					success = true
					continue
				}
				if errors.Is(err, types.ErrGitProcessing) && time.Since(task.CreatedAt) < 2*time.Hour {
					waiting = true
					continue
				}
				row.Status, row.Reason = "uncertain", "completion_unverified"
				var conflict *types.GitConflictError
				if errors.As(err, &conflict) {
					row.Reason = conflict.Reason
				}
				if errors.Is(err, types.ErrGitNativeFailed) {
					row.Status, row.Reason = "failed", "native_failed"
					if store.AbortGitPath(ctx, claim) != nil {
						row.Status = "uncertain"
					}
				}
				if err := store.SetGitResult(ctx, row, "processing"); err != nil {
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
	if err := store.FinishGitTask(ctx, task.ID, "running", status, "", task.Generation); err != nil {
		return err
	}
	if waiting {
		task.Status = status
		s.dispatchGit(ctx, task, true)
	}
	return nil
}

func (s *DataSourceService) submitGit(ctx context.Context, store gitExecutorStore, p *types.GitPreview, task string) error {
	selected := map[string]string{}
	for _, c := range p.Changes {
		if c.Kind == types.GitAdded || c.Kind == types.GitUpdated {
			selected[c.Path] = c.BlobID
		}
	}
	if len(selected) == 0 {
		return nil
	}
	source, err := s.gitSource(ctx, p.DataSourceID)
	if err != nil {
		return err
	}
	limit := utils.GetMaxFileSize()
	var cfg *types.DataSourceConfig
	load := func(ctx context.Context) (*types.DataSourceConfig, error) {
		if err := store.CheckGitExecution(ctx, p, task); err != nil {
			return nil, err
		}
		fresh, err := source.load(ctx)
		if err != nil {
			return nil, err
		}
		if source.current.KnowledgeBaseID != p.KnowledgeBaseID || gitrepo.ConfigVersion(source.current, limit) != p.ConfigVersion {
			return nil, types.ErrGitPreviewInvalid
		}
		cfg = fresh
		return fresh, nil
	}
	files, err := s.gitCache.ReadConfirmed(ctx, p.TenantID, p.DataSourceID, load, p.SHA, selected, limit)
	if err != nil || cfg == nil || len(files) != len(selected) {
		return types.ErrGitPreviewInvalid
	}
	for i, c := range p.Changes {
		if c.Kind != types.GitAdded && c.Kind != types.GitUpdated {
			continue
		}
		result := types.GitPublishResult{TaskID: task, Ordinal: i, Status: "failed", Reason: "invalid_content"}
		content := files[c.Path]
		if len(content) == 0 || int64(len(content)) > limit {
			if err := store.SetGitResult(ctx, result, "queued"); err != nil {
				return err
			}
			continue
		}
		claim, err := store.ClaimGitPath(ctx, p, task, c.Path)
		if err != nil {
			result.Reason = "claim_failed"
			var conflict *types.GitConflictError
			if errors.As(err, &conflict) {
				result.Status, result.Reason = "skipped", conflict.Reason
			}
			if err := store.SetGitResult(ctx, result, "queued"); err != nil {
				return err
			}
			continue
		}
		k, err := s.writeGitDocument(repository.WithGitWrite(ctx, *claim, i), cfg, *claim, p.SHA, c, content)
		if err != nil || k == nil {
			result.Status, result.Reason = "uncertain", "write_unverified"
			var conflict *types.GitConflictError
			if errors.As(err, &conflict) || errors.Is(err, types.ErrGitClaimInvalid) || errors.Is(err, errGitFileRejected) {
				if store.AbortGitPath(ctx, *claim) == nil {
					result.Status, result.Reason = "failed", "write_rejected"
					if conflict != nil {
						result.Status, result.Reason = "skipped", conflict.Reason
					}
				}
			}
			if err := store.SetGitResult(ctx, result, "queued"); err != nil {
				return err
			}
			continue
		}
		result.Status, result.Reason, result.Attempt = "processing", "", k.CreationAttempt
		if k.CreationAttempt <= 0 {
			result.Status, result.Reason = "uncertain", "attempt_missing"
		}
		if err := store.SetGitResult(ctx, result, "submitted"); err != nil {
			return err
		}
	}
	return nil
}

func (s *DataSourceService) writeGitDocument(ctx context.Context, cfg *types.DataSourceConfig, claim types.GitClaim, sha string, c types.GitChange, content []byte) (*types.Knowledge, error) {
	provider, _ := cfg.Settings["provider"].(string)
	repo, _ := cfg.Settings["repo_url"].(string)
	branch, _ := cfg.Settings["branch"].(string)
	id, err := gitrepo.DocumentIdentity(provider, repo, branch, c.Path, sha)
	if err != nil || id.ExternalID != claim.ExternalID || len(content) == 0 {
		return nil, types.ErrGitClaimInvalid
	}
	name := path.Base(c.Path)
	metadata := map[string]string{"datasource_id": claim.DataSourceID, "external_id": id.ExternalID, "repo_url": id.RepoURL, "branch": branch, "path": c.Path, "published_sha": sha, "blob_id": c.BlobID, "source_url": id.SourceURL}
	item := &types.FetchedItem{FileName: name, Title: name, Content: content, ExternalID: id.ExternalID, Metadata: metadata}
	if claim.KnowledgeID != "" {
		return s.knowledgeService.ReplaceKnowledgeFromDataSource(ctx, claim.KnowledgeID, item, metadata, nil, types.ConnectorTypeGitRepo)
	}
	fh, err := bytesToFileHeader(item.Content, item.FileName)
	if err != nil {
		return nil, fileCreationRejection(types.ConnectorTypeGitRepo, err)
	}
	return s.knowledgeService.CreateKnowledgeFromFile(ctx, claim.KnowledgeBaseID, fh, metadata, nil, name, nil, types.ConnectorTypeGitRepo, nil)
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

type gitScheduleStore interface {
	ReserveGitChecks(context.Context, time.Time, string, bool) ([]types.GitCheck, error)
	FinishGitCheck(context.Context, types.GitCheck, string) error
	CheckGitActor(context.Context, *types.DataSource, string, uint64) error
	GitScheduleCaller(context.Context, *types.DataSource, string) (types.Caller, error)
}

func (s *DataSourceService) CheckGitSchedules(ctx context.Context, now time.Time) error {
	store, ok := s.dsRepo.(gitScheduleStore)
	if !ok {
		return errGitBindings
	}
	checks, err := store.ReserveGitChecks(ctx, now, "", false)
	if err != nil {
		return err
	}
	done := make(chan error, len(checks))
	for _, check := range checks {
		go func() { _, err := s.runGitCheck(ctx, store, check); done <- err }()
	}
	for range checks {
		err = errors.Join(err, <-done)
	}
	return err
}

func (s *DataSourceService) SyncGitNow(ctx context.Context, id string) (*types.GitPreviewTask, error) {
	return s.requestGitCheck(ctx, id, false)
}

func (s *DataSourceService) requestGitCheck(ctx context.Context, id string, force bool) (*types.GitPreviewTask, error) {
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	cfg, err := ds.ParseConfig()
	if err != nil || ds.Type != types.ConnectorTypeGitRepo || cfg == nil {
		return nil, datasource.ErrInvalidConfig
	}
	if s.gitCache == nil {
		return nil, datasource.ErrInvalidConfig
	}
	store, ok := s.dsRepo.(gitScheduleStore)
	if !ok {
		return nil, errGitBindings
	}
	key, scoped := types.TenantAPIKeyScopeFromContext(ctx)
	if scoped && key.KeyID == 0 {
		return nil, datasource.ErrDataSourceNotFound
	}
	if err := store.CheckGitActor(ctx, ds, types.CallerFromContext(ctx).UserID, key.KeyID); err != nil {
		return nil, err
	}
	if cfg.GitSync == nil {
		p, err := s.PreviewGit(ctx, id, []string{"**"}, nil)
		if err != nil {
			return nil, err
		}
		return &types.GitPreviewTask{PreviewID: p.ID, Status: "preview"}, nil
	}
	checks, err := store.ReserveGitChecks(ctx, time.Now(), id, force)
	if err != nil {
		return nil, err
	}
	if len(checks) == 0 {
		return &types.GitPreviewTask{Status: "queued"}, nil
	}
	return s.runGitCheck(ctx, store, checks[0])
}

func (s *DataSourceService) runGitCheck(ctx context.Context, store gitScheduleStore, check types.GitCheck) (*types.GitPreviewTask, error) {
	ctx, cancel := context.WithTimeout(ctx, repository.GitCheckTimeout)
	defer cancel()
	task, err := s.checkGitHead(ctx, store, &check)
	reason := ""
	if err != nil {
		reason = "git_check_failed"
	}
	if errors.Is(err, repository.ErrGitAuthorization) || errors.Is(err, transport.ErrAuthenticationRequired) || errors.Is(err, transport.ErrAuthorizationFailed) {
		reason = "git_authorization_failed"
	}
	finishErr := store.FinishGitCheck(context.WithoutCancel(ctx), check, reason)
	return task, errors.Join(err, finishErr)
}

func (s *DataSourceService) checkGitHead(ctx context.Context, store gitScheduleStore, check *types.GitCheck) (*types.GitPreviewTask, error) {
	ds := &check.Source
	st := &check.State
	cfg, err := ds.ParseConfig()
	if err != nil || validateGitConfig(ds.Name, cfg) != nil || st.AuthorizedBy == "" || s.gitCache == nil {
		return nil, datasource.ErrInvalidConfig
	}
	if err := store.CheckGitActor(ctx, ds, st.AuthorizedBy, 0); err != nil {
		return nil, err
	}
	actor := st.AuthorizedBy
	if st.Trigger == "manual" {
		actor = check.User
		if err := store.CheckGitActor(ctx, ds, actor, check.Key); err != nil {
			return nil, err
		}
	}
	if types.CallerFromContext(ctx).UserID == "" || st.Trigger == "system" {
		ctx = types.WithExecutionTenant(ctx, ds.TenantID)
		tenant, err := s.tenantRepo.GetTenantByID(ctx, ds.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil || tenant.ID != ds.TenantID {
			return nil, datasource.ErrDataSourceNotFound
		}
		ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
		caller, err := store.GitScheduleCaller(ctx, ds, actor)
		if err != nil {
			return nil, err
		}
		ctx = types.WithCaller(ctx, caller)
		ctx = context.WithValue(ctx, types.UserIDContextKey, actor)
		if check.Key != 0 {
			ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: check.Key, KnowledgeBaseIDs: types.StringArray{ds.KnowledgeBaseID}, Capabilities: types.StringArray{string(types.APIKeyCapabilityManageDataSources)}})
		}
	}
	if err := s.authorizeGitSource(ctx, ds); err != nil {
		return nil, err
	}
	sha, err := s.gitCache.ResolveHead(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if !validGitHash(sha) {
		return nil, types.ErrGitPreviewInvalid
	}
	version := gitrepo.ConfigVersion(ds, utils.GetMaxFileSize())
	current, err := s.readGitSource(ctx, ds.ID)
	if err != nil {
		return nil, err
	}
	if gitrepo.ConfigVersion(current, utils.GetMaxFileSize()) != version || st.Trigger == "system" && current.Status != types.DataSourceStatusActive {
		return nil, types.ErrGitPreviewInvalid
	}
	if err := store.CheckGitActor(ctx, current, st.AuthorizedBy, 0); err != nil {
		return nil, err
	}
	if sha == st.SHA && version == st.Version && version != "" {
		st.Status = "completed"
		return &types.GitPreviewTask{Status: "unchanged"}, nil
	}
	ctx = context.WithValue(ctx, gitCheckKey{}, *st)
	task, err := s.publishGitSnapshot(gitrepo.WithTargetCommit(ctx, sha), current, version, sha)
	if err != nil {
		return nil, err
	}
	st.TaskID, st.SHA, st.Version, st.Status = task.ID, sha, version, "publishing"
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceSyncStarted, "data_source", ds.ID, types.AuditOutcomeAccepted, map[string]any{"trigger": st.Trigger, "authorized_by": st.AuthorizedBy, "task_id": task.ID, "commit_sha": sha, "type": ds.Type})
	return task, nil
}

func (s *DataSourceService) StartGitSchedules(ctx context.Context) error {
	if s.scheduler == nil || s.gitCache == nil {
		return nil
	}
	return s.scheduler.StartGitSchedules(ctx, s.CheckGitSchedules)
}

type gitCheckKey struct{}

func validateGitCheck(ctx context.Context, ds *types.DataSource) error {
	check, ok := ctx.Value(gitCheckKey{}).(types.GitCheckState)
	if !ok {
		return nil
	}
	var current types.GitCheckState
	if json.Unmarshal(ds.LastSyncResult, &current) != nil || current.Lease != check.Lease || check.Trigger == "system" && ds.Status != types.DataSourceStatusActive {
		return types.ErrGitPreviewInvalid
	}
	return nil
}

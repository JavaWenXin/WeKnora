package service

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

func (s *DataSourceService) DisableGit(ctx context.Context, id, preview string, paths []string) (*types.GitPreviewTask, error) {
	if len(paths) == 0 || len(paths) > types.GitPreviewEntryLimit {
		return nil, datasource.ErrInvalidConfig
	}
	seen := make(map[string]bool, len(paths))
	for _, name := range paths {
		if !gitrepo.ValidPreviewPath(name) || seen[name] {
			return nil, datasource.ErrInvalidConfig
		}
		seen[name] = true
	}
	p, existing, err := s.loadPreview(ctx, id, preview)
	if err != nil {
		return nil, err
	}
	if _, err := p.DisableSelection(paths); err != nil {
		return nil, err
	}
	store, ok := s.dsRepo.(interfaces.GitDisableRepository)
	if !ok {
		return nil, errGitBindings
	}
	if existing != nil {
		return store.ConsumeGitDisable(ctx, p, paths, nil)
	}
	if !time.Now().Before(p.ExpiresAt) {
		return nil, types.ErrGitPreviewInvalid
	}
	task, created, err := s.withGitConfirmation(ctx, id, p, func(validate gitPreviewValidator) (*types.GitPreviewTask, error) {
		return store.ConsumeGitDisable(ctx, p, paths, validate)
	})
	if err != nil {
		return nil, err
	}
	if !created {
		return store.ConsumeGitDisable(ctx, p, paths, nil)
	}
	s.dispatchGit(task, false)
	return task, nil
}

type gitDisableStore interface {
	PendingGitDisables(context.Context) ([]types.GitPreviewTask, error)
	GitDisableSnapshot(context.Context, string, int) (*types.GitPreview, *types.GitPreviewTask, error)
	ApplyGitDisable(context.Context, *types.GitPreview, *types.GitPreviewTask, gitPreviewValidator) error
	FailGitDisable(context.Context, string, int, string) error
}

func (s *DataSourceService) processGitDisable(ctx context.Context, job gitJob) error {
	store, ok := s.dsRepo.(gitDisableStore)
	if !ok {
		return errGitBindings
	}
	p, t, err := store.GitDisableSnapshot(ctx, job.ID, job.Generation)
	if err == nil {
		ctx = types.WithExecutionTenant(ctx, p.TenantID)
		ctx = types.WithCaller(ctx, types.Caller{TenantID: p.TenantID, UserID: p.UserID, Role: types.TenantRoleAdmin})
		ctx = context.WithValue(ctx, types.UserIDContextKey, p.UserID)
		tenant, e := s.tenantRepo.GetTenantByID(ctx, p.TenantID)
		if e != nil {
			return e
		}
		if tenant == nil || tenant.ID != p.TenantID {
			return store.FailGitDisable(ctx, job.ID, job.Generation, "tenant_invalid")
		}
		ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
		_, _, err = s.verifyGitSnapshot(ctx, p.DataSourceID, p, t, func(validate gitPreviewValidator) (*types.GitPreviewTask, error) {
			return t, store.ApplyGitDisable(ctx, p, t, validate)
		})
	}
	if err == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	reason := "verification_failed"
	if gitExecutionRejected(err) {
		reason = "preview_required"
	}
	return store.FailGitDisable(ctx, job.ID, job.Generation, reason)
}

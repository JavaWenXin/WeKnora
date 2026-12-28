package service

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func (s *DataSourceService) RecoverGitPublications(ctx context.Context) error {
	store, ok := s.dsRepo.(gitExecutorStore)
	if !ok || s.taskEnqueuer == nil {
		return errGitBindings
	}
	tasks, err := store.ReserveGitRecoveries(ctx)
	if d, ok := s.dsRepo.(gitDisableStore); ok {
		pending, e := d.PendingGitDisables(ctx)
		err = errors.Join(err, e)
		tasks = append(tasks, pending...)
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if dispatchErr := s.enqueueGit(gitJob{ID: task.ID, Disable: task.PublicationVersion == types.GitDisableTaskVersion, Generation: task.Generation}); dispatchErr != nil {
			err = errors.Join(err, dispatchErr)
		}
	}
	return err
}

func maintainGitLease(parent context.Context, store gitExecutorStore, task *types.GitPreviewTask) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func(id string, generation int) {
		defer close(done)
		ticker := time.NewTicker(repository.GitLeaseDuration / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if store.RenewGitLease(ctx, id, generation) != nil {
					cancel()
					return
				}
			}
		}
	}(task.ID, task.Generation)
	return ctx, func() { cancel(); <-done }
}

func gitExecutionRejected(err error) bool {
	return errors.Is(err, types.ErrGitClaimInvalid) || errors.Is(err, types.ErrGitPreviewInvalid) || errors.Is(err, datasource.ErrDataSourceNotFound) || errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, datasource.ErrInvalidConfig)
}

package router

import (
	"context"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type gitPublicationRecoverer interface {
	RecoverGitPublications(context.Context) error
}

func startGitRecovery(ds interfaces.DataSourceService, wg *sync.WaitGroup) context.CancelFunc {
	recoverer, ok := ds.(gitPublicationRecoverer)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	wg.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		scheduler, _ := ds.(interface{ StartGitSchedules(context.Context) error })
		for ctx.Err() == nil {
			if err := recoverer.RecoverGitPublications(ctx); err != nil && ctx.Err() == nil {
				logger.Warnf(ctx, "Git publication recovery failed: %v", err)
			} else if scheduler != nil && ctx.Err() == nil {
				if err := scheduler.StartGitSchedules(ctx); err != nil {
					logger.Warnf(ctx, "Git scheduler startup failed: %v", err)
				} else {
					scheduler = nil
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return cancel
}

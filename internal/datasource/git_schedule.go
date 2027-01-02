package datasource

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/robfig/cron/v3"
)

func GitScheduleDue(spec string, since, now time.Time) bool {
	schedule, err := syncScheduleParser.Parse(spec)
	if err != nil {
		return false
	}
	next := schedule.Next(since.In(now.Location()))
	return !next.IsZero() && !next.After(now)
}

// One cron entry also drains queued checks when publication or recovery releases a slot.
func (s *Scheduler) StartGitSchedules(ctx context.Context, check func(context.Context, time.Time) error) error {
	run := func() {
		if ctx.Err() != nil {
			return
		}
		if err := check(ctx, time.Now()); err != nil && ctx.Err() == nil {
			logger.Warnf(ctx, "Git schedule check failed: %v", err)
		}
	}
	job := cron.SkipIfStillRunning(cron.DefaultLogger)(cron.FuncJob(run))
	id, err := s.cron.AddJob("0 * * * * *", job)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { s.cron.Remove(id) })
	job.Run()
	return nil
}

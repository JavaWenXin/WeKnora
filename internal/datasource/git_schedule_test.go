package datasource

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGitScheduleDue(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*3600)
	start := time.Date(2027, 1, 2, 0, 0, 1, 0, zone)
	for spec, minutes := range map[string]int{"0 */5 * * * *": 5, "0 */15 * * * *": 15, "0 */30 * * * *": 30, "0 0 * * * *": 60, "0 0 */6 * * *": 360, "0 0 */12 * * *": 720, "0 0 2 * * *": 120} {
		at := start.Add(time.Duration(minutes)*time.Minute - time.Second)
		require.False(t, GitScheduleDue(spec, start.UTC(), at.Add(-time.Nanosecond)), spec)
		require.True(t, GitScheduleDue(spec, start.UTC(), at), spec)
		require.False(t, GitScheduleDue(spec, at, at), spec)
	}
	require.False(t, GitScheduleDue("", start, start.Add(time.Hour)))
}

func TestGitNativeScheduleLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scheduler := NewScheduler(newFakeDataSourceRepo(), newFakeSyncLogRepo(), &fakeTaskEnqueuer{})
		require.NoError(t, scheduler.Start(ctx))
		defer scheduler.Stop()
		var checks atomic.Int32
		require.NoError(t, scheduler.StartGitSchedules(ctx, func(context.Context, time.Time) error { checks.Add(1); return nil }))
		synctest.Wait()
		require.EqualValues(t, 1, checks.Load())
		time.Sleep(time.Minute)
		synctest.Wait()
		require.EqualValues(t, 2, checks.Load())
		cancel()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		require.EqualValues(t, 2, checks.Load())
	})
}

func TestGitSlowCheckDoesNotBlockDueRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scheduler := NewScheduler(newFakeDataSourceRepo(), newFakeSyncLogRepo(), &fakeTaskEnqueuer{})
		require.NoError(t, scheduler.Start(ctx))
		defer scheduler.Stop()
		start := time.Now()
		due := start.Add(5 * time.Minute)
		runs := make(chan time.Duration, 8)
		require.NoError(t, scheduler.StartGitSchedules(ctx, func(ctx context.Context, now time.Time) error {
			if now.Equal(start.Add(4 * time.Minute)) {
				time.Sleep(4 * time.Minute)
			}
			if !now.Before(due) {
				runs <- time.Since(due)
			}
			return nil
		}))
		synctest.Wait()
		time.Sleep(8 * time.Minute)
		synctest.Wait()
		require.NotEmpty(t, runs)
		require.Zero(t, <-runs)
	})
}

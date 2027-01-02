package service

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type scheduleCache struct {
	*previewCache
	heads   atomic.Int32
	resolve func() (string, error)
}

func (c *scheduleCache) ReadManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64) (gitrepo.ManifestResult, error) {
	cache := *c.previewCache
	return cache.ReadManifest(ctx, tenant, source, load, rules, limit)
}

func (c *scheduleCache) WithManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64, use func(context.Context, gitrepo.ManifestResult) error) error {
	cache := *c.previewCache
	return cache.WithManifest(ctx, tenant, source, load, rules, limit, use)
}

func (c *scheduleCache) ResolveHead(context.Context, *types.DataSourceConfig) (string, error) {
	c.heads.Add(1)
	if c.resolve != nil {
		return c.resolve()
	}
	return previewBlob, nil
}

func scheduleFixture(t *testing.T) (*DataSourceService, *sqliteDataSourceDeleteFixture, context.Context, *scheduleCache, chan *asynq.Task) {
	t.Helper()
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	c := &scheduleCache{previewCache: &previewCache{entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}}
	s.gitCache = c
	s.tenantRepo = &processSyncTenantRepo{tenant: &types.Tenant{ID: 1}}
	q := make(chan *asynq.Task, 8)
	s.taskEnqueuer = syncScheduleRecorder{q}
	_, err := s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
	require.NoError(t, err)
	return s, f, ctx, c, q
}

func TestGitScheduledCheck(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	now := time.Now().Add(3 * time.Hour).Truncate(time.Hour)
	require.NoError(t, s.CheckGitSchedules(t.Context(), now))
	require.Len(t, q, 1)
	var job gitJob
	require.NoError(t, json.Unmarshal((<-q).Payload(), &job))
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, job.ID, "queued", "completed", "", job.Generation))
	require.NoError(t, s.CheckGitSchedules(t.Context(), now.Add(time.Minute)))
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.NotNil(t, ds.LastSyncAt)
	c.wait = func() { t.Error("unchanged check fetched a manifest") }
	require.NoError(t, s.CheckGitSchedules(t.Context(), now.Add(30*time.Minute)))
	require.Empty(t, q)
	require.EqualValues(t, 2, c.heads.Load())
	latest, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Equal(t, ds.LastSyncAt, latest.LastSyncAt)
	var state types.GitCheckState
	require.NoError(t, json.Unmarshal(latest.LastSyncResult, &state))
	require.True(t, state.CheckedAt.Equal(now.Add(30*time.Minute)))
	require.Equal(t, "system", state.Trigger)
	require.Equal(t, "u", state.AuthorizedBy)
	history, err := s.GitHistory(ctx, f.ds.ID, 1, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, history.Total)
	require.Len(t, history.Tasks, 1)
	row := history.Tasks[0]
	require.Equal(t, job.ID, row.ID)
	require.Equal(t, "system", row.Trigger)
	require.Equal(t, "u", row.AuthorizedBy)
	require.Equal(t, previewBlob, row.SHA)
	require.NotNil(t, row.FinishedAt)
	require.Equal(t, 1, row.Counts[types.GitAdded])
	require.Empty(t, history.Alerts)
	_, err = s.GitHistory(types.WithCaller(ctx, types.Caller{TenantID: 2, UserID: "u", Role: types.TenantRoleAdmin}), f.ds.ID, 1, 10)
	require.Error(t, err)
}

func TestGitMissedPeriodsCoalesceAfterRestart(t *testing.T) {
	s, f, ctx, cache, queue := scheduleFixture(t)
	first := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	require.NoError(t, s.CheckGitSchedules(t.Context(), first))
	require.Len(t, queue, 1)
	var job gitJob
	require.NoError(t, json.Unmarshal((<-queue).Payload(), &job))
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, job.ID, "queued", "completed", "", job.Generation))

	restarted := *s
	resumed := first.Add(105 * time.Minute)
	for _, tick := range []time.Time{resumed, resumed.Add(time.Minute), resumed.Add(14 * time.Minute)} {
		require.NoError(t, restarted.CheckGitSchedules(t.Context(), tick))
	}
	require.EqualValues(t, 2, cache.heads.Load())
	require.Empty(t, queue)
	history, err := restarted.GitHistory(ctx, f.ds.ID, 1, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, history.Total)

	require.NoError(t, restarted.CheckGitSchedules(t.Context(), first.Add(2*time.Hour)))
	require.EqualValues(t, 3, cache.heads.Load())
	require.Empty(t, queue)
}

func TestGitSchedulePauseResume(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	require.NoError(t, s.PauseDataSource(ctx, f.ds.ID))
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Hour)))
	require.Zero(t, c.heads.Load())
	task, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Len(t, q, 1)
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Equal(t, "paused", ds.Status)
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
	require.NoError(t, s.ResumeDataSource(ctx, f.ds.ID))
	require.EqualValues(t, 2, c.heads.Load())
	require.Len(t, q, 1)
}

func TestGitScheduleAuthorization(t *testing.T) {
	for _, sql := range []string{"UPDATE users SET is_active=false", "UPDATE tenant_members SET role='viewer'", "UPDATE tenant_members SET status='suspended'"} {
		t.Run(sql, func(t *testing.T) {
			s, f, ctx, c, q := scheduleFixture(t)
			require.NoError(t, f.db.Exec(sql).Error)
			require.Error(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Hour)))
			ds, err := s.GetDataSource(ctx, f.ds.ID)
			require.NoError(t, err)
			require.Equal(t, "paused", ds.Status)
			require.Equal(t, "git_authorization_failed", ds.ErrorMessage)
			_, err = s.SyncGitNow(ctx, f.ds.ID)
			require.Error(t, err)
			require.Error(t, s.ResumeDataSource(ctx, f.ds.ID))
			require.Zero(t, c.heads.Load())
			require.Empty(t, q)
		})
	}
}

func TestGitChecksQueueAcrossSchedulers(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	for _, id := range []string{"second", "third"} {
		copy := *ds
		copy.ID = id
		require.NoError(t, s.dsRepo.Create(ctx, &copy))
	}
	now := time.Now().Add(2 * time.Hour).Truncate(time.Hour)
	entered := make(chan bool, 3)
	release := make(chan bool)
	c.resolve = func() (string, error) { entered <- true; <-release; return previewBlob, nil }
	done := make(chan error, 1)
	go func() { done <- s.CheckGitSchedules(t.Context(), now) }()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("two checks expected")
		}
	}
	for range 3 {
		task, err := s.SyncGitNow(ctx, f.ds.ID)
		require.NoError(t, err)
		require.Equal(t, "queued", task.Status)
	}
	require.Empty(t, entered)
	close(release)
	require.NoError(t, <-done)
	require.Len(t, q, 2)
	for range 2 {
		var job gitJob
		require.NoError(t, json.Unmarshal((<-q).Payload(), &job))
		require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, job.ID, "queued", "completed", "", job.Generation))
	}
	require.NoError(t, s.CheckGitSchedules(t.Context(), now.Add(time.Minute)))
	require.EqualValues(t, 4, c.heads.Load())
	require.Len(t, q, 1)
	require.NoError(t, s.CheckGitSchedules(t.Context(), now.Add(2*time.Minute)))
	require.EqualValues(t, 4, c.heads.Load())
}

func TestGitSchedulePublicationCompletionAndRetry(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	task, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, task.ID, "queued", "failed", "submission_failed", task.Generation))
	task, err = s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Len(t, q, 2)
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.NotNil(t, ds.LastSyncAt)
	_, err = s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"a.md"}}})
	require.NoError(t, err)
	require.Len(t, q, 3)
	taskView, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
	require.NoError(t, err)
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, taskView.ID, "queued", "completed", "", taskView.Generation))
	c.entries = []gitrepo.Entry{}
	_, empty, err := s.ReconcileGit(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Equal(t, "unchanged", empty.Status)
	require.Len(t, q, 3)
}

func TestGitScheduleRestartWaitsForOriginalPublication(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	original, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Len(t, q, 1)
	<-q
	require.NoError(t, f.db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
	restarted := *s
	require.NoError(t, restarted.RecoverGitPublications(t.Context()))
	require.Len(t, q, 1)
	var recovery gitJob
	require.NoError(t, json.Unmarshal((<-q).Payload(), &recovery))
	require.Equal(t, original.ID, recovery.ID)
	now := time.Now().Add(24 * time.Hour)
	require.NoError(t, restarted.CheckGitSchedules(t.Context(), now))
	require.EqualValues(t, 1, c.heads.Load())
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, recovery.ID, "queued", "completed", "", recovery.Generation))
	require.NoError(t, restarted.CheckGitSchedules(t.Context(), now))
	require.NoError(t, restarted.CheckGitSchedules(t.Context(), now))
	require.EqualValues(t, 2, c.heads.Load())
	require.Empty(t, q)
}

func TestGitScheduledCheckRejectsStaleAuthorization(t *testing.T) {
	s, f, _, c, q := scheduleFixture(t)
	c.resolve = func() (string, error) { return previewBlob, f.db.Exec("UPDATE users SET is_active=false").Error }
	require.Error(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Hour)))
	require.Empty(t, q)
}

func TestGitSchedulePauseBeforePublication(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	c.after = func() { require.NoError(t, s.PauseDataSource(ctx, f.ds.ID)) }
	require.Error(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Hour)))
	require.Empty(t, q)
}

func TestGitQueuedReconciliationSurvivesOrdinaryTriggers(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	task, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	_, queued, err := s.ReconcileGit(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Empty(t, queued.ID)
	require.Equal(t, "queued", queued.Status)
	_, err = s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Len(t, q, 1)
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
	require.Len(t, q, 2)
	require.EqualValues(t, 2, c.heads.Load())
}

func TestGitTransientCheckBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f, ctx, c, q := scheduleFixture(t)
		db, err := f.db.DB()
		require.NoError(t, err)
		defer db.Close()
		c.resolve = func() (string, error) { time.Sleep(90 * time.Second); return "", gitrepo.ErrTransport }
		time.Sleep(time.Hour)
		started := time.Now()
		require.ErrorIs(t, s.CheckGitSchedules(t.Context(), started), gitrepo.ErrTransport)
		for i, delay := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute} {
			ds, err := s.GetDataSource(ctx, f.ds.ID)
			require.NoError(t, err)
			var state types.GitCheckState
			require.NoError(t, json.Unmarshal(ds.LastSyncResult, &state))
			require.NotNil(t, state.Retry)
			history, err := s.GitHistory(ctx, f.ds.ID, 1, 10)
			require.NoError(t, err)
			require.Empty(t, history.Tasks)
			require.Empty(t, history.Alerts)
			require.Equal(t, started.UTC(), state.CheckedAt)
			require.Equal(t, time.Now().UTC().Add(delay), state.Retry.At)
			time.Sleep(delay - time.Nanosecond)
			require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
			require.EqualValues(t, i+1, c.heads.Load())
			time.Sleep(time.Nanosecond)
			started = time.Now()
			restarted := *s
			require.ErrorIs(t, restarted.CheckGitSchedules(t.Context(), started), gitrepo.ErrTransport)
		}
		time.Sleep(time.Minute)
		require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
		require.EqualValues(t, 4, c.heads.Load())
		ds, err := s.GetDataSource(ctx, f.ds.ID)
		require.NoError(t, err)
		require.Equal(t, "git_retry_exhausted", ds.ErrorMessage)
		history, err := s.GitHistory(ctx, f.ds.ID, 1, 10)
		require.NoError(t, err)
		require.Equal(t, []string{"git_retry_exhausted"}, history.Alerts)
		c.resolve = nil
		_, err = s.SyncGitNow(ctx, f.ds.ID)
		require.NoError(t, err)
		require.Len(t, q, 1)
	})
}

func TestGitReauthorization(t *testing.T) {
	for _, stage := range []string{"check", "worker", "read"} {
		t.Run(stage, func(t *testing.T) {
			s, f, ctx, c, q := scheduleFixture(t)
			require.NoError(t, f.db.Exec("INSERT INTO users VALUES('next',true,NULL)").Error)
			require.NoError(t, repository.NewTenantMemberRepository(f.db).Create(ctx, &types.TenantMember{TenantID: 1, UserID: "next", Role: types.TenantRoleAdmin}))
			next := types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "next", Role: types.TenantRoleAdmin})
			next = context.WithValue(next, types.UserIDContextKey, "next")
			if stage == "check" {
				c.resolve = func() (string, error) { return "", transport.ErrAuthenticationRequired }
				require.Error(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Hour)))
			} else {
				_, err := s.SyncGitNow(next, f.ds.ID)
				require.NoError(t, err)
				if stage == "worker" {
					require.NoError(t, f.db.Exec("UPDATE users SET is_active=false WHERE id='u'").Error)
				} else {
					s.gitCache = &recoveryCache{previewCache: c.previewCache, readErr: transport.ErrAuthorizationFailed}
				}
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
			}
			ds, err := s.GetDataSource(next, f.ds.ID)
			require.NoError(t, err)
			require.Equal(t, "git_authorization_failed", ds.ErrorMessage)
			require.Equal(t, "paused", ds.Status)
			c.resolve = nil
			s.gitCache = c
			_, err = s.SyncGitNow(next, f.ds.ID)
			require.Error(t, err)
			require.Error(t, s.ResumeDataSource(next, f.ds.ID))
			require.Empty(t, q)
			policy, err := s.ConfigureGitSync(next, f.ds.ID, types.GitSyncSettings{SnapshotAuthorized: true, Branch: "main", Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
			require.NoError(t, err)
			require.Equal(t, "next", policy.AuthorizedBy)
			ds, err = s.GetDataSource(next, f.ds.ID)
			require.NoError(t, err)
			require.Empty(t, ds.ErrorMessage)
			require.Equal(t, "active", ds.Status)
			require.Len(t, q, 1)
		})
	}
}

func TestGitManualCheckRetryOnlyPreviews(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	_, err := s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "manual"}})
	require.NoError(t, err)
	c.resolve = func() (string, error) { return "", gitrepo.ErrTransport }
	_, err = s.SyncGitNow(ctx, f.ds.ID)
	require.ErrorIs(t, err, gitrepo.ErrTransport)
	c.resolve = nil
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Minute)))
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	var state types.GitCheckState
	require.NoError(t, json.Unmarshal(ds.LastSyncResult, &state))
	require.Equal(t, "preview", state.Status)
	p, err := s.GetGitPreview(ctx, ds.ID, state.PreviewID)
	require.NoError(t, err)
	require.Equal(t, previewBlob, p.SHA)
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now().Add(24*time.Hour)))
	require.Empty(t, q)
	require.EqualValues(t, 2, c.heads.Load())
}

func TestGitPreviewCredentialFailurePausesSource(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	c.err = transport.ErrAuthenticationRequired
	_, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.Error(t, err)
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Equal(t, "git_authorization_failed", ds.ErrorMessage)
	c.err = nil
	_, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.Error(t, err)
	require.Empty(t, q)
}

func TestGitPinnedCheckRetry(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	c.err = gitrepo.ErrTransport
	_, err := s.SyncGitNow(ctx, f.ds.ID)
	require.ErrorIs(t, err, gitrepo.ErrTransport)
	c.err = nil
	c.resolve = func() (string, error) { t.Fatal("retry resolved a different head"); return "", nil }
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Minute)))
	require.Len(t, q, 1)
	task, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
	require.NoError(t, err)
	require.Equal(t, previewBlob, task.SHA)
}

func TestGitHistoryRetention(t *testing.T) {
	s, f, ctx, _, _ := scheduleFixture(t)
	first, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, first.ID, "queued", "failed", "task_invalid", first.Generation))
	_, second, err := s.ReconcileGit(ctx, f.ds.ID)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second).Add(24 * time.Hour)
	cutoff := now.AddDate(0, 0, -90)
	require.NoError(t, f.db.Exec("UPDATE git_preview_tasks SET created_at=?", cutoff.Add(-time.Hour)).Error)
	require.NoError(t, f.db.Exec("UPDATE git_preview_tasks SET finished_at=? WHERE id=?", cutoff, first.ID).Error)
	store := s.dsRepo.(*repository.DataSourceRepository)
	require.NoError(t, store.CleanupGitHistory(ctx, now))
	_, err = s.GetGitTask(ctx, f.ds.ID, first.PreviewID, 1, 10)
	require.NoError(t, err)
	require.NoError(t, store.CleanupGitHistory(ctx, now.Add(time.Second)))
	_, err = s.GetGitTask(ctx, f.ds.ID, first.PreviewID, 1, 10)
	require.Error(t, err)
	history, err := s.GitHistory(ctx, f.ds.ID, 1, 10)
	require.NoError(t, err)
	require.Len(t, history.Tasks, 1)
	require.Equal(t, second.ID, history.Tasks[0].ID)
	require.Equal(t, "queued", history.Tasks[0].Status)
	require.Equal(t, previewBlob, history.Tasks[0].FromSHA)
}

func TestGitEmptyAutomaticCheck(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	c.entries = []gitrepo.Entry{}
	task, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Equal(t, "unchanged", task.Status)
	c.wait = func() { t.Error("repeated snapshot") }
	_, err = s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Empty(t, q)
	history, err := s.GitHistory(ctx, f.ds.ID, 1, 10)
	require.NoError(t, err)
	require.Zero(t, history.Total)
}

func TestGitCrashAfterResolvingManualHead(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	_, err := s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "manual"}})
	require.NoError(t, err)
	c.wait = func() { panic("interrupted") }
	require.Panics(t, func() { _, _ = s.SyncGitNow(ctx, f.ds.ID) })
	c.wait = nil
	c.resolve = func() (string, error) { return "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", nil }
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now().Add(repository.GitCheckTimeout)))
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	var state types.GitCheckState
	require.NoError(t, json.Unmarshal(ds.LastSyncResult, &state))
	require.Equal(t, "preview", state.Status)
	p, err := s.GetGitPreview(ctx, ds.ID, state.PreviewID)
	require.NoError(t, err)
	require.Equal(t, previewBlob, p.SHA)
	require.EqualValues(t, 1, c.heads.Load())
	require.Empty(t, q)
}

func TestGitManualPublicationAndRetryWaitForCapacity(t *testing.T) {
	s, f, ctx, _, q := scheduleFixture(t)
	ds, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	for _, id := range []string{"other1", "other2"} {
		copy := *ds
		copy.ID = id
		require.NoError(t, s.dsRepo.Create(ctx, &copy))
	}
	store := s.dsRepo.(gitExecutorStore)
	publish := func(id string) *types.GitPreviewTask {
		t.Helper()
		p, err := s.PreviewGit(ctx, id, []string{"a.md"}, nil)
		require.NoError(t, err)
		task, err := s.PublishGit(ctx, id, p.ID, false)
		require.NoError(t, err)
		require.Equal(t, "queued", task.Status)
		return task
	}
	first := publish("other1")
	second := publish("other2")
	queued := publish(ds.ID)
	require.Len(t, q, 2)
	<-q
	<-q
	release := func(task *types.GitPreviewTask) {
		require.NoError(t, store.FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
		require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
	}
	next := func(id string) {
		t.Helper()
		require.Len(t, q, 1)
		var job gitJob
		require.NoError(t, json.Unmarshal((<-q).Payload(), &job))
		require.Equal(t, id, job.ID)
	}
	release(first)
	next(queued.ID)
	_, started, err := store.StartGitTask(ctx, queued.ID, "queued", queued.Generation)
	require.NoError(t, err)
	require.NoError(t, store.FinishGitTask(ctx, queued.ID, "running", "failed", "submission_failed", started.Generation))
	first = publish("other1")
	next(first.ID)
	retry, err := s.RetryGit(ctx, ds.ID, queued.PreviewID, 0, started.Generation)
	require.NoError(t, err)
	require.Equal(t, queued.ID, retry.ID)
	require.Empty(t, q)
	same := publish(ds.ID)
	require.Empty(t, q)
	release(second)
	next(retry.ID)
	release(first)
	require.Empty(t, q)
	release(retry)
	next(same.ID)
}

func TestGitCrashRecoveryPrecedesNewManualTrigger(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)

	now := time.Now().Add(-2 * time.Hour)
	store := s.dsRepo.(*repository.DataSourceRepository)
	checks, err := store.ReserveGitChecks(ctx, now, f.ds.ID, true)
	require.NoError(t, err)
	require.Len(t, checks, 1)
	checks[0].Target = previewBlob
	require.NoError(t, store.PinGitTarget(ctx, &checks[0]))

	queued, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Empty(t, queued.ID)
	require.Empty(t, q)
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
	require.Len(t, q, 1)
	require.Zero(t, c.heads.Load())
	task, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
	require.NoError(t, err)
	require.Equal(t, previewBlob, task.SHA)
	require.NoError(t, store.FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
	require.EqualValues(t, 1, c.heads.Load())
}

func TestGitPinnedRecoveryBeforePublication(t *testing.T) {
	for _, scenario := range []string{"waiting", "expired", "full", "backoff"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx, c, q := scheduleFixture(t)
			store := s.dsRepo.(*repository.DataSourceRepository)
			ds, err := s.GetDataSource(ctx, f.ds.ID)
			require.NoError(t, err)

			start := time.Now()
			if scenario == "expired" || scenario == "backoff" {
				start = start.Add(-repository.GitCheckTimeout - time.Second)
			}
			due := start.Add(repository.GitCheckTimeout + time.Second)
			checks, err := store.ReserveGitChecks(ctx, start, ds.ID, true)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			checks[0].Target = previewBlob
			require.NoError(t, store.PinGitTarget(ctx, &checks[0]))

			const newer = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			c.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
				return gitrepo.ManifestResult{SHA: newer, Entries: []gitrepo.Entry{{Path: "a.md", BlobID: newer, FileHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}}
			}
			publish := func(id string) *types.GitPreviewTask {
				t.Helper()
				p, err := s.PreviewGit(ctx, id, []string{"a.md"}, nil)
				require.NoError(t, err)
				require.True(t, p.Confirmable)
				require.True(t, p.ExpiresAt.After(due))
				require.Equal(t, newer, p.SHA)
				task, err := s.PublishGit(ctx, id, p.ID, false)
				require.NoError(t, err)
				require.Equal(t, types.GitTaskQueued, task.Status)
				require.NotEmpty(t, task.ID)
				return task
			}
			reserve := func() []types.GitCheck {
				t.Helper()
				batch, err := store.ReserveGitChecks(t.Context(), due, "", false)
				require.NoError(t, err)
				return batch
			}
			finish := func(task *types.GitPreviewTask) {
				t.Helper()
				require.NoError(t, store.FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
			}

			var b *types.GitPreviewTask
			if scenario == "full" {
				for _, id := range []string{"other1", "other2"} {
					other := *f.ds
					other.ID = id
					require.NoError(t, store.Create(ctx, &other))
				}
				first, second := publish("other1"), publish("other2")
				b = publish(ds.ID)
				require.Len(t, q, 1)
				<-q
				batch := reserve()
				require.Len(t, batch, 1)
				require.NotNil(t, batch[0].Publication)
				require.Equal(t, second.ID, batch[0].Publication.ID)
				require.Empty(t, reserve())
				finish(first)
			} else {
				b = publish(ds.ID)
			}
			require.Empty(t, q)
			batch := reserve()
			require.Len(t, batch, 1)
			require.Equal(t, previewBlob, batch[0].Target)
			require.Equal(t, ds.ID, batch[0].Source.ID)

			if scenario == "backoff" {
				require.NoError(t, store.FinishGitCheck(ctx, batch[0], types.GitRetryPending))
				require.Empty(t, reserve())
				due = due.Add(2 * time.Minute)
				batch = reserve()
				require.Len(t, batch, 1)
				require.Equal(t, previewBlob, batch[0].Target)
			}

			c.scan = nil
			a, err := s.runGitCheck(t.Context(), store, batch[0])
			require.NoError(t, err)
			require.Equal(t, previewBlob, a.CommitSHA)
			require.Len(t, q, 1)
			require.Empty(t, reserve())

			finish(a)
			batch = reserve()
			require.Len(t, batch, 1)
			require.NotNil(t, batch[0].Publication)
			require.Equal(t, b.ID, batch[0].Publication.ID)
			require.Equal(t, newer, batch[0].Publication.CommitSHA)
			finish(b)
			require.Empty(t, reserve())
			require.Zero(t, c.heads.Load())
		})
	}
}

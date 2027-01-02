package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type recoveryCache struct {
	*previewCache
	readErr error
	commits []string
	reads   []map[string]string
}

func (c *recoveryCache) ReadConfirmed(ctx context.Context, tenant uint64, id string, load func(context.Context) (*types.DataSourceConfig, error), sha string, selected map[string]string, limit int64) (map[string][]byte, error) {
	c.commits = append(c.commits, sha)
	c.reads = append(c.reads, selected)
	if _, err := load(ctx); err != nil {
		return nil, err
	}
	files := make(map[string][]byte)
	for name := range selected {
		files[name] = nil
	}
	return files, c.readErr
}

func TestGitRecoverySelection(t *testing.T) {
	for _, scenario := range []string{"completed", "mixed", "corrupt", "invalid_kind", "read_timeout", "lost_sha", "pages", "save_error", "progress_error"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx := memberPreviewFixture(t)
			installGitPreviewTables(t, f)
			cache := &recoveryCache{previewCache: &previewCache{}}
			for i := range 101 {
				cache.entries = append(cache.entries, gitrepo.Entry{Path: fmt.Sprintf("%03d.md", i), BlobID: previewBlob, FileHash: strings.Repeat("a", 32)})
			}
			if scenario == "invalid_kind" {
				cache.entries[100].Reason = "binary"
			}
			s.gitCache = cache
			q := make(chan *asynq.Task, 1)
			s.taskEnqueuer = syncScheduleRecorder{q}
			s.tenantRepo = &processSyncTenantRepo{tenant: &types.Tenant{ID: 1}}
			p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
			require.NoError(t, err)
			task, err := s.PublishGit(ctx, f.ds.ID, p.ID, false)
			require.NoError(t, err)
			switch scenario {
			case "read_timeout":
				cache.readErr = context.DeadlineExceeded
				require.NoError(t, s.ProcessGitPublication(ctx, <-q))
				view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 1)
				require.NoError(t, err)
				require.Equal(t, "submission_failed", view.Results[0].Reason)
				ds, err := s.GetDataSource(ctx, f.ds.ID)
				require.NoError(t, err)
				require.Equal(t, "git_retry_pending", ds.ErrorMessage)
				return
			case "lost_sha":
				cache.readErr = datasource.ErrGitPreviewRequired
			case "save_error", "progress_error":
				require.NoError(t, f.db.Exec(`CREATE TRIGGER reject_save BEFORE UPDATE OF progressed_at,cursor_json ON git_recovery BEGIN SELECT RAISE(ABORT,'checkpoint rejected'); END`).Error)
				if scenario == "progress_error" {
					break
				}
				fallthrough
			case "completed":
				require.NoError(t, f.db.Exec(`UPDATE git_publish_results SET status='completed' WHERE task_id=?`, task.ID).Error)
			case "mixed":
				require.NoError(t, f.db.Exec(`UPDATE git_publish_results SET status=CASE ordinal WHEN 1 THEN 'failed' WHEN 2 THEN 'uncertain' WHEN 3 THEN 'skipped' ELSE 'completed' END WHERE task_id=? AND ordinal<100`, task.ID).Error)
			case "invalid_kind":
				require.NoError(t, f.db.Exec(`UPDATE git_publish_results SET status='queued' WHERE task_id=? AND ordinal=100 AND status='skipped'`, task.ID).Error)
			case "corrupt":
				require.NoError(t, f.db.Exec(`UPDATE git_publish_results SET change_data='{}' WHERE task_id=? AND ordinal=100`, task.ID).Error)
			}
			if scenario == "save_error" || scenario == "progress_error" {
				require.Error(t, s.ProcessGitPublication(t.Context(), <-q))
				require.NoError(t, f.db.Exec("DROP TRIGGER reject_save").Error)
				require.Len(t, q, 1)
				if scenario == "progress_error" {
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 1)
					require.NoError(t, err)
					require.Equal(t, "invalid_content", view.Results[0].Reason)
					require.Equal(t, "failed", view.Status)
					return
				}
				scenario = "completed"
			}
			require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
			if scenario == "pages" {
				scans := 0
				require.NoError(t, f.db.Callback().Row().After("gorm:row").Register("test:document_scans", func(tx *gorm.DB) {
					if strings.Contains(tx.Statement.SQL.String(), "AS edited_chunks") {
						scans++
					}
				}))
				view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 10)
				require.NoError(t, err)
				require.Len(t, view.Results, 10)
				for _, row := range view.Results {
					require.True(t, row.Retryable)
				}
				require.Equal(t, 1, scans)
				require.Len(t, cache.reads, 2)
				require.Len(t, cache.reads[0], 100)
				require.Len(t, cache.reads[1], 1)
				return
			}
			if scenario == "lost_sha" {
				view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 1)
				require.NoError(t, err)
				require.Equal(t, "preview_required", view.Results[0].Reason)
				return
			}
			if scenario == "corrupt" || scenario == "invalid_kind" {
				require.Empty(t, cache.reads)
				view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 1)
				require.NoError(t, err)
				require.Equal(t, "failed", view.Status)
				require.Len(t, view.Results, 1)
				want := map[string]string{"corrupt": "results_unavailable", "invalid_kind": "task_invalid"}
				require.Equal(t, want[scenario], view.Results[0].Reason)
				return
			}
			view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 2, 100)
			require.NoError(t, err)
			var checkpoint struct{ CursorJSON string }
			require.NoError(t, f.db.Table("git_recovery").Where("task_id=?", task.ID).Take(&checkpoint).Error)
			var saved types.SyncCursor
			require.NoError(t, json.Unmarshal([]byte(checkpoint.CursorJSON), &saved))
			require.Equal(t, task.ID, saved.ConnectorCursor["task_id"])
			require.Equal(t, p.SHA, saved.ConnectorCursor["sha"])
			require.Equal(t, p.RulesDigest, saved.ConnectorCursor["rules_digest"])
			require.Equal(t, p.BindingVersion, saved.ConnectorCursor["binding_version"])
			require.Equal(t, map[string]float64{"completed": 101, "mixed": 1}[scenario], saved.ConnectorCursor["next_ordinal"])
			if scenario == "completed" {
				require.Empty(t, cache.reads)
				require.Equal(t, "completed", view.Status)
				return
			}
			require.Equal(t, []map[string]string{{"100.md": previewBlob}}, cache.reads)
			require.Equal(t, "partial", view.Status)
			require.Len(t, view.Results, 1)
			require.Equal(t, "invalid_content", view.Results[0].Reason)
			if scenario == "mixed" {
				_, err = s.RetryGit(ctx, f.ds.ID, p.ID, 0, view.Generation)
				require.Error(t, err)
				_, err = s.RetryGit(ctx, f.ds.ID, p.ID, 2, view.Generation)
				require.Error(t, err)
				cache.readErr = datasource.ErrGitPreviewRequired
				_, err = s.RetryGit(ctx, f.ds.ID, p.ID, 100, view.Generation)
				require.NoError(t, err)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				require.Equal(t, []map[string]string{{"100.md": previewBlob}, {"100.md": previewBlob}}, cache.reads)
				view, err = s.GetGitTask(ctx, f.ds.ID, p.ID, 2, 100)
				require.NoError(t, err)
				require.Equal(t, "preview_required", view.Results[0].Reason)
				require.False(t, view.Results[0].Retryable)
				var done int64
				require.NoError(t, f.db.Table("git_publish_results").Where("status='completed'").Count(&done).Error)
				require.EqualValues(t, 97, done)
			}
		})
	}
}

func TestGitCheckpointInitialization(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	s.gitCache = &previewCache{entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: strings.Repeat("a", 32)}}}
	q := make(chan *asynq.Task, 2)
	s.taskEnqueuer = syncScheduleRecorder{q}
	preview := func() *types.GitPreview {
		t.Helper()
		p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
		require.NoError(t, err)
		return p
	}
	count := func(table string, want int64) {
		t.Helper()
		var n int64
		require.NoError(t, f.db.Table(table).Count(&n).Error)
		require.Equal(t, want, n, table)
	}
	p := preview()
	count("git_recovery", 0)
	require.NoError(t, f.db.Exec(`CREATE TRIGGER reject_init BEFORE INSERT ON git_recovery BEGIN SELECT RAISE(ABORT,'checkpoint rejected'); END`).Error)
	_, err := s.PublishGit(ctx, f.ds.ID, p.ID, false)
	require.Error(t, err)
	require.Empty(t, q)
	for _, table := range []string{"git_preview_tasks", "git_publish_results", "git_recovery"} {
		count(table, 0)
	}
	require.NoError(t, f.db.Exec(`DROP TRIGGER reject_init`).Error)
	_, err = s.PublishGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	count("git_recovery", 1)
	pending, err := s.ConfirmGit(ctx, f.ds.ID, preview().ID, false)
	require.NoError(t, err)
	require.Equal(t, "pending", pending.Status)
	count("git_recovery", 1)
	require.Len(t, q, 1)
}

type leaseRecorder struct {
	gitExecutorStore
	calls atomic.Int32
}

func (r *leaseRecorder) RenewGitLease(_ context.Context, id string, generation int) error {
	if id != "t" || generation != 3 {
		return types.ErrGitClaimInvalid
	}
	if r.calls.Add(1) == 2 {
		return types.ErrGitClaimInvalid
	}
	return nil
}
func TestGitLeaseHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &leaseRecorder{}
		ctx, stop := maintainGitLease(t.Context(), r, &types.GitPreviewTask{ID: "t", Generation: 3})
		defer stop()
		synctest.Wait()
		time.Sleep(repository.GitLeaseDuration / 3)
		synctest.Wait()
		require.Equal(t, int32(1), r.calls.Load())
		require.NoError(t, ctx.Err())
		time.Sleep(repository.GitLeaseDuration / 3)
		synctest.Wait()
		require.Equal(t, int32(2), r.calls.Load())
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	})
}

func TestGitPartialTransportRetry(t *testing.T) {
	s, f, ctx, c, q := scheduleFixture(t)
	c.entries = append(c.entries, gitrepo.Entry{Path: "b.md", BlobID: previewBlob, FileHash: strings.Repeat("b", 32)}, gitrepo.Entry{Path: "c.md", BlobID: previewBlob, FileHash: strings.Repeat("c", 32)})
	task, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec("UPDATE git_publish_results SET status='completed' WHERE ordinal=0").Error)
	cache := &recoveryCache{previewCache: c.previewCache, readErr: gitrepo.ErrTransport}
	s.gitCache = cache
	for i := 0; i <= 3; i++ {
		require.Len(t, q, 1)
		job := <-q
		require.NoError(t, s.ProcessGitPublication(t.Context(), job))
		view, err := s.GetGitTask(ctx, f.ds.ID, task.PreviewID, 1, 10)
		require.NoError(t, err)
		require.Equal(t, "partial", view.Status)
		require.Equal(t, "completed", view.Results[0].Status)
		require.Equal(t, previewBlob, cache.commits[i])
		require.Equal(t, map[string]string{"b.md": previewBlob, "c.md": previewBlob}, cache.reads[i])
		ds, err := s.GetDataSource(ctx, f.ds.ID)
		require.NoError(t, err)
		if i == 3 {
			require.Equal(t, "git_retry_exhausted", ds.ErrorMessage)
			require.True(t, view.Results[1].Retryable)
			break
		}
		var state types.GitCheckState
		require.NoError(t, json.Unmarshal(ds.LastSyncResult, &state))
		require.NotNil(t, state.Retry)
		due := state.Retry.At
		require.WithinDuration(t, time.Now().Add([]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}[i]), due, 5*time.Second)
		restarted := *s
		require.NoError(t, restarted.CheckGitSchedules(t.Context(), due.Add(-time.Second)))
		require.Empty(t, q)
		require.NoError(t, restarted.CheckGitSchedules(t.Context(), due))
		require.NoError(t, restarted.CheckGitSchedules(t.Context(), due))
		require.Len(t, q, 1)
		require.NoError(t, s.ProcessGitPublication(t.Context(), job))
	}
}

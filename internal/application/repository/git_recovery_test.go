package repository

import (
	"os"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGitCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 1)
			task, err := a.LoadGitTask(ctx, p)
			require.NoError(t, err)
			initial, err := b.LoadGitCheckpoint(ctx, p, task)
			require.NoError(t, err)
			require.Equal(t, id, initial.TaskID)
			require.Zero(t, initial.NextOrdinal)
			wrong := *p
			wrong.DataSourceID = "other"
			_, err = a.LoadGitCheckpoint(ctx, &wrong, task)
			require.Error(t, err)
			stale := *task
			stale.Generation++
			require.Error(t, a.SaveGitCheckpoint(ctx, p, &stale, initial.Cursor()))
			for _, key := range []string{"task_id", "sha", "rules_digest", "binding_version", "next_ordinal"} {
				cursor := initial.Cursor()
				cursor.ConnectorCursor[key] = "other"
				require.Error(t, a.SaveGitCheckpoint(ctx, p, task, cursor), key)
			}
			next := initial
			next.NextOrdinal = 1
			for _, state := range []string{"queued", "processing", "submitted", "uncertain", "failed"} {
				require.NoError(t, a.db.Exec("UPDATE git_publish_results SET status=? WHERE task_id=?", state, id).Error)
				require.ErrorIs(t, b.SaveGitCheckpoint(ctx, p, task, next.Cursor()), types.ErrGitClaimInvalid, state)
			}
			migration := map[string]string{"sqlite": "sqlite/000064", "postgres": "versioned/000150"}[backend]
			for _, direction := range []string{"down", "up"} {
				sql, err := os.ReadFile("../../../migrations/" + migration + "_git_recovery." + direction + ".sql")
				require.NoError(t, err)
				require.NoError(t, a.db.Exec(string(sql)).Error)
			}
			require.NoError(t, a.db.Exec("UPDATE git_preview_tasks SET created_at='2000-01-01 00:00:00' WHERE id=?", id).Error)
			reserved, err := b.ReserveGitRecoveries(ctx)
			require.NoError(t, err)
			require.Len(t, reserved, 1)
			p, task, err = a.StartGitTask(ctx, id, "queued", reserved[0].Generation)
			require.NoError(t, err)
			restored, err := b.LoadGitCheckpoint(ctx, p, task)
			require.NoError(t, err)
			require.Equal(t, initial, restored)
			require.NoError(t, a.db.Exec("UPDATE git_recovery SET progressed_at='2000-01-01 00:00:00' WHERE task_id=?", id).Error)
			require.NoError(t, a.SetGitResult(ctx, types.GitPublishResult{TaskID: id, Ordinal: 0, Status: "skipped", Reason: "manual_copy"}, "failed", task.Generation))
			var n int64
			require.NoError(t, b.db.Table("git_recovery").Where("task_id=? AND progressed_at>'2000-01-02 00:00:00'", id).Count(&n).Error)
			require.EqualValues(t, 1, n)
			require.NoError(t, b.db.Table("git_publish_attempts").Where("task_id=? AND status='skipped' AND reason='manual_copy'", id).Count(&n).Error)
			require.EqualValues(t, 1, n)
			if backend == "sqlite" {
				require.NoError(t, a.db.Exec(`CREATE TRIGGER reject_checkpoint BEFORE UPDATE ON git_recovery BEGIN SELECT RAISE(ABORT,'checkpoint rejected'); END`).Error)
				require.ErrorContains(t, b.SaveGitCheckpoint(ctx, p, task, next.Cursor()), "checkpoint rejected")
				saved, err := a.LoadGitCheckpoint(ctx, p, task)
				require.NoError(t, err)
				require.Equal(t, initial, saved)
				require.NoError(t, a.db.Exec("DROP TRIGGER reject_checkpoint").Error)
			}
			require.NoError(t, a.SaveGitCheckpoint(ctx, p, task, next.Cursor()))
			saved, err := b.LoadGitCheckpoint(ctx, p, task)
			require.NoError(t, err)
			require.Equal(t, next, saved)
			require.Error(t, a.SaveGitCheckpoint(ctx, p, task, initial.Cursor()))
			require.NoError(t, a.db.Exec(`UPDATE git_recovery SET cursor_json='{}' WHERE task_id=?`, id).Error)
			_, err = b.LoadGitCheckpoint(ctx, p, task)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
		})
	}
}

func TestGitFailureHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			p, id := publicationTask(t, a, "src", "a.md", 1)
			task, err := a.LoadGitTask(t.Context(), p)
			require.NoError(t, err)
			require.NoError(t, a.FinishGitTask(t.Context(), id, "running", "failed", "task_invalid", task.Generation))
			var n int64
			require.NoError(t, b.db.Table("git_publish_attempts").Where("task_id=? AND generation=? AND status='failed' AND reason='task_invalid'", id, task.Generation).Count(&n).Error)
			require.EqualValues(t, 1, n)
		})
	}
}

func TestGitLeaseTakeover(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 1)
			old, err := a.ClaimGitPath(ctx, p, id, "a.md")
			require.NoError(t, err)
			var n int64
			require.NoError(t, a.db.Table("git_recovery").Where("task_id=? AND lease_until>CURRENT_TIMESTAMP", id).Count(&n).Error)
			require.EqualValues(t, 1, n)
			require.NoError(t, a.db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00' WHERE task_id=?", id).Error)
			require.Error(t, b.AbortGitPath(ctx, *old))
			require.Error(t, a.RenewGitLease(ctx, id, 1))
			type result struct {
				tasks []types.GitPreviewTask
				err   error
			}
			out := make(chan result, 2)
			for _, repo := range []*DataSourceRepository{a, b} {
				go func() { tasks, err := repo.ReserveGitRecoveries(ctx); out <- result{tasks, err} }()
			}
			x, y := <-out, <-out
			require.NoError(t, x.err)
			require.NoError(t, y.err)
			tasks := append(x.tasks, y.tasks...)
			require.Len(t, tasks, 1)
			fresh, task, err := b.StartGitTask(ctx, id, "queued", tasks[0].Generation)
			require.NoError(t, err)
			require.NoError(t, b.RenewGitLease(ctx, id, task.Generation))
			_, _, err = a.StartGitTask(ctx, id, "queued", tasks[0].Generation)
			require.Error(t, err)
			_, err = a.ClaimGitPath(ctx, p, id, "a.md")
			require.Error(t, err)
			claim, err := b.ClaimGitPath(ctx, fresh, id, "a.md")
			require.NoError(t, err)
			require.NotEqual(t, old.IntentID, claim.IntentID)
			require.Error(t, a.SetGitResult(ctx, types.GitPublishResult{TaskID: id, Status: "failed"}, "queued", 1))
			require.Error(t, a.FinishGitTask(ctx, id, "running", "failed", "task_invalid", 1))
			require.Error(t, a.AbortGitPath(ctx, *old))
			require.NoError(t, b.AbortGitPath(ctx, *claim))
			more, err := a.ReserveGitRecoveries(ctx)
			require.NoError(t, err)
			require.Empty(t, more)
		})
	}
}

func TestGitUnwrittenClaimRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 1)
			_, err := a.ClaimGitPath(ctx, p, id, "a.md")
			require.NoError(t, err)
			require.NoError(t, a.FinishGitTask(ctx, id, "running", "failed", "task_invalid", p.ExecutionGeneration))
			require.NoError(t, a.db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
			tasks, err := b.ReserveGitRecoveries(ctx)
			require.NoError(t, err)
			require.Len(t, tasks, 1)
			_, _, err = b.StartGitTask(ctx, id, "queued", tasks[0].Generation)
			require.NoError(t, err)
			bindings, err := a.ReadGitBindings(ctx, 1, "kb", "src")
			require.NoError(t, err)
			require.Empty(t, bindings)
		})
	}
}

func TestGitRecoveryBatch(t *testing.T) {
	a, _ := previewDatabase(t, "sqlite")
	ctx := t.Context()
	publicationTask(t, a, "src", "pending.md", 0)
	for range 34 {
		publicationTask(t, a, "src", "a.md", 1)
	}
	require.NoError(t, a.db.Exec("UPDATE git_preview_tasks SET created_at='2000-01-01 00:00:00'").Error)
	require.NoError(t, a.db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
	require.NoError(t, a.db.Exec("UPDATE git_previews SET payload='{}' WHERE id=(SELECT preview_id FROM git_preview_tasks WHERE status='running' ORDER BY id LIMIT 1)").Error)
	require.NoError(t, a.db.Exec("DELETE FROM git_recovery WHERE task_id=(SELECT id FROM git_preview_tasks WHERE status='running' ORDER BY id LIMIT 1)").Error)
	tasks, err := a.ReserveGitRecoveries(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 31)
	tasks, err = a.ReserveGitRecoveries(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	tasks, err = a.ReserveGitRecoveries(ctx)
	require.NoError(t, err)
	require.Empty(t, tasks)
	var n int64
	require.NoError(t, a.db.Table("git_preview_tasks").Where("status='pending'").Count(&n).Error)
	require.EqualValues(t, 1, n)
	require.NoError(t, a.db.Table("git_preview_tasks").Where("status='failed'").Count(&n).Error)
	require.EqualValues(t, 1, n)
}

func TestGitNativeFailureRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 1)
			c, err := a.ClaimGitPath(ctx, p, id, "a.md")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel) VALUES('doc',1,'kb','a.md',?,'git_repo')`, p.Changes[0].FileHash).Error)
			readyGit(t, a, *c, "doc")
			require.NoError(t, a.db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
			tasks, err := b.ReserveGitRecoveries(ctx)
			require.NoError(t, err)
			require.Len(t, tasks, 1)
			_, task, err := b.StartGitTask(ctx, id, "queued", tasks[0].Generation)
			require.NoError(t, err)
			require.ErrorIs(t, a.CompleteGitPath(ctx, *c, "doc"), types.ErrGitClaimInvalid)
			require.ErrorIs(t, a.AbortGitPath(ctx, *c), types.ErrGitClaimInvalid)
			c.Generation = task.Generation
			require.NoError(t, b.db.Exec("UPDATE knowledges SET parse_status='failed'").Error)
			require.NoError(t, b.db.Exec(`INSERT INTO git_publish_attempts(task_id,ordinal,generation,attempt,knowledge_id,intent_id,status,reason) VALUES(?,0,?,1,'doc',?,'failed','injected')`, id, task.Generation, c.IntentID).Error)
			require.Error(t, b.CompleteGitPath(ctx, *c, "doc"))
			var row types.GitPublishResult
			require.NoError(t, a.db.Where("task_id=?", id).Take(&row).Error)
			require.Equal(t, "processing", row.Status)
			require.NoError(t, b.db.Exec("DELETE FROM git_publish_attempts WHERE reason='injected'").Error)
			require.ErrorIs(t, b.CompleteGitPath(ctx, *c, "doc"), types.ErrGitNativeFailed)
			require.NoError(t, a.db.Where("task_id=?", id).Take(&row).Error)
			require.Equal(t, "native_failed", row.Reason)
			require.Error(t, a.AbortGitPath(ctx, *c))
		})
	}
}

func TestGitG04UpdateRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, state := range []string{"queued", "processing"} {
			t.Run(backend+"/"+state, func(t *testing.T) {
				a, b := previewDatabase(t, backend)
				require.NoError(t, a.db.Exec(`ALTER TABLE data_sources ADD COLUMN last_sync_at timestamp`).Error)
				require.NoError(t, a.db.Exec(`ALTER TABLE data_sources ADD COLUMN last_sync_result text; ALTER TABLE data_sources ADD COLUMN status text; ALTER TABLE data_sources ADD COLUMN error_message text`).Error)
				ctx := types.WithCaller(t.Context(), types.Caller{TenantID: 1, UserID: "user", Role: types.TenantRoleAdmin})
				first, id := publicationTask(t, a, "src", "a.md", 1)
				claim, err := a.ClaimGitPath(ctx, first, id, "a.md")
				require.NoError(t, err)
				require.NoError(t, a.db.Exec(`ALTER TABLE knowledges ADD COLUMN file_path text DEFAULT 'file.md'`).Error)
				require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel) VALUES('doc',1,'kb','a.md',?,'git_repo')`, first.Changes[0].FileHash).Error)
				readyGit(t, a, *claim, "doc")
				require.NoError(t, a.CompleteGitPath(ctx, *claim, "doc"))
				require.NoError(t, a.FinishGitTask(ctx, id, "running", "completed", "", first.ExecutionGeneration))
				p, id := publicationTask(t, a, "src", "a.md", 1)
				replace := func() {
					t.Helper()
					claim, err = a.ClaimGitPath(ctx, p, id, "a.md")
					require.NoError(t, err)
					require.NoError(t, a.db.Exec(`UPDATE knowledges SET id='next',file_hash=?`, p.Changes[0].FileHash).Error)
					readyGit(t, a, *claim, "next")
				}
				if state == "processing" {
					replace()
				}
				migration := "sqlite/000064"
				if backend == "postgres" {
					migration = "versioned/000150"
				}
				migrate := func(direction string) {
					t.Helper()
					data, err := os.ReadFile("../../../migrations/" + migration + "_git_recovery." + direction + ".sql")
					require.NoError(t, err)
					require.NoError(t, a.db.Exec(string(data)).Error)
				}
				migrate("down")
				require.NoError(t, a.db.Exec(`UPDATE git_publish_results SET published_sha='' WHERE task_id=?`, id).Error)
				require.NoError(t, a.db.Exec(`UPDATE git_preview_tasks SET status=? WHERE id=?`, state, id).Error)
				migrate("up")
				if state == "queued" {
					for _, scenario := range []string{"tampered", "version", "preserve"} {
						t.Run(scenario, func(t *testing.T) {
							tx := b.db.Begin()
							require.NoError(t, tx.Error)
							defer tx.Rollback()
							isolated := &DataSourceRepository{db: tx}
							want := ""
							switch scenario {
							case "tampered":
								fake := strings.Repeat("1", 40)
								require.NoError(t, tx.Exec("UPDATE git_publications SET published_sha=?", fake).Error)
								require.NoError(t, tx.Exec("UPDATE git_publish_results SET published_sha=? WHERE status='completed'", fake).Error)
								require.NoError(t, tx.Exec("UPDATE git_preview_tasks SET commit_sha=? WHERE status='completed'", fake).Error)
							case "version":
								require.NoError(t, tx.Exec("UPDATE git_bindings SET version=version+1").Error)
							case "preserve":
								want = strings.Repeat("2", 40)
								require.NoError(t, tx.Exec("UPDATE git_publish_results SET published_sha=? WHERE task_id=?", want, id).Error)
							}
							_, _, err := isolated.StartGitTask(ctx, id, state, p.ExecutionGeneration)
							require.NoError(t, err)
							var row types.GitPublishResult
							require.NoError(t, tx.Where("task_id=?", id).Take(&row).Error)
							require.Equal(t, want, row.PublishedSHA)
						})
					}
				}
				_, task, err := b.StartGitTask(ctx, id, state, p.ExecutionGeneration)
				require.NoError(t, err)
				p.ExecutionGeneration = task.Generation
				if state == "queued" {
					replace()
				}
				claim.Generation = task.Generation
				require.NoError(t, b.db.Exec(`UPDATE knowledges SET parse_status='failed'`).Error)
				require.ErrorIs(t, b.CompleteGitPath(ctx, *claim, "next"), types.ErrGitNativeFailed)
				require.NoError(t, b.FinishGitTask(ctx, id, "running", "failed", "", task.Generation))
				_, err = b.RetryGitResult(ctx, p, 0, task.Generation)
				require.NoError(t, err)
				var row types.GitPublishResult
				require.NoError(t, b.db.Where("task_id=?", id).Take(&row).Error)
				require.Equal(t, first.SHA, row.PublishedSHA)
			})
		}
	}
}

func TestGitRetryConcurrent(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			p, id := publicationTask(t, a, "src", "a.md", 1)
			ctx := types.WithCaller(t.Context(), types.Caller{TenantID: p.TenantID, UserID: p.UserID, Role: types.TenantRoleAdmin})
			require.NoError(t, a.FinishGitTask(ctx, id, "running", "failed", "submission_failed", p.ExecutionGeneration))
			start := make(chan struct{})
			results := make(chan error, 2)
			for _, repo := range []*DataSourceRepository{a, b} {
				go func() { <-start; _, err := repo.RetryGitResult(ctx, p, 0, p.ExecutionGeneration); results <- err }()
			}
			close(start)
			first, second := <-results, <-results
			if first != nil {
				first, second = second, first
			}
			require.NoError(t, first)
			require.ErrorIs(t, second, types.ErrGitClaimInvalid)
			_, _, err := a.StartGitTask(ctx, id, "queued", p.ExecutionGeneration)
			require.Error(t, err)
			_, task, err := b.StartGitTask(ctx, id, "queued", p.ExecutionGeneration+1)
			require.NoError(t, err)
			require.Equal(t, p.ExecutionGeneration+2, task.Generation)
		})
	}
}

func TestGitDowngradeMultipleAttempts(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			testGitDowngradeMultipleAttempts(t, backend)
		})
	}
}

func testGitDowngradeMultipleAttempts(t *testing.T, backend string) {
	a, _ := previewDatabase(t, backend)
	_, id := publicationTask(t, a, "src", "a.md", 1)
	require.NoError(t, a.db.Exec("UPDATE git_publish_results SET status='completed',knowledge_id='doc',intent_id='first',attempt=1 WHERE task_id=?", id).Error)
	_, other := publicationTask(t, a, "src", "b.md", 1)
	require.NoError(t, a.db.Exec("UPDATE git_publish_results SET status='completed',knowledge_id='doc',intent_id='second',attempt=2 WHERE task_id=?", other).Error)
	path := "sqlite/000064_git_recovery.down.sql"
	indexes := a.db.Table("sqlite_master").Where("type='index' AND name IN ('git_publish_results_document','git_publish_results_active')")
	if backend == "postgres" {
		path = "versioned/000150_git_recovery.down.sql"
		indexes = a.db.Table("pg_indexes").Where("schemaname=current_schema() AND indexname IN ('git_publish_results_document','git_publish_results_active')")
	}
	sql, err := os.ReadFile("../../../migrations/" + path)
	require.NoError(t, err)
	err = a.db.Exec(string(sql)).Error
	if backend == "postgres" {
		require.ErrorContains(t, err, "23505")
	} else {
		require.ErrorContains(t, err, "UNIQUE")
	}
	var n int64
	require.NoError(t, indexes.Count(&n).Error)
	require.EqualValues(t, 2, n)
	require.NoError(t, a.db.Table("git_publish_results").Where("knowledge_id='doc'").Count(&n).Error)
	require.EqualValues(t, 2, n)
}

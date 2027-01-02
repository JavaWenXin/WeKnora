package repository

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestGitDisable(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := types.WithCaller(t.Context(), types.Caller{TenantID: 1, UserID: "user", Role: types.TenantRoleAdmin})
			original, id := publicationTask(t, a, "src", "a.md", 1)
			claim, err := a.ClaimGitPath(ctx, original, id, "a.md")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel) VALUES ('doc',1,'kb','a.md',?,'git_repo')`, original.Changes[0].FileHash).Error)
			readyGit(t, a, *claim, "doc")
			require.NoError(t, a.CompleteGitPath(ctx, *claim, "doc"))
			migrate := func(direction string) {
				t.Helper()
				prefix := map[string]string{"sqlite": "sqlite/000065", "postgres": "versioned/000151"}[backend]
				sql, err := os.ReadFile("../../../migrations/" + prefix + "_git_disable." + direction + ".sql")
				require.NoError(t, err)
				require.NoError(t, a.db.Exec(string(sql)).Error)
			}
			migrate("up")
			migrate("down")
			migrate("up")
			approvalMigration := func(direction string) string {
				t.Helper()
				prefix := map[string]string{"sqlite": "sqlite/000066", "postgres": "versioned/000152"}[backend]
				sql, err := os.ReadFile("../../../migrations/" + prefix + "_git_disable_approval." + direction + ".sql")
				require.NoError(t, err)
				return string(sql)
			}
			require.NoError(t, a.db.Exec(approvalMigration("up")).Error)
			require.NoError(t, a.db.Exec("UPDATE git_publications SET disable_approval_pending=true").Error)
			require.Error(t, a.db.Transaction(func(tx *gorm.DB) error { return tx.Exec(approvalMigration("down")).Error }))
			if backend == "postgres" {
				// 模拟升级后进程重启，释放旧表结构对应的 pgx 预编译语句。
				pool, err := a.db.DB()
				require.NoError(t, err)
				pool.SetMaxIdleConns(0)
				pool.SetMaxIdleConns(2)
			}
			p := &types.GitPreview{ID: uuid.NewString(), TenantID: 1, UserID: "user", KnowledgeBaseID: "kb", DataSourceID: "src", PublicationVersion: 1, DisableVersion: 1, ConfigVersion: original.ConfigVersion, SHA: original.SHA, ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond), ZeroMatches: true, Counts: map[string]int{types.GitPendingDisable: 1}, Changes: []types.GitChange{{Kind: types.GitPendingDisable, Path: "a.md", Reason: "outside_selection", BindingVersion: 1}}}
			require.NoError(t, a.SaveGitPreview(ctx, p))
			paths := []string{"a.md"}
			validate := func(*types.DataSource, []types.GitBinding, types.GitDocuments) error { return nil }
			stop := errors.New("scan rejected")
			_, err = a.ConsumeGitDisable(ctx, p, paths, func(*types.DataSource, []types.GitBinding, types.GitDocuments) error { return stop })
			require.ErrorIs(t, err, stop)
			for _, pair := range [][2]string{
				{"UPDATE git_publish_results SET tags_manually_edited=true", "UPDATE git_publish_results SET tags_manually_edited=false"},
				{"UPDATE knowledges SET enable_status='disabled'", "UPDATE knowledges SET enable_status='enabled'"},
				{"UPDATE users SET is_active=false", "UPDATE users SET is_active=true"},
				{"UPDATE knowledges SET title='edit'", "UPDATE knowledges SET title='a.md'"},
				{"UPDATE chunks SET content_revision=1", "UPDATE chunks SET content_revision=0"},
				{"UPDATE git_publish_results SET status='failed'", "UPDATE git_publish_results SET status='completed'"},
				{"UPDATE git_bindings SET version=2", "UPDATE git_bindings SET version=1"},
				{"UPDATE git_bindings SET data_source_id='other'", "UPDATE git_bindings SET data_source_id='src'"},
			} {
				require.NoError(t, a.db.Exec(pair[0]).Error)
				_, err = a.ConsumeGitDisable(ctx, p, paths, validate)
				require.Error(t, err, pair[0])
				require.NoError(t, a.db.Exec(pair[1]).Error)
			}
			reselected := *original
			reselected.ExecutionGeneration = 0
			reselected.ID = uuid.NewString()
			reselected.Include = []string{"a.md"}
			reselected.Changes = []types.GitChange{{Kind: types.GitUnchanged, Path: "a.md", BindingVersion: 1, BlobID: original.Changes[0].BlobID, FileHash: original.Changes[0].FileHash}}
			require.NoError(t, b.SaveGitPreview(ctx, &reselected))
			reselectedTask, err := b.ConsumeGitPreview(ctx, &reselected, false, validate, true)
			require.NoError(t, err)
			_, err = a.ConsumeGitDisable(ctx, p, paths, validate)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid, "same SHA published after preview")
			second, secondID := publicationTask(t, a, "src", "b.md", 1)
			other, err := a.ClaimGitPath(ctx, second, secondID, "b.md")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,title,file_name,file_hash,channel) VALUES ('other',1,'kb','b.md','b.md',?,'git_repo')`, second.Changes[0].FileHash).Error)
			readyGit(t, a, *other, "other")
			require.NoError(t, a.CompleteGitPath(ctx, *other, "other"))
			require.NoError(t, a.db.Model(&types.GitPreviewTask{}).Where("id IN ?", []string{id, reselectedTask.ID, secondID}).UpdateColumn("status", "completed").Error)
			p.ID = uuid.NewString()
			p.Changes = append(p.Changes, types.GitChange{Kind: types.GitPendingDisable, Path: "b.md", Reason: "outside_selection", BindingVersion: 1})
			p.Counts[types.GitPendingDisable] = 2
			require.NoError(t, a.SaveGitPreview(ctx, p))
			require.NoError(t, a.db.Exec("ALTER TABLE git_disable_items RENAME TO unavailable_items").Error)
			_, err = a.ConsumeGitDisable(ctx, p, paths, validate)
			require.Error(t, err)
			require.NoError(t, a.db.Exec("ALTER TABLE unavailable_items RENAME TO git_disable_items").Error)
			_, existing, err := a.LoadGitPreview(ctx, p)
			require.NoError(t, err)
			require.Nil(t, existing)
			type result struct {
				task *types.GitPreviewTask
				err  error
			}
			out := make(chan result, 2)
			start := make(chan struct{})
			for _, repo := range []*DataSourceRepository{a, b} {
				go func() {
					<-start
					task, err := repo.ConsumeGitDisable(ctx, p, paths, validate)
					out <- result{task, err}
				}()
			}
			close(start)
			x, y := <-out, <-out
			require.NoError(t, x.err)
			require.NoError(t, y.err)
			require.Equal(t, x.task.ID, y.task.ID)
			require.Equal(t, "queued", x.task.Status)
			var n int64
			require.NoError(t, a.db.Table("git_disable_items").Where("task_id=? AND knowledge_id='doc' AND path='a.md' AND binding_version=1 AND status='queued' AND disabled_at IS NULL", x.task.ID).Count(&n).Error)
			require.EqualValues(t, 1, n)
			_, err = a.ConsumeGitDisable(ctx, p, []string{"b.md"}, nil)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
			latest, err := a.GitTaskPreviewBefore(ctx, p, nil)
			require.NoError(t, err)
			require.Equal(t, p.ID, latest)
			_, err = a.ConsumeGitPreview(ctx, p, true, validate, true)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
			p.ID = uuid.NewString()
			require.NoError(t, a.SaveGitPreview(ctx, p))
			_, err = a.ConsumeGitDisable(ctx, p, []string{"a.md", "b.md"}, validate)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
			_, existing, err = a.LoadGitPreview(ctx, p)
			require.NoError(t, err)
			require.Nil(t, existing)
			saved, active, err := a.GitDisableSnapshot(ctx, x.task.ID, x.task.Generation)
			require.NoError(t, err)
			require.NoError(t, a.ApplyGitDisable(ctx, saved, active, validate))
			require.Error(t, a.ApplyGitDisable(ctx, saved, active, validate))
			require.NoError(t, a.db.Table("knowledges").Where("id='doc' AND enable_status='disabled' OR id='other' AND enable_status='enabled'").Count(&n).Error)
			require.EqualValues(t, 2, n)
			bindings, err := a.ReadGitBindings(ctx, 1, "kb", "src")
			require.NoError(t, err)
			require.Equal(t, active.ID, bindings[0].DisabledTaskID)
			require.False(t, bindings[0].DisableApprovalPending)
			restore := *saved
			restore.ID = uuid.NewString()
			restore.Confirmable = true
			restore.ZeroMatches = false
			restore.Counts = map[string]int{types.GitRestore: 1}
			restore.Changes = []types.GitChange{{Path: "a.md", Kind: types.GitRestore, RestoreTaskID: active.ID, Reason: "restore", BlobID: bindings[0].BlobID, FileHash: bindings[0].FileHash, BindingVersion: 1}}
			require.NoError(t, a.SaveGitPreview(ctx, &restore))
			require.NoError(t, a.db.Exec("UPDATE git_disable_items SET binding_version=2").Error)
			_, err = a.ConsumeGitPreview(ctx, &restore, false, validate, true)
			require.Error(t, err)
			require.NoError(t, a.db.Table("knowledges").Where("id='doc' AND enable_status='disabled'").Count(&n).Error)
			require.EqualValues(t, 1, n)
			require.NoError(t, a.db.Exec("UPDATE git_disable_items SET binding_version=1").Error)
			restored, err := a.ConsumeGitPreview(ctx, &restore, false, validate, true)
			require.NoError(t, err)
			again, err := b.ConsumeGitPreview(ctx, &restore, false, validate, true)
			require.NoError(t, err)
			require.Equal(t, restored.ID, again.ID)
			require.NoError(t, a.db.Table("knowledges").Where("id='doc' AND enable_status='enabled'").Count(&n).Error)
			require.EqualValues(t, 1, n)
			require.NoError(t, a.db.Table("git_disable_items").Where("status='restored'").Count(&n).Error)
			require.EqualValues(t, 1, n)
			p = saved
			require.NoError(t, a.db.Exec("UPDATE git_disable_items SET target_version='tampered'").Error)
			_, err = a.ConsumeGitDisable(ctx, p, paths, nil)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
			prefix := map[string]string{"sqlite": "sqlite/000065", "postgres": "versioned/000151"}[backend]
			down, err := os.ReadFile("../../../migrations/" + prefix + "_git_disable.down.sql")
			require.NoError(t, err)
			require.Error(t, a.db.Exec(string(down)).Error)
			require.NoError(t, a.db.Table("git_disable_items").Count(&n).Error)
			require.EqualValues(t, 1, n)
			require.NoError(t, a.db.Exec("DELETE FROM git_disable_items").Error)
			require.NoError(t, a.db.Exec(approvalMigration("down")).Error)
			migrate("down")
		})
	}
}

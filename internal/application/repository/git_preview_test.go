package repository

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func previewDatabase(t *testing.T, backend string) (*DataSourceRepository, *DataSourceRepository) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "preview.db") + "?_busy_timeout=10000&_foreign_keys=on"
	migration := "../../../migrations/sqlite/000062_git_preview"
	open := func() gorm.Dialector { return sqlite.Open(file) }
	if backend == "postgres" {
		dsn := os.Getenv("WEKNORA_REPOSITORY_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("requires dedicated disposable PostgreSQL database")
		}
		cfg, err := pgx.ParseConfig(dsn)
		require.NoError(t, err)
		schema := "preview_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		admin := stdlib.OpenDB(*cfg)
		t.Cleanup(func() { admin.Close() })
		_, err = admin.Exec("CREATE SCHEMA " + schema)
		require.NoError(t, err)
		t.Cleanup(func() { _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, err) })
		scoped := cfg.Copy()
		scoped.RuntimeParams["search_path"] = schema
		open = func() gorm.Dialector { return postgres.New(postgres.Config{Conn: stdlib.OpenDB(*scoped)}) }
		migration = "../../../migrations/versioned/000148_git_preview"
	}
	connect := func() *DataSourceRepository {
		db, err := gorm.Open(open(), &gorm.Config{})
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { pool.Close() })
		return &DataSourceRepository{db: db}
	}
	a, b := connect(), connect()
	migrate := func(direction string) {
		data, err := os.ReadFile(migration + "." + direction + ".sql")
		require.NoError(t, err)
		require.NoError(t, a.db.Exec(string(data)).Error)
	}
	migrate("up")
	migrate("down")
	migrate("up")
	require.NoError(t, a.db.Exec(`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamp)`).Error)
	require.NoError(t, a.db.Exec(`INSERT INTO knowledge_bases VALUES ('kb',1,NULL)`).Error)
	require.NoError(t, a.db.Exec(`CREATE TABLE data_sources(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,type text,config text,deleted_at timestamp)`).Error)
	require.NoError(t, a.db.Exec(`INSERT INTO data_sources VALUES ('src',1,'kb','git_repo','{"settings":{"repo_url":"https://example.org/a.git","branch":"main"}}',NULL)`).Error)
	require.NoError(t, a.db.AutoMigrate(&types.TenantMember{}))
	require.NoError(t, NewTenantMemberRepository(a.db).Create(t.Context(), &types.TenantMember{TenantID: 1, UserID: "user", Role: types.TenantRoleAdmin}))
	return a, b
}

func TestGitPreviewConcurrent(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p := &types.GitPreview{ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb", DataSourceID: "src", UserID: "user", Confirmable: true, ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond), Changes: []types.GitChange{{Kind: types.GitAdded, Path: "a.md"}}}
			require.NoError(t, a.SaveGitPreview(ctx, p))
			validate := func(ds *types.DataSource, rows []types.GitBinding) error {
				if ds.ID != "src" || rows == nil || len(rows) != 0 {
					return types.ErrGitPreviewInvalid
				}
				return nil
			}
			require.NoError(t, a.db.Exec(`INSERT INTO git_preview_tasks VALUES ('forced',?,'pending',false,?)`, p.ID, time.Now().UTC()).Error)
			_, err := a.ConsumeGitPreview(ctx, p, false, validate)
			require.Error(t, err)
			require.NoError(t, a.db.Exec(`DELETE FROM git_preview_tasks WHERE id='forced'`).Error)
			_, task, err := b.LoadGitPreview(ctx, p)
			require.NoError(t, err)
			require.Nil(t, task)
			type outcome struct {
				task *types.GitPreviewTask
				err  error
			}
			results := make(chan outcome, 2)
			start := make(chan struct{})
			for _, repo := range []*DataSourceRepository{a, b} {
				go func() {
					<-start
					task, err := repo.ConsumeGitPreview(ctx, p, false, validate)
					results <- outcome{task, err}
				}()
			}
			close(start)
			one, two := <-results, <-results
			require.NoError(t, one.err)
			require.NoError(t, two.err)
			require.NotEmpty(t, one.task.ID)
			require.Equal(t, one.task.ID, two.task.ID)
			var n int64
			require.NoError(t, a.db.Model(&types.GitPreviewTask{}).Count(&n).Error)
			require.EqualValues(t, 1, n)
			require.NoError(t, a.db.Exec(`UPDATE git_previews SET expires_at=? WHERE id=?`, time.Now().UTC().Add(-time.Hour), p.ID).Error)
			p.ID = uuid.NewString()
			require.NoError(t, a.SaveGitPreview(ctx, p))
			require.NoError(t, a.db.Table("git_previews").Count(&n).Error)
			require.EqualValues(t, 2, n)
		})
	}
}

func TestGitPreviewProjection(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			for _, owner := range []string{"src", "other"} {
				require.NoError(t, a.db.Exec(`INSERT INTO git_bindings VALUES (1,'kb',?,'https://example.org/a.git','main',?,?,?,'markdown-v1',false,1)`, owner, owner+".md", owner, strings.Repeat("a", 40)).Error)
			}
			require.NoError(t, a.db.Exec(`INSERT INTO git_bindings SELECT 2,knowledge_base_id,data_source_id,repo_url,branch,path,knowledge_id,blob_id,processing_version,manually_modified,version FROM git_bindings`).Error)
			rows, err := b.ReadGitBindings(ctx, 1, "kb", "src")
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.False(t, rows[0].Owned)
			require.True(t, rows[1].Owned)
			require.Equal(t, "src", rows[1].KnowledgeID)
			_, err = b.ReadGitBindings(ctx, 2, "kb", "src")
			require.Error(t, err)
			p := &types.GitPreview{ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb", DataSourceID: "src", UserID: "user", Confirmable: true, ExpiresAt: time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond), Changes: []types.GitChange{{Kind: types.GitAdded, Path: "a.md"}}}
			require.NoError(t, a.SaveGitPreview(ctx, p))
			validate := func(*types.DataSource, []types.GitBinding) error { return nil }
			_, err = b.ConsumeGitPreview(ctx, p, false, validate)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
			expired := *p
			p.ID = uuid.NewString()
			p.ExpiresAt = p.ExpiresAt.Add(time.Hour)
			require.NoError(t, a.SaveGitPreview(ctx, p))
			_, _, err = b.LoadGitPreview(ctx, &expired)
			require.Error(t, err)
			wrong := *p
			wrong.UserID = "other"
			_, err = b.ConsumeGitPreview(ctx, &wrong, false, validate)
			require.Error(t, err)
			require.NoError(t, a.db.Exec(`UPDATE data_sources SET knowledge_base_id='changed'`).Error)
			_, err = b.ConsumeGitPreview(ctx, p, false, validate)
			require.Error(t, err)
			var n int64
			require.NoError(t, a.db.Model(&types.GitPreviewTask{}).Count(&n).Error)
			require.Zero(t, n)
		})
	}
}

func TestGitPreviewMemberWait(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p := &types.GitPreview{ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb", DataSourceID: "src", UserID: "user", Confirmable: true, ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond), Changes: []types.GitChange{{Kind: types.GitAdded, Path: "a.md"}}}
			require.NoError(t, a.SaveGitPreview(ctx, p))
			tx := a.db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			require.NoError(t, tx.Exec(`UPDATE data_sources SET type=type WHERE id='src'`).Error)
			pool, err := b.db.DB()
			require.NoError(t, err)
			result := make(chan error, 1)
			go func() {
				_, err := b.ConsumeGitPreview(ctx, p, false, func(*types.DataSource, []types.GitBinding) error { return nil })
				result <- err
			}()
			require.Eventually(t, func() bool { return pool.Stats().InUse > 0 }, time.Second, time.Millisecond)
			require.NoError(t, NewTenantMemberRepository(tx).UpdateRole(ctx, "user", 1, types.TenantRoleViewer))
			require.NoError(t, tx.Commit().Error)
			require.ErrorIs(t, <-result, datasource.ErrDataSourceNotFound)
			var n int64
			require.NoError(t, a.db.Table("git_preview_tasks").Count(&n).Error)
			require.Zero(t, n)
			require.NoError(t, a.db.Table("git_previews").Where("id=? AND consumed_at IS NULL", p.ID).Count(&n).Error)
			require.EqualValues(t, 1, n)
		})
	}
}

func TestGitPreviewKnowledgeBaseWait(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for scenario, update := range map[string]string{"deleted": "deleted_at=CURRENT_TIMESTAMP", "transferred": "tenant_id=2"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				a, b := previewDatabase(t, backend)
				ctx := t.Context()
				p := &types.GitPreview{ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb", DataSourceID: "src", UserID: "user", Confirmable: true, ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond), Changes: []types.GitChange{{Kind: types.GitAdded, Path: "a.md"}}}
				require.NoError(t, a.SaveGitPreview(ctx, p))
				tx := a.db.Begin()
				require.NoError(t, tx.Error)
				defer tx.Rollback()
				require.NoError(t, tx.Exec("UPDATE knowledge_bases SET "+update+" WHERE id='kb'").Error)
				pool, err := b.db.DB()
				require.NoError(t, err)
				result := make(chan error, 1)
				go func() {
					_, err := b.ConsumeGitPreview(ctx, p, false, func(*types.DataSource, []types.GitBinding) error { return nil })
					result <- err
				}()
				require.Eventually(t, func() bool { return pool.Stats().InUse > 0 || len(result) > 0 }, time.Second, time.Millisecond)
				select {
				case err := <-result:
					t.Fatalf("consume returned before knowledge base commit: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				require.NoError(t, tx.Commit().Error)
				require.ErrorIs(t, <-result, datasource.ErrDataSourceNotFound)
				var n int64
				require.NoError(t, a.db.Table("git_preview_tasks").Count(&n).Error)
				require.Zero(t, n)
				require.NoError(t, a.db.Table("git_previews").Where("id=? AND consumed_at IS NULL", p.ID).Count(&n).Error)
				require.EqualValues(t, 1, n)
			})
		}
	}
}

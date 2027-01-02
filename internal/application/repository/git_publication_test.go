package repository

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func publicationTask(t *testing.T, r *DataSourceRepository, source, name string, version int) (*types.GitPreview, string) {
	t.Helper()
	ctx := t.Context()
	ds, err := r.FindByID(ctx, source)
	require.NoError(t, err)
	p := &types.GitPreview{
		ID: uuid.NewString(), ConfigVersion: gitrepo.ConfigVersion(ds, utils.GetMaxFileSize()), PublicationVersion: version,
		TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: source, UserID: "user",
		Confirmable: true, ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond), SHA: strings.Repeat("b", 40),
		Changes: []types.GitChange{{Kind: types.GitAdded, Path: name, BlobID: strings.Repeat("a", 40), FileHash: strings.Repeat("c", 32)}},
	}
	bindings, err := r.ReadGitBindings(ctx, ds.TenantID, ds.KnowledgeBaseID, source)
	require.NoError(t, err)
	for _, b := range bindings {
		if b.Owned && b.Path == name && b.KnowledgeID != "" {
			p.Changes[0].Kind = types.GitUpdated
			p.Changes[0].BindingVersion = b.Version
			p.Changes[0].FileHash = strings.Repeat("d", 32)
			p.Changes[0].BlobID = strings.Repeat("e", 40)
			p.SHA = strings.Repeat("f", 40)
		}
	}
	require.NoError(t, r.SaveGitPreview(ctx, p))
	task, err := r.ConsumeGitPreview(ctx, p, false, func(*types.DataSource, []types.GitBinding, types.GitDocuments) error { return nil }, version == 1)
	require.NoError(t, err)
	if version == 1 {
		// 旧版遗留的并行任务用于验证路径隔离及批量恢复。
		if task.Status == types.GitTaskWaiting {
			require.NoError(t, r.db.Model(&types.GitPreviewTask{}).Where("id=?", task.ID).UpdateColumn("status", "queued").Error)
		}
		_, started, startErr := r.StartGitTask(ctx, task.ID, "queued", 0)
		require.NoError(t, startErr)
		p.ExecutionGeneration = started.Generation
	}
	return p, task.ID
}

func TestGitPublicationConcurrent(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			require.NoError(t, a.db.Exec(`INSERT INTO data_sources VALUES ('other',1,'kb','git_repo','{"settings":{"provider":"gitea","repo_url":"https://EXAMPLE.org:0443/a","branch":"main"}}',NULL)`).Error)
			var longPath strings.Builder
			for range 100 {
				longPath.WriteString(uuid.NewString() + "/")
			}
			name := longPath.String() + "a.md"
			first, id1 := publicationTask(t, a, "src", name, 1)
			second, id2 := publicationTask(t, b, "other", name, 1)
			old, oldID := publicationTask(t, a, "src", name, 0)
			var repo interfaces.GitPublicationRepository = a
			_, err := repo.ClaimGitPath(ctx, old, oldID, name)
			require.Error(t, err)
			type result struct {
				claim *types.GitClaim
				err   error
			}
			results := make(chan result, 2)
			start := make(chan struct{})
			for i, r := range []*DataSourceRepository{a, b} {
				go func() {
					<-start
					c, e := r.ClaimGitPath(ctx, []*types.GitPreview{first, second}[i], []string{id1, id2}[i], name)
					results <- result{c, e}
				}()
			}
			close(start)
			one, two := <-results, <-results
			if one.err != nil {
				one, two = two, one
			}
			require.NoError(t, one.err)
			require.ErrorIs(t, two.err, types.ErrGitSourceOccupied)
			claim := *one.claim
			winner, taskID := first, id1
			if claim.DataSourceID == "other" {
				winner, taskID = second, id2
			}
			_, err = repo.ClaimGitPath(ctx, winner, taskID, name)
			require.ErrorIs(t, err, types.ErrGitSourceOccupied)
			require.ErrorIs(t, b.Delete(ctx, claim.DataSourceID), types.ErrGitSourceOccupied)
			rows, err := a.ReadGitBindings(ctx, 1, "kb", claim.DataSourceID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Empty(t, rows[0].KnowledgeID)
			require.NotEmpty(t, rows[0].IntentID)
			stale := claim
			stale.IntentID = "wrong"
			require.Error(t, repo.AbortGitPath(ctx, stale))
			require.Error(t, repo.CompleteGitPath(ctx, claim, "missing"))
			metadata := fmt.Sprintf(`{"datasource_id":%q,"external_id":%q}`, claim.DataSourceID, claim.ExternalID)
			require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata,deleted_at) VALUES('doc',1,'kb','a.md',?,'git_repo',?,NULL)`, strings.Repeat("c", 32), metadata).Error)
			readyGit(t, a, claim, "doc")
			require.NoError(t, repo.CompleteGitPath(ctx, claim, "doc"))
			require.Error(t, repo.AbortGitPath(ctx, claim))
			require.Error(t, repo.CompleteGitPath(ctx, claim, "doc"))
			rows, err = b.ReadGitBindings(ctx, 1, "kb", claim.DataSourceID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "doc", rows[0].KnowledgeID)
			require.Empty(t, rows[0].IntentID)
			require.Equal(t, first.SHA, rows[0].PublishedSHA)
			require.EqualValues(t, 1, rows[0].Version)
			require.ErrorIs(t, a.Delete(ctx, claim.DataSourceID), types.ErrGitSourceOccupied)
		})
	}
}

func TestGitPublicationIsolation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			require.NoError(t, a.db.Exec(`INSERT INTO knowledge_bases VALUES ('kb2',1,NULL),('kb3',2,NULL)`).Error)
			require.NoError(t, NewTenantMemberRepository(a.db).Create(ctx, &types.TenantMember{TenantID: 2, UserID: "user", Role: types.TenantRoleAdmin}))
			require.NoError(t, a.db.Exec(`INSERT INTO data_sources SELECT 'second',1,'kb2',type,config,deleted_at FROM data_sources WHERE id='src' UNION ALL SELECT 'tenant',2,'kb3',type,config,deleted_at FROM data_sources WHERE id='src' UNION ALL SELECT 'repo',1,'kb',type,replace(config,'/a.git','/b.git'),deleted_at FROM data_sources WHERE id='src'`).Error)
			var repo interfaces.GitPublicationRepository = b
			type result struct {
				c   *types.GitClaim
				err error
			}
			var claims []types.GitClaim
			start := make(chan struct{})
			out := make(chan result, 4)
			for _, source := range []string{"src", "second", "tenant", "repo"} {
				p, id := publicationTask(t, a, source, "a.md", 1)
				go func() { <-start; c, err := repo.ClaimGitPath(ctx, p, id, "a.md"); out <- result{c, err} }()
			}
			close(start)
			for range 4 {
				item := <-out
				require.NoError(t, item.err)
				claims = append(claims, *item.c)
			}
			for _, c := range claims {
				require.NoError(t, repo.AbortGitPath(ctx, c))
				require.NoError(t, a.Delete(ctx, c.DataSourceID))
			}
		})
	}
}

func TestGitPublicationUpdate(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			require.NoError(t, a.db.Exec(`UPDATE data_sources SET config=replace(config,'/a.git','/a.git.git')`).Error)
			p, id := publicationTask(t, a, "src", "a.md", 1)
			ext := gitrepo.ExternalID("https://example.org/a.git", "main", "a.md")
			metadata := fmt.Sprintf(`{"datasource_id":"src","external_id":%q}`, ext)
			require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata,deleted_at) VALUES('doc',1,'kb','a.md',?,'git_repo',?,NULL)`, p.Changes[0].FileHash, metadata).Error)
			_, err := b.ClaimGitPath(ctx, p, id, "a.md")
			var conflict *types.GitConflictError
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, "existing_source", conflict.Reason)
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP`).Error)
			c, err := b.ClaimGitPath(ctx, p, id, "a.md")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET deleted_at=NULL`).Error)
			require.Error(t, a.CompleteGitPath(ctx, *c, "doc"), "missing native completion")
			readyGit(t, a, *c, "doc")
			require.NoError(t, a.CompleteGitPath(ctx, *c, "doc"))
			next, nextID := publicationTask(t, a, "src", "a.md", 1)
			c, err = b.ClaimGitPath(ctx, next, nextID, "a.md")
			require.NoError(t, err)
			require.Equal(t, "doc", c.KnowledgeID)
			require.Error(t, b.CompleteGitPath(ctx, *c, "doc"))
			require.NoError(t, b.AbortGitPath(ctx, *c))
			rows, err := a.ReadGitBindings(ctx, 1, "kb", "src")
			require.NoError(t, err)
			require.Equal(t, p.SHA, rows[0].PublishedSHA)
			require.EqualValues(t, 1, rows[0].Version)
			var original time.Time
			require.NoError(t, a.db.Table("knowledges").Select("updated_at").Row().Scan(&original))
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET updated_at=?`, original.Add(time.Second)).Error)
			_, err = b.ClaimGitPath(ctx, next, nextID, "a.md")
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, "manually_modified", conflict.Reason)
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET updated_at=?`, original).Error)
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET file_hash='manual'`).Error)
			_, err = b.ClaimGitPath(ctx, next, nextID, "a.md")
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, "manually_modified", conflict.Reason)
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET file_hash=?`, p.Changes[0].FileHash).Error)
			c, err = b.ClaimGitPath(ctx, next, nextID, "a.md")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(`UPDATE knowledges SET file_hash=?,id='replacement'`, next.Changes[0].FileHash).Error)
			readyGit(t, a, *c, "replacement")
			require.NoError(t, b.CompleteGitPath(ctx, *c, "replacement"))
			rows, err = a.ReadGitBindings(ctx, 1, "kb", "src")
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "replacement", rows[0].KnowledgeID)
			require.EqualValues(t, 2, rows[0].Version)
			require.Equal(t, next.SHA, rows[0].PublishedSHA)
		})
	}
}

func TestGitPublicationUnlinkRace(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 1)
			start := make(chan struct{})
			unlink := make(chan error, 1)
			claim := make(chan error, 1)
			go func() { <-start; unlink <- a.Delete(ctx, "src") }()
			go func() { <-start; _, err := b.ClaimGitPath(ctx, p, id, "a.md"); claim <- err }()
			close(start)
			removed, claimed := <-unlink, <-claim
			if removed == nil {
				require.Error(t, claimed)
			} else {
				require.ErrorIs(t, removed, types.ErrGitSourceOccupied)
				require.NoError(t, claimed)
			}
			var orphans int64
			require.NoError(t, a.db.Table("git_publications p").Joins("JOIN data_sources d ON d.id=p.data_source_id").Where("d.deleted_at IS NOT NULL").Count(&orphans).Error)
			require.Zero(t, orphans)
		})
	}
}

func TestGitPublicationLegacyMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, _ := previewDatabase(t, backend)
			base := "../../../migrations/sqlite/000063_git_publications"
			if backend == "postgres" {
				base = "../../../migrations/versioned/000149_git_publications"
			}
			run := func(direction string) error {
				data, err := os.ReadFile(base + "." + direction + ".sql")
				require.NoError(t, err)
				return a.db.Exec(string(data)).Error
			}
			down, err := os.ReadFile("../../../migrations/" + map[string]string{"sqlite": "sqlite/000064", "postgres": "versioned/000150"}[backend] + "_git_recovery.down.sql")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(string(down)).Error)
			require.NoError(t, run("down"))
			for _, owner := range []string{"src", "other"} {
				require.NoError(t, a.db.Exec(`INSERT INTO git_bindings VALUES(1,'kb',?,'https://example.org/a.git','main','a.md',?,?,'markdown-v1',false,1)`, owner, owner, strings.Repeat("a", 40)).Error)
			}
			require.ErrorContains(t, run("up"), "git_bindings_duplicate")
			var n int64
			require.NoError(t, a.db.Table("git_bindings").Count(&n).Error)
			require.EqualValues(t, 2, n)
		})
	}
}

func TestGitPublicationGuards(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			for _, scenario := range []string{"demoted", "disabled", "deleted_user", "moved", "renamed", "custom_metadata", "tag", "auto_before", "auto_after", "auto_cleared", "auto_reselected", "mixed", "manual_delete", "manual_clear", "manual_question", "auto_cleanup", "retired_chunk", "retired_tag", "tag_after", "chunk", "edited_at_completion", "config", "key_scope"} {
				t.Run(scenario, func(t *testing.T) {
					a, b := previewDatabase(t, backend)
					ctx := t.Context()
					p, id := publicationTask(t, a, "src", "a.md", 1)
					restricted := types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KnowledgeBaseIDs: types.StringArray{"other"}})
					if scenario == "key_scope" {
						_, err := b.ClaimGitPath(restricted, p, id, "a.md")
						require.Error(t, err)
					}
					c, err := b.ClaimGitPath(ctx, p, id, "a.md")
					require.NoError(t, err)
					metadata := fmt.Sprintf(`{"datasource_id":"src","external_id":%q}`, c.ExternalID)
					require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata) VALUES('doc',1,'kb','a.md',?,'git_repo',?)`, p.Changes[0].FileHash, metadata).Error)
					require.NoError(t, a.db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision,deleted_at) VALUES('c',1,'kb','doc',0,NULL),('other',2,'kb','doc',2,NULL),('other-kb',1,'other','doc',1,NULL),('deleted',1,'kb','doc',1,CURRENT_TIMESTAMP)`).Error)
					readyGit(t, a, *c, "doc")
					switch scenario {
					case "key_scope":
						ctx = restricted
					case "disabled":
						require.NoError(t, a.db.Exec("UPDATE users SET is_active=false").Error)
					case "deleted_user":
						require.NoError(t, a.db.Exec("UPDATE users SET deleted_at=CURRENT_TIMESTAMP").Error)
					case "auto_before", "auto_after", "auto_cleared", "auto_reselected", "mixed":
						repo := NewKnowledgeRepository(a.db)
						require.NoError(t, a.db.Exec(`CREATE TABLE knowledge_tags(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text)`).Error)
						require.NoError(t, a.db.Exec(`INSERT INTO knowledge_tags VALUES('auto',1,'kb')`).Error)
						if scenario == "auto_after" {
							require.NoError(t, b.CompleteGitPath(ctx, *c, "doc"))
						}
						if scenario == "mixed" {
							require.NoError(t, repo.SetKnowledgeTags(ctx, "doc", []string{"manual"}))
						}
						require.NoError(t, repo.AddKnowledgeTagRelations(ctx, 1, "kb", "doc", []string{"auto"}))
						switch scenario {
						case "auto_before":
							require.NoError(t, b.CompleteGitPath(ctx, *c, "doc"))
							return
						case "auto_after":
							next, task := publicationTask(t, a, "src", "a.md", 1)
							_, err = b.ClaimGitPath(ctx, next, task, "a.md")
							require.NoError(t, err)
							return
						case "auto_cleared":
							require.NoError(t, repo.SetKnowledgeTags(ctx, "doc", nil))
						case "auto_reselected":
							require.NoError(t, repo.SetKnowledgeTags(ctx, "doc", []string{"auto"}))
						}
					case "retired_tag":
						require.NoError(t, a.db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='doc'").Error)
						require.Error(t, NewKnowledgeRepository(b.db).SetKnowledgeTags(ctx, "doc", []string{"manual"}))
						return
					case "tag":
						require.NoError(t, NewKnowledgeRepository(a.db).SetKnowledgeTags(ctx, "doc", []string{"manual"}))
					case "moved":
						require.NoError(t, a.db.Exec("UPDATE knowledges SET folder_path='manual',updated_at=CURRENT_TIMESTAMP").Error)
					case "renamed":
						require.NoError(t, a.db.Exec("UPDATE knowledges SET title='manual'").Error)
					case "custom_metadata":
						require.NoError(t, a.db.Exec(`UPDATE knowledges SET custom_metadata='{"key":"manual"}'`).Error)
					case "demoted":
						require.NoError(t, NewTenantMemberRepository(a.db).UpdateRole(ctx, "user", 1, types.TenantRoleViewer))
					case "config":
						require.NoError(t, a.db.Exec(`UPDATE data_sources SET config=replace(config,'gitea','gitlab')`).Error)
					case "edited_at_completion":
						require.NoError(t, a.db.Exec(`UPDATE chunks SET content_revision=1 WHERE id='c'`).Error)
					case "manual_delete", "manual_clear", "manual_question", "auto_cleanup", "retired_chunk":
						require.NoError(t, b.CompleteGitPath(ctx, *c, "doc"))
						next, task := publicationTask(t, a, "src", "a.md", 1)
						repo := NewChunkRepository(a.db)
						manual := WithManualChunkEdit(ctx, &types.Knowledge{ID: "doc", KnowledgeBaseID: "kb", Channel: types.ConnectorTypeGitRepo})
						switch scenario {
						case "retired_chunk":
							require.NoError(t, a.db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='doc'").Error)
							require.Error(t, repo.DeleteChunk(manual, 1, "c"))
							_, err = repo.GetChunkByID(ctx, 1, "c")
							require.NoError(t, err)
							return
						case "auto_cleanup":
							require.NoError(t, repo.DeleteChunk(ctx, 1, "c"))
							_, err = b.ClaimGitPath(ctx, next, task, "a.md")
							require.NoError(t, err)
							return
						case "manual_clear":
							require.NoError(t, repo.DeleteChunksByKnowledgeID(manual, 1, "doc"))
							require.NoError(t, repo.DeleteChunksByKnowledgeID(manual, 1, "doc"))
							require.ErrorIs(t, repo.DeleteChunk(manual, 1, "c"), ErrChunkNotFound)
						case "manual_delete":
							require.NoError(t, repo.DeleteChunk(manual, 1, "c"))
						case "manual_question":
							require.NoError(t, a.db.Exec("ALTER TABLE chunks ADD COLUMN metadata text").Error)
							require.NoError(t, a.db.Exec("ALTER TABLE chunks ADD COLUMN updated_at timestamp").Error)
							require.NoError(t, repo.UpdateChunk(manual, &types.Chunk{ID: "c", TenantID: 1, KnowledgeID: "doc", KnowledgeBaseID: "kb", Metadata: types.JSON(`{}`)}))
						}
						_, err = b.ClaimGitPath(ctx, next, task, "a.md")
						var conflict *types.GitConflictError
						require.ErrorAs(t, err, &conflict)
						require.Equal(t, "manually_modified", conflict.Reason)
						return
					case "chunk", "tag_after":
						require.NoError(t, b.CompleteGitPath(ctx, *c, "doc"))
						next, task := publicationTask(t, a, "src", "a.md", 1)
						if scenario == "tag_after" {
							require.NoError(t, NewKnowledgeRepository(a.db).SetKnowledgeTags(ctx, "doc", []string{"manual"}))
						} else {
							require.NoError(t, a.db.Exec(`UPDATE chunks SET content_revision=1 WHERE id='c'`).Error)
						}
						_, err = b.ClaimGitPath(ctx, next, task, "a.md")
						var conflict *types.GitConflictError
						require.ErrorAs(t, err, &conflict)
						require.Equal(t, "manually_modified", conflict.Reason)
						return
					}
					require.Error(t, b.CompleteGitPath(ctx, *c, "doc"))
					rows, err := a.ReadGitBindings(ctx, 1, "kb", "src")
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Empty(t, rows[0].KnowledgeID)
					require.Equal(t, c.IntentID, rows[0].IntentID)
				})
			}
		})
	}
}

func TestGitUnlinkTransaction(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, b := previewDatabase(t, backend)
			ctx := types.WithCaller(t.Context(), types.Caller{TenantID: 1, UserID: "user", Role: types.TenantRoleAdmin})
			ds, err := a.FindByID(ctx, "src")
			require.NoError(t, err)
			var repo interfaces.GitUnlinkRepository = b
			calls := 0
			cleanup := func() error { calls++; return os.ErrPermission }
			stale := *ds
			stale.Config = types.JSON(`{}`)
			require.Error(t, repo.DeleteGitSource(ctx, &stale, cleanup))
			require.Zero(t, calls)
			require.NoError(t, NewTenantMemberRepository(a.db).UpdateRole(ctx, "user", 1, types.TenantRoleViewer))
			require.Error(t, repo.DeleteGitSource(ctx, ds, cleanup))
			require.Zero(t, calls)
			require.NoError(t, NewTenantMemberRepository(a.db).UpdateRole(ctx, "user", 1, types.TenantRoleAdmin))
			p, id := publicationTask(t, a, "src", "a.md", 1)
			c, err := a.ClaimGitPath(ctx, p, id, "a.md")
			require.NoError(t, err)
			require.ErrorIs(t, repo.DeleteGitSource(ctx, ds, cleanup), types.ErrGitSourceOccupied)
			require.Zero(t, calls)
			require.NoError(t, a.AbortGitPath(ctx, *c))
			require.ErrorIs(t, repo.DeleteGitSource(ctx, ds, cleanup), os.ErrPermission)
			require.Equal(t, 1, calls)
			_, err = a.FindByID(ctx, "src")
			require.NoError(t, err)
			require.NoError(t, repo.DeleteGitSource(ctx, ds, func() error { calls++; return nil }))
			require.Equal(t, 2, calls)
			_, err = a.FindByID(ctx, "src")
			require.Error(t, err)
		})
	}
}

func TestGitLegacyPendingCannotPublish(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, _ := previewDatabase(t, backend)
			p, id := publicationTask(t, a, "src", "a.md", 1)
			require.NoError(t, a.db.Exec("UPDATE git_preview_tasks SET status='pending' WHERE id=?", id).Error)
			_, err := a.ClaimGitPath(t.Context(), p, id, "a.md")
			require.Error(t, err)
		})
	}
}

func readyGit(t *testing.T, r *DataSourceRepository, c types.GitClaim, id string) {
	t.Helper()
	db := r.db
	if !db.Migrator().HasTable("knowledge_processing_spans") {
		for _, stmt := range []string{"CREATE TABLE knowledge_tag_relations(knowledge_id text, tag_id text, created_at timestamp, PRIMARY KEY(knowledge_id,tag_id))", "ALTER TABLE knowledges ADD COLUMN folder_path text DEFAULT ''", "ALTER TABLE knowledges ADD COLUMN title text DEFAULT 'a.md'", "ALTER TABLE knowledges ADD COLUMN custom_metadata text DEFAULT '{}'", "CREATE TABLE knowledge_processing_spans(id integer,knowledge_id text,attempt integer,kind text,name text,status text)"} {
			require.NoError(t, db.Exec(stmt).Error)
		}
	}
	var pub gitPublication
	require.NoError(t, db.Where("intent_id=?", c.IntentID).Take(&pub).Error)
	url := pub.RepoURL + "/src/commit/" + pub.IntentSHA + "/" + pub.Path
	metadata, err := json.Marshal(map[string]string{"datasource_id": c.DataSourceID, "external_id": c.ExternalID, "repo_url": pub.RepoURL, "branch": pub.Branch, "path": pub.Path, "published_sha": pub.IntentSHA, "blob_id": pub.IntentBlob, "source_url": url})
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE knowledges SET metadata=? WHERE id=?", string(metadata), id).Error)
	require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES(?,1,'kb',?,0)", uuid.NewString(), id).Error)
	require.NoError(t, db.Exec("INSERT INTO knowledge_processing_spans VALUES(1,?,1,'root','knowledge_processing','done'),(2,?,1,'stage','embedding','done')", id, id).Error)
	require.NoError(t, db.Model(&types.GitPublishResult{}).Where("task_id=? AND ordinal=0", pub.TaskID).Updates(&types.GitPublishResult{TaskID: pub.TaskID, Status: "processing", KnowledgeID: id, PreviousID: c.KnowledgeID, IntentID: c.IntentID, ExternalID: c.ExternalID, Attempt: 1, SourceURL: url}).Error)
}

func TestGitPublicationLateAttempt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, _ := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 1)
			c, err := a.ClaimGitPath(ctx, p, id, "a.md")
			require.NoError(t, err)
			require.NoError(t, a.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel) VALUES('doc',1,'kb','a.md',?,'git_repo')`, p.Changes[0].FileHash).Error)
			readyGit(t, a, *c, "doc")
			for _, stmt := range []string{"UPDATE knowledges SET parse_status='processing'", "UPDATE knowledges SET parse_status='failed'", "UPDATE knowledges SET parse_status='completed',pending_subtasks_count=1", "UPDATE chunks SET index_status='failed'", "UPDATE knowledges SET pending_subtasks_count=0", "UPDATE knowledge_processing_spans SET status='failed' WHERE kind='stage'", "UPDATE chunks SET index_status='ready'", "INSERT INTO knowledge_processing_spans VALUES(3,'doc',2,'root','knowledge_processing','done')", "UPDATE knowledge_processing_spans SET status='done'"} {
				require.NoError(t, a.db.Exec(stmt).Error)
				tx := a.db.Begin()
				require.NoError(t, tx.Error)
				isolated := &DataSourceRepository{db: tx}
				err := isolated.CompleteGitPath(ctx, *c, "doc")
				require.NoError(t, tx.Rollback().Error)
				require.Error(t, err, stmt)
			}
			rows, err := a.ReadGitBindings(ctx, 1, "kb", "src")
			require.NoError(t, err)
			require.Empty(t, rows[0].KnowledgeID)
			require.Equal(t, c.IntentID, rows[0].IntentID)
		})
	}
}

func TestGitTaskLegacySummary(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			a, _ := previewDatabase(t, backend)
			ctx := t.Context()
			p, id := publicationTask(t, a, "src", "a.md", 0)
			require.NoError(t, a.db.Exec(`UPDATE git_preview_tasks SET commit_sha='',change_count=0 WHERE id=?`, id).Error)
			task, err := a.LoadGitTask(ctx, p)
			require.NoError(t, err)
			require.Equal(t, p.SHA, task.CommitSHA)
			require.Equal(t, 1, task.ChangeCount)
			require.Equal(t, "pending", task.Status)
			_, _, err = a.StartGitTask(ctx, id, "queued", 0)
			require.Error(t, err)
			require.NoError(t, a.db.Exec(`UPDATE git_preview_tasks SET status='queued' WHERE id=?`, id).Error)
			_, _, err = a.StartGitTask(ctx, id, "queued", 0)
			require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
		})
	}
}

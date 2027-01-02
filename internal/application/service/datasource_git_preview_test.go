package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

const previewBlob = "1234567890123456789012345678901234567890"

func published(path string) types.GitBinding {
	return types.GitBinding{Path: path, BlobID: previewBlob, ProcessingVersion: types.GitProcessingVersion, Owned: true, Version: 7}
}

func TestGitPreviewDiff(t *testing.T) {
	old := []types.GitBinding{published("b.md"), published("c.md"), published("d.md"), published("e.md"), published("f.md")}
	old[3].ManuallyModified = true
	entries := []gitrepo.Entry{{Path: "f.md", Reason: "binary"}, {Path: "a.md", BlobID: previewBlob}, {Path: "b.md", BlobID: strings.Repeat("a", 40)}, {Path: "c.md", BlobID: previewBlob}, {Path: "e.md", BlobID: previewBlob}}
	changes := BuildDiff(entries, old)
	require.Len(t, changes, 6)
	counts := map[string]int{}
	for i, kind := range []string{"added", "updated", "unchanged", "pending_disable", "conflict", "skipped"} {
		require.Equal(t, string(rune('a'+i))+".md", changes[i].Path)
		require.Equal(t, kind, changes[i].Kind)
		counts[changes[i].Kind]++
		require.Equal(t, 1, counts[kind])
	}
	require.Equal(t, "binary", changes[5].Reason)
	old[1].ProcessingVersion = "old"
	old[0].Owned = false
	require.Equal(t, "updated", BuildDiff(entries, old)[2].Kind)
	require.Equal(t, "conflict", BuildDiff(entries, old)[1].Kind)
	require.Empty(t, BuildDiff(nil, old[:1]))
	require.Equal(t, "conflict", BuildDiff(nil, old[3:4])[0].Kind)
}

type previewRepo struct {
	interfaces.DataSourceRepository
	interfaces.GitPreviewRepository
	source *types.DataSource
	rows   []types.GitBinding
	err    error
}

func (r *previewRepo) ReadGitBindings(ctx context.Context, tenant uint64, kb, source string) ([]types.GitBinding, error) {
	if tenant != r.source.TenantID || kb != r.source.KnowledgeBaseID || source != r.source.ID {
		return nil, errors.New("wrong scope")
	}
	return r.rows, r.err
}

type previewCache struct {
	GitSnapshotCache
	scan        func(*gitrepo.Rules) gitrepo.ManifestResult
	entries     []gitrepo.Entry
	directories map[string]bool
	wait        func()
	after       func()
	head        string
	token       string
	err         error
}

func (c *previewCache) ResolveHead(context.Context, *types.DataSourceConfig) (string, error) {
	if c.head != "" {
		return c.head, nil
	}
	return previewBlob, nil
}

func (c *previewCache) ReadManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64) (gitrepo.ManifestResult, error) {
	if c.wait != nil {
		c.wait()
	}
	cfg, err := load(ctx)
	if err != nil {
		return gitrepo.ManifestResult{}, err
	}
	c.token, _ = cfg.Credentials["access_token"].(string)
	if c.scan != nil {
		return c.scan(rules), c.err
	}
	m := gitrepo.ManifestResult{SHA: previewBlob}
	if c.entries != nil {
		m.Entries = c.entries
		return m, c.err
	}
	for _, p := range []string{"a.md", "c.md"} {
		if c.directories[p] {
			if rules.PublishedPaths[p] && rules.Match(p) {
				m.Entries = append(m.Entries, gitrepo.Entry{Path: p, Reason: "directory"})
			}
			continue
		}
		if rules.Match(p) {
			m.Entries = append(m.Entries, gitrepo.Entry{Path: p, BlobID: previewBlob})
		}
	}
	if !rules.Match("a.md") {
		m.Unmatched.Include = []string{"gone.md"}
	}
	return m, c.err
}

func installGitPreviewTables(t *testing.T, f *sqliteDataSourceDeleteFixture) {
	t.Helper()
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)
}

func TestGitPreviewReadOnly(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	f.ds.LastSyncCursor = types.JSON(`{"offset":5}`)
	require.NoError(t, f.dsRepo.Update(ctx, f.ds))
	r := &previewRepo{DataSourceRepository: f.dsRepo, GitPreviewRepository: f.dsRepo.(interfaces.GitPreviewRepository), source: f.ds, rows: []types.GitBinding{published("b.md"), published("c.md")}}
	s.dsRepo = r
	s.gitCache = &previewCache{}
	docs := gitDocuments{docs: []*types.Knowledge{{ID: "doc", Title: "old", KnowledgeBaseID: f.ds.KnowledgeBaseID}}}
	s.knowledgeService = docs
	snapshot := func() string {
		ds, err := f.dsRepo.FindByID(ctx, f.ds.ID)
		require.NoError(t, err)
		require.JSONEq(t, `{"offset":5}`, string(ds.LastSyncCursor))
		documents, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(ctx, ds.KnowledgeBaseID)
		require.NoError(t, err)
		b, err := json.Marshal([]any{ds, documents, r.rows})
		require.NoError(t, err)
		return string(b)
	}
	before := snapshot()
	p, err := s.computeGitPreview(ctx, f.ds.ID, []string{"**/*.md", "**/*.md"}, nil)
	require.NoError(t, err)
	require.True(t, p.Confirmable)
	require.Equal(t, previewBlob, p.SHA)
	require.Equal(t, 1, p.Counts["unchanged"])
	require.Equal(t, 1, p.Counts["pending_disable"])
	require.Equal(t, 1, p.Counts["added"])
	require.Equal(t, []string{"**/*.md"}, p.Include)
	require.Equal(t, p.Changes[:2], p.Page(1, 2))
	require.Equal(t, "b.md", p.Page(1, 2)[1].Path)
	require.Equal(t, "c.md", p.Page(2, 2)[0].Path)
	require.Empty(t, p.Page(int(^uint(0)>>1), 100))
	zero, err := s.computeGitPreview(ctx, f.ds.ID, []string{"gone.md"}, nil)
	require.NoError(t, err)
	require.False(t, zero.Confirmable)
	require.True(t, zero.ZeroMatches)
	require.False(t, zero.CanDisable())
	require.Equal(t, []string{"gone.md"}, zero.UnmatchedInclude)
	require.Equal(t, before, snapshot())
	r.rows[0], r.rows[1] = r.rows[1], r.rows[0]
	same, err := s.computeGitPreview(ctx, f.ds.ID, []string{"**/*.md"}, nil)
	require.NoError(t, err)
	require.Equal(t, p.BindingVersion, same.BindingVersion)
	require.Equal(t, p.RulesDigest, same.RulesDigest)
	r.rows[0].Version++
	changed, err := s.computeGitPreview(ctx, f.ds.ID, []string{"**/*.md"}, nil)
	require.NoError(t, err)
	require.NotEqual(t, p.BindingVersion, changed.BindingVersion)
	other := types.WithCaller(t.Context(), types.Caller{TenantID: 2, UserID: "u", Role: types.TenantRoleAdmin})
	_, err = s.computeGitPreview(other, f.ds.ID, []string{"**"}, nil)
	require.Error(t, err)
}

func TestGitPreviewRejectsIncomplete(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	c := new(previewCache)
	s.gitCache = c
	run := func() (*types.GitPreview, error) { return s.computeGitPreview(ctx, f.ds.ID, []string{"**"}, nil) }
	reject := func() {
		t.Helper()
		p, err := run()
		require.Error(t, err)
		require.Nil(t, p)
	}
	reject()
	installGitPreviewTables(t, f)
	r := &previewRepo{DataSourceRepository: f.dsRepo, GitPreviewRepository: f.dsRepo.(interfaces.GitPreviewRepository), source: f.ds}
	s.dsRepo = r
	reject()
	r.rows = []types.GitBinding{}
	r.err = context.Canceled
	reject()
	r.err = nil
	p, err := run()
	require.NoError(t, err)
	require.Equal(t, 2, p.Counts["added"])
	c.entries = []gitrepo.Entry{{Path: "a.md", Reason: "invalid_utf8", BlobID: previewBlob}}
	p, err = run()
	require.NoError(t, err)
	require.False(t, p.Confirmable)
	require.Equal(t, 1, p.Counts["skipped"])
	c.entries = []gitrepo.Entry{{Path: "bad\xff.md", BlobID: previewBlob}}
	reject()
	c.entries = nil
	r.rows = []types.GitBinding{published("bad\xff.md")}
	reject()
	r.rows = []types.GitBinding{published("a.md"), published("a.md")}
	reject()
	r.rows = []types.GitBinding{published("d.md")}
	c.err = context.DeadlineExceeded
	reject()
	c.err = nil
	r.rows = []types.GitBinding{published("C:/out.md")}
	reject()
	r.rows = []types.GitBinding{published("a.md")}
	r.rows[0].Version = 0
	reject()
	r.rows = []types.GitBinding{}
	_, err = s.computeGitPreview(ctx, f.ds.ID, []string{"**"}, strings.Split(strings.Repeat("a,", 127)+"a", ","))
	require.Error(t, err)
	for _, rule := range []string{"../bad", strings.Repeat("x", 1025), strings.Repeat("**/", 129) + "a"} {
		_, err = s.computeGitPreview(ctx, f.ds.ID, []string{rule}, nil)
		require.Error(t, err)
	}
}

func TestGitPreviewReauthorize(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "01234567890123456789012345678901")
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	s.dsRepo = &previewRepo{DataSourceRepository: f.dsRepo, GitPreviewRepository: f.dsRepo.(interfaces.GitPreviewRepository), source: f.ds, rows: []types.GitBinding{}}
	c := &previewCache{wait: func() {
		_, err := s.UpdateDataSourceCredentials(ctx, f.ds.ID, map[string]any{"access_token": "synthetic-new", "read_only_confirmed": true})
		require.NoError(t, err)
	}}
	s.gitCache = c
	p, err := s.computeGitPreview(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, "synthetic-new", c.token)
	data, err := json.Marshal(p)
	require.NoError(t, err)
	require.NotContains(t, string(data), c.token)
	c.wait = func() { require.NoError(t, f.db.Model(f.ds).Update("knowledge_base_id", "other").Error) }
	_, err = s.computeGitPreview(ctx, f.ds.ID, []string{"**"}, nil)
	require.Error(t, err)
}

func TestGitPreviewConfirm(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	s.gitCache = &previewCache{}
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, p.ID)
	task, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	require.Equal(t, "pending", task.Status)
	again, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	require.Equal(t, task.ID, again.ID)
	_, err = s.ManualSync(ctx, f.ds.ID)
	require.ErrorIs(t, err, datasource.ErrGitPreviewRequired)
}

func (c *previewCache) WithManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64, use func(context.Context, gitrepo.ManifestResult) error) error {
	m, err := c.ReadManifest(ctx, tenant, source, load, rules, limit)
	if err != nil {
		return err
	}
	if c.after != nil {
		c.after()
	}
	if c.head != "" {
		m.SHA = c.head
	}
	return use(ctx, m)
}

func TestGitPreviewConfirmChanges(t *testing.T) {
	for _, scenario := range []string{"removal", "binding", "source", "config", "partial", "branch", "rules", "expired", "zero", "incomplete", "revoked", "duplicate", "bindings_unavailable", "owner"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx := memberPreviewFixture(t)
			id := f.ds.ID
			sql, err := gitTestMigrations(t)
			require.NoError(t, err)
			require.NoError(t, f.db.Exec(string(sql)).Error)
			c := &previewCache{}
			s.gitCache = c
			add := func(source, path, doc string) {
				require.NoError(t, f.db.Exec(`INSERT INTO git_bindings VALUES(1,?,?, 'https://git.example.org/team/demo.git','main',?,?,?,'markdown-v1',false,1)`, f.ds.KnowledgeBaseID, source, path, doc, previewBlob).Error)
			}
			add(id, "gone.md", "old")
			add("other", "c.md", "other-doc")
			include := []string{"**"}
			if scenario == "zero" {
				include = []string{"gone.md"}
			}
			p, err := s.PreviewGit(ctx, id, include, nil)
			require.NoError(t, err)
			require.Equal(t, 1, p.Counts[types.GitPendingDisable])
			if scenario != "zero" {
				require.Equal(t, 1, p.Counts[types.GitConflict])
			}
			switch scenario {
			case "removal":
				_, err = s.ConfirmGit(ctx, id, p.ID, false)
				require.ErrorIs(t, err, types.ErrGitRemovalRequired)
				task, err := s.ConfirmGit(ctx, id, p.ID, true)
				require.NoError(t, err)
				require.True(t, task.ConfirmRemoval)
				c.err = errors.New("unavailable")
				again, err := s.ConfirmGit(ctx, id, p.ID, false)
				require.NoError(t, err)
				require.Equal(t, task.ID, again.ID)
				return
			case "binding":
				c.after = func() { require.NoError(t, f.db.Exec(`UPDATE git_bindings SET version=2`).Error) }
			case "owner":
				c.after = func() {
					require.NoError(t, f.db.Exec(`UPDATE git_bindings SET knowledge_id='replaced' WHERE knowledge_id='old'`).Error)
				}
			case "duplicate":
				add(id, "gone.md", "duplicate")
			case "bindings_unavailable":
				require.NoError(t, f.db.Exec(`DROP TABLE git_bindings`).Error)
			case "source":
				c.after = func() { require.NoError(t, f.db.Model(f.ds).UpdateColumn("sync_deletions", true).Error) }
			case "config":
				require.NoError(t, f.db.Model(f.ds).UpdateColumn("updated_at", time.Now().UTC().Add(time.Minute)).Error)
			case "partial":
				c.entries = []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob}}
			case "branch":
				c.head = strings.Repeat("a", 40)
			case "rules":
				require.NoError(t, f.db.Exec(`UPDATE git_previews SET payload=replace(payload,'**','*.md')`).Error)
			case "expired":
				p.ID = "expired"
				p.ExpiresAt = time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
				require.NoError(t, f.dsRepo.(interfaces.GitPreviewRepository).SaveGitPreview(ctx, p))
			case "incomplete":
				c.err = errors.New("truncated")
			case "revoked":
				c.after = func() {
					s.kbService = &processSyncKBService{kb: &types.KnowledgeBase{ID: f.ds.KnowledgeBaseID, TenantID: 2}}
				}
			}
			task, err := s.ConfirmGit(ctx, id, p.ID, true)
			require.Error(t, err)
			switch scenario {
			case "duplicate":
				require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
			case "bindings_unavailable":
				require.Equal(t, errGitBindings, err)
			}
			require.Nil(t, task)
			var n int64
			require.NoError(t, f.db.Table("git_preview_tasks").Count(&n).Error)
			require.Zero(t, n)
		})
	}
}

func TestGitPreviewQueuedRetry(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	cache := &previewCache{}
	s.gitCache = cache
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	var first *types.GitPreviewTask
	cache.wait = func() {
		cache.wait = nil
		first, err = s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
		require.NoError(t, err)
		cache.err = errors.New("offline")
	}
	second, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
}

func memberPreviewFixture(t *testing.T) (*DataSourceService, *sqliteDataSourceDeleteFixture, context.Context) {
	t.Helper()
	s, f, _, ctx := gitFixture(t)
	require.NoError(t, f.db.Exec(`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,file_name text,file_hash text,channel text,metadata text,deleted_at timestamp,updated_at timestamp DEFAULT CURRENT_TIMESTAMP,parse_status text DEFAULT 'completed',pending_subtasks_count integer DEFAULT 0,enable_status text DEFAULT 'enabled')`).Error)
	require.NoError(t, f.db.Exec(`CREATE TABLE chunks(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,knowledge_id text,content_revision integer,deleted_at timestamp,index_status text DEFAULT 'ready',is_enabled boolean DEFAULT true)`).Error)
	require.NoError(t, f.db.AutoMigrate(&types.TenantMember{}))
	require.NoError(t, f.db.Exec(`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamp)`).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO knowledge_bases VALUES (?,1,NULL)`, f.ds.KnowledgeBaseID).Error)
	require.NoError(t, repository.NewTenantMemberRepository(f.db).Create(ctx, &types.TenantMember{TenantID: 1, UserID: "u", Role: types.TenantRoleAdmin}))
	require.NoError(t, f.db.Exec("CREATE TABLE users(id text PRIMARY KEY,is_active boolean,deleted_at timestamp)").Error)
	require.NoError(t, f.db.Exec("INSERT INTO users VALUES('u',true,NULL)").Error)
	return s, f, ctx
}

func TestGitPreviewMemberRevocation(t *testing.T) {
	for _, scenario := range []string{"waiting", "scanning", "lookup_failure", "suspended", "removed", "replay"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx := memberPreviewFixture(t)
			id := f.ds.ID
			sql, err := gitTestMigrations(t)
			require.NoError(t, err)
			require.NoError(t, f.db.Exec(string(sql)).Error)
			cache := &previewCache{}
			s.gitCache = cache
			p, err := s.PreviewGit(ctx, id, []string{"**"}, nil)
			require.NoError(t, err)
			members := repository.NewTenantMemberRepository(f.db)
			demote := func() { require.NoError(t, members.UpdateRole(ctx, "u", 1, types.TenantRoleViewer)) }
			scanned := false
			switch scenario {
			case "waiting":
				cache.wait = demote
				cache.after = func() { scanned = true }
			case "scanning":
				cache.after = demote
			case "lookup_failure":
				cache.after = func() { require.NoError(t, f.db.Exec(`DROP TABLE tenant_members`).Error) }
			case "suspended":
				cache.after = func() { require.NoError(t, f.db.Exec(`UPDATE tenant_members SET status='suspended'`).Error) }
			case "removed":
				cache.after = func() { require.NoError(t, members.SoftDelete(ctx, "u", 1)) }
			case "replay":
				_, err = s.ConfirmGit(ctx, id, p.ID, false)
				require.NoError(t, err)
				demote()
			}
			task, err := s.ConfirmGit(ctx, id, p.ID, false)
			require.Error(t, err)
			require.Nil(t, task)
			if scenario != "lookup_failure" {
				require.ErrorIs(t, err, datasource.ErrDataSourceNotFound)
			}
			require.False(t, scanned)
			require.Equal(t, types.TenantRoleAdmin, types.CallerFromContext(ctx).Role)
			_, err = s.GetGitPreview(ctx, id, p.ID)
			require.Error(t, err)
			if scenario == "replay" {
				return
			}
			var count int64
			require.NoError(t, f.db.Table("git_preview_tasks").Count(&count).Error)
			require.Zero(t, count)
			require.NoError(t, f.db.Table("git_previews").Where("id=? AND consumed_at IS NULL", p.ID).Count(&count).Error)
			require.EqualValues(t, 1, count)
		})
	}
}

func TestGitPreviewPublishedDirectory(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	other := published("c.md")
	other.Owned = false
	s.dsRepo = &previewRepo{DataSourceRepository: f.dsRepo, GitPreviewRepository: f.dsRepo.(interfaces.GitPreviewRepository), source: f.ds, rows: []types.GitBinding{published("a.md"), other}}
	s.gitCache = &previewCache{directories: map[string]bool{"a.md": true, "c.md": true}}
	p, err := s.computeGitPreview(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, []types.GitChange{{Path: "a.md", Kind: types.GitSkipped, Reason: "directory", BindingVersion: 7}}, p.Changes)
	require.True(t, p.ZeroMatches)
	require.False(t, p.Confirmable)
	p, err = s.computeGitPreview(ctx, f.ds.ID, []string{"**"}, []string{"a.md"})
	require.NoError(t, err)
	require.Equal(t, 1, p.Counts[types.GitPendingDisable])
}

func TestGitPreviewConfirmPublishedDirectory(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO git_bindings VALUES(1,?,?, 'https://git.example.org/team/demo.git','main','a.md','old',?,'markdown-v1',false,7)`, f.ds.KnowledgeBaseID, f.ds.ID, previewBlob).Error)
	s.gitCache = &previewCache{directories: map[string]bool{"a.md": true}}
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, p.Counts[types.GitSkipped])
	require.Equal(t, 1, p.Counts[types.GitAdded])
	require.Zero(t, p.Counts[types.GitPendingDisable])
	task, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	require.False(t, task.ConfirmRemoval)
	var retained int64
	require.NoError(t, f.db.Table("git_bindings").Where("knowledge_id='old' AND path='a.md' AND version=7").Count(&retained).Error)
	require.EqualValues(t, 1, retained)
}

func TestGitPreviewConfirmExcludedDirectory(t *testing.T) {
	for _, scenario := range []string{"retry", "binding_changed_while_waiting", "binding_changed_during_scan"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx := memberPreviewFixture(t)
			sql, err := gitTestMigrations(t)
			require.NoError(t, err)
			require.NoError(t, f.db.Exec(string(sql)).Error)
			require.NoError(t, f.db.Exec(`INSERT INTO git_bindings VALUES(1,?,?, 'https://git.example.org/team/demo.git','main','a.md','old',?,'markdown-v1',false,7)`, f.ds.KnowledgeBaseID, f.ds.ID, previewBlob).Error)
			cache := &previewCache{scan: func(rules *gitrepo.Rules) gitrepo.ManifestResult {
				// 两种清单均由 TestManifestExcludedDirectory 使用 Git 对象树验证。
				m := gitrepo.ManifestResult{SHA: previewBlob}
				if !rules.PublishedPaths["a.md"] {
					m.Unmatched.Exclude = []string{"a.md"}
				} else if rules.Match("a.md") {
					m.Entries = append(m.Entries, gitrepo.Entry{Path: "a.md", Reason: "directory"})
				}
				if rules.Match("b.md") {
					m.Entries = append(m.Entries, gitrepo.Entry{Path: "b.md", BlobID: previewBlob, Size: 4})
				}
				return m
			}}
			s.gitCache = cache
			p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, []string{"a.md"})
			require.NoError(t, err)
			require.Empty(t, p.UnmatchedExclude)
			require.Equal(t, []types.GitChange{
				{Path: "a.md", Kind: types.GitPendingDisable, Reason: "outside_selection", BindingVersion: 7},
				{Path: "b.md", Kind: types.GitAdded, BlobID: previewBlob, Size: 4},
			}, p.Changes)
			changeBinding := func() { require.NoError(t, f.db.Exec(`UPDATE git_bindings SET version=8 WHERE path='a.md'`).Error) }
			if scenario != "retry" {
				if scenario == "binding_changed_while_waiting" {
					cache.wait = changeBinding
					cache.after = func() { t.Fatal("stale binding reached manifest scan") }
				} else {
					cache.after = changeBinding
				}
				task, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, true)
				require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
				require.Nil(t, task)
				var count int64
				require.NoError(t, f.db.Table("git_preview_tasks").Count(&count).Error)
				require.Zero(t, count)
				return
			}
			task, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, true)
			require.NoError(t, err)
			require.True(t, task.ConfirmRemoval)
			changeBinding()
			cache.err = errors.New("offline")
			again, err := s.ConfirmGit(ctx, f.ds.ID, p.ID, true)
			require.NoError(t, err)
			require.Equal(t, task.ID, again.ID)
		})
	}
}

func TestGitPreviewManualCopy(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)

	require.NoError(t, f.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata,deleted_at) VALUES('manual',1,?,'a.md','hash','web','{}',NULL)`, f.ds.KnowledgeBaseID).Error)
	s.gitCache = &previewCache{}
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, "manual_name", p.Changes[0].Reason)
	p, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil, "a.md")
	require.NoError(t, err)
	require.True(t, p.Changes[0].CreateSeparate)
	require.Equal(t, types.GitAdded, p.Changes[0].Kind)
	_, err = s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	s.gitCache = &previewCache{entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: "hash"}}}
	p, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, "manual_copy", p.Changes[0].Reason)
	_, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil, "a.md")
	require.Error(t, err)
	require.NoError(t, f.db.Exec(`UPDATE knowledges SET channel='git_repo',metadata='{"datasource_id":"other","external_id":"other-repository"}'`).Error)
	p, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, types.GitAdded, p.Changes[0].Kind)
	require.NoError(t, f.db.Exec(`UPDATE knowledges SET channel='web',metadata='{}'`).Error)
	_, err = s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
}

func gitTestMigrations(t *testing.T) ([]byte, error) {
	t.Helper()
	a, e := os.ReadFile("../../../migrations/sqlite/000062_git_preview.up.sql")
	require.NoError(t, e)
	b, e := os.ReadFile("../../../migrations/sqlite/000063_git_publications.up.sql")
	require.NoError(t, e)
	c, e := os.ReadFile("../../../migrations/sqlite/000064_git_recovery.up.sql")
	require.NoError(t, e)
	d, e := os.ReadFile("../../../migrations/sqlite/000065_git_disable.up.sql")
	require.NoError(t, e)
	guard, e := os.ReadFile("../../../migrations/sqlite/000066_git_disable_approval.up.sql")
	require.NoError(t, e)
	history, e := os.ReadFile("../../../migrations/sqlite/000067_git_task_history.up.sql")
	return bytes.Join([][]byte{a, b, c, d, guard, history}, []byte("\n")), e
}

func TestGitPreviewPublicationIntent(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	s.knowledgeService = gitDocuments{}
	s.gitCache = &previewCache{entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: strings.Repeat("a", 32)}}}
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	s.taskEnqueuer = syncScheduleRecorder{make(chan *asynq.Task, 1)}
	task, err := s.PublishGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	p, _, err = s.dsRepo.(gitExecutorStore).StartGitTask(ctx, task.ID, "queued", 0)
	require.NoError(t, err)
	store := f.dsRepo.(interfaces.GitPublicationRepository)
	claim, err := store.ClaimGitPath(ctx, p, task.ID, "a.md")
	require.NoError(t, err)
	id, err := gitrepo.DocumentIdentity("gitea", "https://git.example.org:443/team/demo", "main", "a.md", p.SHA)
	require.NoError(t, err)
	require.Equal(t, id.ExternalID, claim.ExternalID)
	pending, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, "publication_in_progress", pending.Changes[0].Reason)
	s.gitCache = nil
	require.ErrorIs(t, s.DeleteDataSource(ctx, f.ds.ID), types.ErrGitSourceOccupied)
	require.NoError(t, store.AbortGitPath(ctx, *claim))
	require.NoError(t, s.DeleteDataSource(ctx, f.ds.ID))
}

func TestGitPreviewEditedChunk(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	s.gitCache = &previewCache{entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: strings.Repeat("a", 32)}}}
	id, err := gitrepo.DocumentIdentity("gitea", "https://git.example.org/team/demo", "main", "a.md", previewBlob)
	require.NoError(t, err)
	metadata, err := json.Marshal(map[string]string{"datasource_id": f.ds.ID, "external_id": id.ExternalID})
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(`INSERT INTO git_bindings VALUES(1,?,?, 'https://git.example.org/team/demo.git','main','a.md','doc',?,'markdown-v1',false,1)`, f.ds.KnowledgeBaseID, f.ds.ID, strings.Repeat("b", 40)).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata) VALUES('doc',1,?,'a.md','hash','git_repo',?)`, f.ds.KnowledgeBaseID, string(metadata)).Error)
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, types.GitConflict, p.Changes[0].Kind)
	require.Equal(t, "target_unverified", p.Changes[0].Reason)
	require.NoError(t, f.db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision,deleted_at) VALUES('c',1,?,'doc',1,NULL)`, f.ds.KnowledgeBaseID).Error)
	_, err = s.ConfirmGit(ctx, f.ds.ID, p.ID, false)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	p, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, types.GitConflict, p.Changes[0].Kind)
	require.Equal(t, "manually_modified", p.Changes[0].Reason)
}

func TestGitNativeIdentity(t *testing.T) {
	require.True(t, usesSourceIdentityDuplicateCheck(types.ConnectorTypeGitRepo))
}

func TestGitPreviewReconcile(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	id, err := gitrepo.DocumentIdentity("gitea", "https://git.example.org/team/demo", "main", "a.md", previewBlob)
	require.NoError(t, err)
	hash := strings.Repeat("a", 32)
	metadata, err := json.Marshal(map[string]string{"datasource_id": f.ds.ID, "external_id": id.ExternalID, "repo_url": id.RepoURL, "branch": "main", "path": "a.md", "blob_id": previewBlob, "published_sha": previewBlob, "source_url": id.SourceURL})
	require.NoError(t, err)
	kb := f.ds.KnowledgeBaseID
	exec := func(sql string, args ...any) { t.Helper(); require.NoError(t, f.db.Exec(sql, args...).Error) }
	exec(`INSERT INTO git_bindings VALUES(1,?,?, 'https://git.example.org/team/demo.git','main','a.md','doc',?,?,false,1)`, kb, f.ds.ID, previewBlob, types.GitProcessingVersion)
	exec(`INSERT INTO git_publications(tenant_id,knowledge_base_id,external_id,data_source_id,repo_url,branch,path,knowledge_id,target_version,source_url,file_hash,published_sha,task_id,intent_sha,intent_blob,intent_hash,binding_version) VALUES(1,?,?,?,?,'main','a.md','doc','2026-01-01T00:00:00Z',?,?,?,'task','','','',0)`, kb, id.ExternalID, f.ds.ID, id.RepoURL, id.SourceURL, hash, previewBlob)
	exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata,updated_at) VALUES('doc',1,?,'a.md',?,'git_repo',?,'2026-01-01 00:00:00')`, kb, hash, string(metadata))
	exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('c',1,?,'doc',0)`, kb)
	head := previewBlob
	cache := &previewCache{scan: func(rules *gitrepo.Rules) gitrepo.ManifestResult {
		m := gitrepo.ManifestResult{SHA: head, Entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: hash}}}
		if rules.Match("b.md") {
			m.Entries = append(m.Entries, gitrepo.Entry{Path: "b.md", BlobID: previewBlob, FileHash: hash})
		}
		return m
	}}
	s.gitCache = cache
	preview := func(rule string) *types.GitPreview {
		t.Helper()
		p, err := s.PreviewGit(ctx, f.ds.ID, []string{rule}, nil)
		require.NoError(t, err)
		return p
	}
	exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,channel,metadata) VALUES('other',1,?,'other.md','web','{"path":["other"]}')`, kb)
	scan := cache.scan
	cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult { return gitrepo.ManifestResult{SHA: head} }
	removed := preview("gone.md")
	require.False(t, removed.Confirmable)
	require.True(t, removed.CanDisable())
	loaded, err := s.GetGitPreview(ctx, f.ds.ID, removed.ID)
	require.NoError(t, err)
	require.True(t, loaded.CanDisable())
	exec(`UPDATE chunks SET index_status='failed'`)
	require.False(t, preview("gone.md").CanDisable())
	exec(`UPDATE chunks SET index_status='ready'`)
	cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
		return gitrepo.ManifestResult{SHA: head, Entries: []gitrepo.Entry{{Path: "renamed.md", BlobID: previewBlob, FileHash: hash}}}
	}
	renamed := preview("**")
	require.Equal(t, 1, renamed.Counts[types.GitAdded])
	require.Equal(t, 1, renamed.Counts[types.GitPendingDisable])
	require.False(t, renamed.CanDisable())
	require.True(t, renamed.Confirmable)
	_, err = s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
	require.NoError(t, err)
	auto, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	require.False(t, auto.ConfirmRemoval)
	view, err := s.GetGitTask(ctx, f.ds.ID, auto.PreviewID, 1, 20)
	require.NoError(t, err)
	require.Equal(t, "skipped", view.Results[0].Status)
	require.Equal(t, "queued", view.Results[1].Status)
	renamed = preview("**")
	_, err = s.ConfirmGit(ctx, f.ds.ID, renamed.ID, true)
	require.NoError(t, err)
	consumed, err := s.GetGitPreview(ctx, f.ds.ID, renamed.ID)
	require.NoError(t, err)
	require.Zero(t, consumed.DisableVersion)
	require.False(t, consumed.CanDisable())
	var enabled string
	require.NoError(t, f.db.Raw(`SELECT enable_status FROM knowledges WHERE id='doc'`).Scan(&enabled).Error)
	require.Equal(t, "enabled", enabled)
	cache.scan = scan
	first := preview("a.md")
	require.Equal(t, types.GitUnchanged, first.Changes[0].Kind)
	expanded := preview("**")
	require.Equal(t, first.SHA, expanded.SHA)
	require.Equal(t, types.GitUnchanged, expanded.Changes[0].Kind)
	require.Equal(t, types.GitAdded, expanded.Changes[1].Kind)
	head = strings.Repeat("b", 40)
	unrelated := preview("a.md")
	require.NotEqual(t, first.SHA, unrelated.SHA)
	require.Equal(t, types.GitUnchanged, unrelated.Changes[0].Kind)
	exec(`UPDATE git_bindings SET processing_version='old'`)
	require.Equal(t, "processing_changed", preview("a.md").Changes[0].Reason)
	exec(`UPDATE git_bindings SET processing_version=?`, types.GitProcessingVersion)
	exec(`UPDATE git_publications SET file_hash=?`, strings.Repeat("b", 32))
	exec(`UPDATE knowledges SET file_hash=? WHERE id='doc'`, strings.Repeat("b", 32))
	require.Equal(t, "target_unverified", preview("a.md").Changes[0].Reason)
	exec(`UPDATE git_publications SET file_hash=?`, hash)
	exec(`UPDATE knowledges SET file_hash=? WHERE id='doc'`, hash)
	exec(`UPDATE chunks SET index_status='failed'`)
	_, err = s.ConfirmGit(ctx, f.ds.ID, unrelated.ID, false)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	check := func(reason string) {
		t.Helper()
		c := preview("a.md").Changes[0]
		require.Equal(t, types.GitConflict, c.Kind)
		require.Equal(t, reason, c.Reason)
	}
	check("target_unhealthy")
	exec(`UPDATE chunks SET index_status='ready',is_enabled=false`)
	check("target_unhealthy")
	exec(`UPDATE chunks SET is_enabled=true`)
	exec(`UPDATE knowledges SET parse_status='failed'`)
	check("target_unhealthy")
	exec(`UPDATE knowledges SET parse_status='completed',enable_status='disabled'`)
	check("target_unhealthy")
	exec(`UPDATE knowledges SET enable_status='enabled'`)
	exec(`DELETE FROM chunks`)
	check("target_unhealthy")
	exec(`UPDATE knowledges SET file_hash='edited'`)
	check("manually_modified")
	exec(`DELETE FROM knowledges`)
	check("target_missing")
	exec(`DELETE FROM git_publications`)
	check("target_unverified")
	cache.err = errors.New("offline")
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.ErrorIs(t, err, cache.err)
	require.Nil(t, p)
}

func TestGitScopeExpansionAtSameCommit(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	s.gitCache = &previewCache{}
	q := make(chan *asynq.Task, 2)
	s.taskEnqueuer = syncScheduleRecorder{q}
	settings := types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"a.md"}}}
	_, err := s.ConfigureGitSync(ctx, f.ds.ID, settings)
	require.NoError(t, err)
	prior, err := s.SyncGitNow(ctx, f.ds.ID)
	require.NoError(t, err)
	stale := <-q
	settings.Policy.Include = []string{"**"}
	settings.Policy.Exclude = []string{"a.md"}
	settings.Name = "updated source"
	p, err := s.PreviewGitSettings(ctx, f.ds.ID, settings)
	require.NoError(t, err)
	require.Equal(t, 1, p.Counts[types.GitAdded])
	require.Equal(t, "c.md", p.Changes[0].Path)
	settings.PreviewID = p.ID
	_, err = s.ConfigureGitSync(ctx, f.ds.ID, settings)
	require.NoError(t, err)
	require.Empty(t, q)
	require.NoError(t, s.ProcessGitPublication(t.Context(), stale))
	s.tenantRepo = &processSyncTenantRepo{tenant: &types.Tenant{ID: 1}}
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
	require.Len(t, q, 1)
	task, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
	require.NoError(t, err)
	require.Equal(t, previewBlob, task.SHA)
	require.Len(t, task.Results, 1)
	require.Equal(t, "c.md", task.Results[0].Path)
	saved, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.Equal(t, settings.Name, saved.Name)
	stopped, err := s.GetGitTask(ctx, f.ds.ID, prior.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, "failed", stopped.Status)
	require.Empty(t, stopped.Results[0].KnowledgeID)
}

func TestGitReconcileHistory(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	_, err := s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
	require.NoError(t, err)
	a, b, c, d := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	for _, step := range []struct {
		head, parent, rewritten string
		root                    bool
	}{
		{a, "", "", true}, {b, a, "", false}, {c, b, "", false}, {a, "", c, true}, {b, a, "", false}, {d, a, b, false}, {a, "", d, false}, {c, "", "", false},
		{strings.Repeat("1", 40), strings.Repeat("f", 40), "", false}, {strings.Repeat("2", 40), strings.Repeat("f", 40), strings.Repeat("1", 40), false},
	} {
		s.gitCache = &previewCache{head: step.head, scan: func(*gitrepo.Rules) gitrepo.ManifestResult {
			m := gitrepo.ManifestResult{SHA: step.head, RootCommit: step.root, Entries: []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: strings.Repeat("a", 32)}}}
			if step.parent != "" {
				m.Parents = []string{step.parent}
			}
			return m
		}}
		task, err := s.SyncGitNow(ctx, f.ds.ID)
		require.NoError(t, err)
		p, err := s.GetGitPreview(ctx, f.ds.ID, task.PreviewID)
		require.NoError(t, err)
		require.Equal(t, step.rewritten, p.RewrittenFrom, step.head)
		require.NoError(t, s.dsRepo.(gitExecutorStore).FinishGitTask(ctx, task.ID, "queued", "completed", "", task.Generation))
	}
}

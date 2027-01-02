package service

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGitReconcileRetrieval(t *testing.T) {
	h := newReparseE2EHarness(t)
	db := h.db
	require.NoError(t, db.AutoMigrate(&types.DataSource{}, &types.TenantMember{}, &types.KnowledgeTag{}, &types.KnowledgeTagRelation{}))
	require.NoError(t, db.Exec("CREATE TABLE users(id text PRIMARY KEY,is_active boolean,deleted_at timestamp);INSERT INTO users VALUES('u',true,NULL)").Error)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
	migration, err := os.ReadFile("../../../migrations/sqlite/000065_git_disable.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(migration)).Error)
	ctx := types.WithCaller(h.writeCtx(), types.Caller{TenantID: h.tenant.ID, UserID: "u", Role: types.TenantRoleAdmin})
	require.NoError(t, repository.NewTenantMemberRepository(db).Create(ctx, &types.TenantMember{TenantID: h.tenant.ID, UserID: "u", Role: types.TenantRoleAdmin}))
	ds := &types.DataSource{ID: "source", Name: "docs", Type: types.ConnectorTypeGitRepo, Status: types.DataSourceStatusActive, TenantID: h.tenant.ID, KnowledgeBaseID: h.kb.ID, Config: types.JSON(`{"type":"git_repo","settings":{"provider":"gitea","repo_url":"https://git.example.org/team/demo.git","branch":"main","snapshot_authorized":true}}`)}
	cache := &confirmedCache{previewCache: &previewCache{}, body: "Atlas retrieval marker"}
	cache.entries = []gitrepo.Entry{{Path: "atlas.md", BlobID: previewBlob, Size: int64(len(cache.body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))}}
	s := DataSourceService{dsRepo: repository.NewDataSourceRepository(db), taskEnqueuer: h.queue, tenantRepo: h.svc.tenantRepo, kbService: h.svc.kbService, knowledgeService: h.svc, gitCache: cache}
	require.NoError(t, s.dsRepo.Create(ctx, ds))
	_, err = s.ConfigureGitSync(ctx, ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
	require.NoError(t, err)
	process := func() {
		t.Helper()
		jobs := h.queue.takeTasks(types.TypeGitPublication)
		require.Len(t, jobs, 1)
		require.NoError(t, s.ProcessGitPublication(t.Context(), jobs[0]))
	}
	task, err := s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	finish := func(task *types.GitPreviewTask) string {
		t.Helper()
		docs := h.queue.takeTasks(types.TypeDocumentProcess)
		require.Len(t, docs, 1)
		require.NoError(t, h.svc.ProcessDocument(t.Context(), docs[0]))
		posts := h.queue.takeTasks(types.TypeKnowledgePostProcess)
		require.Len(t, posts, 1)
		var post types.KnowledgePostProcessPayload
		require.NoError(t, json.Unmarshal(posts[0].Payload(), &post))
		h.searchSvc.repo = repository.NewKnowledgeBaseRepository(db)
		handler := NewKnowledgePostProcessService(h.svc.repo, h.searchSvc, h.svc.chunkService, h.svc.chunkRepo, h.queue, repository.NewTaskPendingOpsRepository(db), nil, h.svc.spanTracker)
		require.NoError(t, handler.Handle(ctx, posts[0]))
		_, promoted, err := h.svc.repo.FinalizeSubtask(ctx, post.KnowledgeID, post.Attempt)
		require.NoError(t, err)
		require.True(t, promoted)
		process()
		view, err := s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
		require.NoError(t, err)
		require.Equal(t, "completed", view.Status, "%+v", view.Results)
		require.Equal(t, task.CommitSHA, view.Results[0].PublishedSHA)
		return post.KnowledgeID
	}
	first := finish(task)
	gallery := chunkService{knowledgeRepo: h.svc.repo, chunkRepository: &pageRowsRepository{rows: []types.ImageAssetRow{{KnowledgeID: first, ChunkID: "ocr"}}}}
	images, err := gallery.ListImagesByKnowledgeBaseID(h.writeCtx(), h.kb.ID, &types.Pagination{}, nil)
	require.NoError(t, err)
	require.True(t, images.Data.([]types.ImageAsset)[0].BodyReadOnly)
	hits := h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body)
	require.Len(t, hits, 1)
	require.Equal(t, first, hits[0].KnowledgeID)
	require.Contains(t, hits[0].Content, cache.body)
	h.svc.tagRepo = repository.NewKnowledgeTagRepository(db)
	require.NoError(t, db.Create(&types.KnowledgeTag{ID: "manual", Name: "label", TenantID: h.tenant.ID, KnowledgeBaseID: h.kb.ID}).Error)
	require.NoError(t, h.svc.SetKnowledgeTags(h.writeCtx(), first, []string{"manual"}))
	for _, sha := range []string{previewBlob, strings.Repeat("e", 40)} {
		cache.head = sha
		cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
			return gitrepo.ManifestResult{SHA: sha, Entries: cache.entries}
		}
		_, task, err = s.ReconcileGit(ctx, ds.ID)
		require.NoError(t, err)
		process()
		view, err := s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
		require.NoError(t, err)
		require.Equal(t, types.GitUnchanged, view.Results[0].Kind)
		require.Empty(t, h.queue.takeTasks(types.TypeDocumentProcess))
		require.Equal(t, 1, cache.reads)
		again := h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body)
		require.Len(t, again, 1)
		require.Equal(t, hits[0].ID, again[0].ID)
		require.Equal(t, first, again[0].KnowledgeID)
	}

	cache.body = "Atlas updated retrieval marker"
	cache.entries[0].Size = int64(len(cache.body))
	cache.entries[0].BlobID = strings.Repeat("c", 40)
	cache.entries[0].FileHash = fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))
	cache.head = strings.Repeat("d", 40)
	cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
		return gitrepo.ManifestResult{SHA: cache.head, Entries: cache.entries}
	}
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	view, err := s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, types.GitUpdated, view.Results[0].Kind)
	require.Equal(t, previewBlob, view.Results[0].PublishedSHA)
	replacement := view.Results[0].KnowledgeID
	require.NotEmpty(t, replacement)
	require.NotEqual(t, first, replacement)
	tags, err := h.svc.GetKnowledgeTags(ctx, []string{replacement})
	require.NoError(t, err)
	require.Len(t, tags[replacement], 1)
	require.Equal(t, "manual", tags[replacement][0].ID)

	require.NoError(t, h.svc.SetKnowledgeTags(h.writeCtx(), replacement, nil))
	require.Equal(t, replacement, finish(task))
	changed := h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body)
	require.Len(t, changed, 1)
	require.Equal(t, replacement, changed[0].KnowledgeID)
	require.Contains(t, changed[0].Content, cache.body)

	present := cache.entries
	cache.entries = []gitrepo.Entry{}
	cache.head = strings.Repeat("f", 40)
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	view, err = s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, "approval_required", view.Results[0].Reason)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 1)
	review, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	readonly := types.WithCaller(ctx, types.Caller{TenantID: h.tenant.ID, UserID: "u", Role: types.TenantRoleViewer})
	_, err = s.DisableGit(readonly, ds.ID, review.ID, []string{"atlas.md"})
	require.Error(t, err)
	cache.head = strings.Repeat("a", 40)
	_, err = s.DisableGit(ctx, ds.ID, review.ID, []string{"atlas.md"})
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	cache.head = strings.Repeat("f", 40)
	_, err = s.DisableGit(ctx, ds.ID, review.ID, []string{"atlas.md"})
	require.NoError(t, err)
	process()
	require.Empty(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body))
	cache.entries = present
	cache.head = strings.Repeat("a", 40)
	_, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	restored := h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body)
	require.Len(t, restored, 1)
	require.Equal(t, replacement, restored[0].KnowledgeID)
	require.Equal(t, changed[0].ID, restored[0].ID)

	cache.body = "Another indexed document"
	other := gitrepo.Entry{Path: "another.md", BlobID: strings.Repeat("b", 40), Size: int64(len(cache.body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))}
	cache.entries = []gitrepo.Entry{other, present[0]}
	cache.head = strings.Repeat("1", 40)
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	another := finish(task)
	cache.entries = []gitrepo.Entry{other}
	cache.head = strings.Repeat("2", 40)
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	view, err = s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, "disabled", view.Results[1].Status)
	remaining := h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body)
	require.Len(t, remaining, 1)
	require.Equal(t, another, remaining[0].KnowledgeID)

	other.Path = "docs/moved.md"
	cache.entries = []gitrepo.Entry{other}
	cache.head = strings.Repeat("3", 40)
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	view, err = s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Len(t, view.Results, 1)
	require.Equal(t, "renamed", view.Results[0].Kind)
	require.Equal(t, another, view.Results[0].KnowledgeID)
	require.Contains(t, view.Results[0].SourceURL, "/docs/moved.md")
	require.Empty(t, h.queue.takeTasks(types.TypeDocumentProcess))
	_, againTask, err := s.ReconcileGit(ctx, ds.ID)
	require.NoError(t, err)
	process()
	view, err = s.GetGitTask(ctx, ds.ID, againTask.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, types.GitUnchanged, view.Results[0].Kind)
	settings := types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"atlas.md"}}}
	cache.entries = []gitrepo.Entry{}
	_, err = s.ConfigureGitSync(ctx, ds.ID, settings)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	impact, err := s.PreviewGitSettings(ctx, ds.ID, settings)
	require.NoError(t, err)
	require.Equal(t, []string{"docs/moved.md"}, impact.ScopeRemoved)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 1)
	settings.PreviewID = impact.ID
	cache.head = strings.Repeat("4", 40)
	_, err = s.ConfigureGitSync(ctx, ds.ID, settings)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 1)
	cache.head = strings.Repeat("3", 40)
	_, err = s.ConfigureGitSync(ctx, ds.ID, settings)
	require.NoError(t, err)
	require.Empty(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body))

	settings.Policy.Include = []string{"**"}
	settings.PreviewID = ""
	cache.entries = []gitrepo.Entry{present[0], other}
	impact, err = s.PreviewGitSettings(ctx, ds.ID, settings)
	require.NoError(t, err)
	settings.PreviewID = impact.ID
	_, err = s.ConfigureGitSync(ctx, ds.ID, settings)
	require.NoError(t, err)
	process()
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 2)
	syncView := func() *types.GitTaskView {
		t.Helper()
		task, err := s.SyncGitNow(ctx, ds.ID)
		require.NoError(t, err)
		process()
		v, err := s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
		require.NoError(t, err)
		return v
	}
	cache.head = strings.Repeat("4", 40)
	cache.entries = []gitrepo.Entry{{Path: "atlas.md", BlobID: previewBlob, Reason: "too_large"}, other}
	require.Equal(t, types.GitSkipped, syncView().Results[0].Kind)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 2)
	cache.head = strings.Repeat("5", 40)
	cache.entries = []gitrepo.Entry{other, {Path: "new.md", BlobID: strings.Repeat("8", 40), FileHash: strings.Repeat("8", 32), Size: 64}}
	failed := syncView()
	require.Equal(t, "failed", failed.Results[2].Status)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 2)
	settings.PreviewID = ""
	setDeletion := func(enabled bool) {
		t.Helper()
		settings.Policy.SyncDeletions = &enabled
		_, err = s.ConfigureGitSync(ctx, ds.ID, settings)
		require.NoError(t, err)
	}
	setDeletion(false)
	cache.entries = []gitrepo.Entry{other}
	cache.head = strings.Repeat("6", 40)
	require.Equal(t, "source_deleted", syncView().Results[0].Reason)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 2)
	setDeletion(true)
	require.Equal(t, "disabled", syncView().Results[0].Status)
	setDeletion(false)
	cache.entries = []gitrepo.Entry{}
	cache.head = strings.Repeat("7", 40)
	review, err = s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	_, err = s.DisableGit(ctx, ds.ID, review.ID, []string{other.Path})
	require.NoError(t, err)
	process()
	cache.entries = []gitrepo.Entry{present[0], other}
	cache.head = strings.Repeat("8", 40)
	require.Equal(t, "manual_disable", syncView().Results[1].Reason)
	visible := h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body)
	require.Len(t, visible, 1)
	require.Equal(t, replacement, visible[0].KnowledgeID)

	cache.body = "Indexed while the deletion batch is pending"
	cache.entries = []gitrepo.Entry{{Path: "aaa.md", BlobID: strings.Repeat("9", 40), Size: int64(len(cache.body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))}}
	cache.head = strings.Repeat("9", 40)
	setDeletion(true)
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	finish(task)
	review, err = s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.True(t, review.Guarded, "publishing new documents must not dilute the original denominator")
	_, task, err = s.ReconcileGit(ctx, ds.ID)
	require.NoError(t, err)
	process()
	view, err = s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, "approval_required", view.Results[1].Reason)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, cache.body), 2)

	cache.body = "Unverified move with new content"
	cache.entries = []gitrepo.Entry{present[0], {Path: "zzz.md", BlobID: strings.Repeat("a", 40), Size: int64(len(cache.body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))}}
	cache.head = strings.Repeat("b", 40)
	task, err = s.SyncGitNow(ctx, ds.ID)
	require.NoError(t, err)
	process()
	docs := h.queue.takeTasks(types.TypeDocumentProcess)
	require.Len(t, docs, 1)
	h.models.models[h.kb.EmbeddingModelID].failNextN = 5
	_ = h.svc.ProcessDocument(types.WithTaskRetryMetadata(t.Context(), 3, 3), docs[0])
	process()
	view, err = s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, "failed", view.Results[2].Status)
	require.Equal(t, "skipped", view.Results[0].Status)
	require.Equal(t, "index_unverified", view.Results[0].Reason)
	require.Len(t, h.vectorSearchWithModel(h.kb.EmbeddingModelID, "Indexed while the deletion batch is pending"), 2)
}

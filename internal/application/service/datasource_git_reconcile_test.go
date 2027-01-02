package service

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func gitRetrievalFixture(t *testing.T) (*reparseE2EHarness, context.Context, *types.DataSource, *confirmedCache, *DataSourceService) {
	t.Helper()
	h := newReparseE2EHarness(t)
	db := h.db
	require.NoError(t, db.AutoMigrate(&types.DataSource{}, &types.TenantMember{}, &types.KnowledgeTag{}, &types.KnowledgeTagRelation{}))
	require.NoError(t, db.Exec("CREATE TABLE users(id text PRIMARY KEY,is_active boolean,deleted_at timestamp);INSERT INTO users VALUES('u',true,NULL)").Error)
	sql, err := gitTestMigrations(t)
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
	ctx := types.WithCaller(h.writeCtx(), types.Caller{TenantID: h.tenant.ID, UserID: "u", Role: types.TenantRoleAdmin})
	require.NoError(t, repository.NewTenantMemberRepository(db).Create(ctx, &types.TenantMember{TenantID: h.tenant.ID, UserID: "u", Role: types.TenantRoleAdmin}))
	ds := &types.DataSource{ID: "source", Name: "docs", Type: types.ConnectorTypeGitRepo, Status: types.DataSourceStatusActive, TenantID: h.tenant.ID, KnowledgeBaseID: h.kb.ID, Config: types.JSON(`{"type":"git_repo","settings":{"provider":"gitea","repo_url":"https://git.example.org/team/demo.git","branch":"main","snapshot_authorized":true}}`)}
	cache := &confirmedCache{previewCache: &previewCache{}, body: "Atlas retrieval marker"}
	cache.entries = []gitrepo.Entry{{Path: "atlas.md", BlobID: previewBlob, Size: int64(len(cache.body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))}}
	s := DataSourceService{dsRepo: repository.NewDataSourceRepository(db), taskEnqueuer: h.queue, tenantRepo: h.svc.tenantRepo, kbService: h.svc.kbService, knowledgeService: h.svc, gitCache: cache}
	require.NoError(t, s.dsRepo.Create(ctx, ds))
	_, err = s.ConfigureGitSync(ctx, ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
	require.NoError(t, err)
	return h, ctx, ds, cache, &s
}

func TestGitReconcileRetrieval(t *testing.T) {
	h, ctx, ds, cache, s := gitRetrievalFixture(t)
	db := h.db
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
	require.ErrorContains(t, h.svc.UpdateImageInfo(h.writeCtx(), first, "ocr", `[{"caption":"edited","ocr_text":"edited"}]`), "Git 文档正文只读")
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
	cleanup := func() {
		t.Helper()
		require.NoError(t, s.dsRepo.(*repository.DataSourceRepository).CleanupGitHistory(ctx, time.Now().AddDate(0, 0, 91)))
	}
	cleanup()
	history, err := s.GitHistory(ctx, ds.ID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, []string{"approval_required"}, history.Alerts)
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
	cleanup()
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
	_, err = s.ConfigureGitSync(ctx, ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "manual"}})
	require.NoError(t, err)
	other.Path = "docs/manual.md"
	cache.entries = []gitrepo.Entry{other}
	moved, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, moved.Counts[types.GitRenamed])
	blocker, err := s.dsRepo.(*repository.DataSourceRepository).ReserveGitChecks(ctx, time.Now(), ds.ID, false)
	require.NoError(t, err)
	require.Len(t, blocker, 1)
	task, err = s.PublishGit(ctx, ds.ID, moved.ID, false)
	require.NoError(t, err)
	require.Empty(t, h.queue.takeTasks(types.TypeGitPublication))
	beforeMove, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.Equal(t, moved.Changes, beforeMove.Changes)
	require.NoError(t, s.dsRepo.(*repository.DataSourceRepository).FinishGitCheck(ctx, blocker[0], types.GitCheckFailure))
	require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now()))
	process()
	view, err = s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, another, view.Results[0].KnowledgeID)
	require.Empty(t, h.queue.takeTasks(types.TypeDocumentProcess))
	settings := types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"atlas.md"}}}
	cache.entries = []gitrepo.Entry{}
	_, err = s.ConfigureGitSync(ctx, ds.ID, settings)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	impact, err := s.PreviewGitSettings(ctx, ds.ID, settings)
	require.NoError(t, err)
	require.Equal(t, []string{"docs/manual.md"}, impact.ScopeRemoved)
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

type guardSnapshot struct {
	*previewCache
	content map[string][]byte
}

func (c *guardSnapshot) ReadConfirmed(ctx context.Context, _ uint64, _ string, load func(context.Context) (*types.DataSourceConfig, error), sha string, selected map[string]string, _ int64) (map[string][]byte, error) {
	if _, err := load(ctx); err != nil {
		return nil, err
	}
	if sha != c.head {
		return nil, types.ErrGitPreviewInvalid
	}
	files := map[string][]byte{}
	for name, blob := range selected {
		files[name] = c.content[blob]
	}
	return files, nil
}

func TestGitGuardSurvivesOrdinaryPublication(t *testing.T) {
	h, ctx, ds, _, s := gitRetrievalFixture(t)
	cache := &guardSnapshot{previewCache: &previewCache{}, content: map[string][]byte{}}
	s.gitCache = cache
	cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
		return gitrepo.ManifestResult{SHA: cache.head, Entries: cache.entries}
	}
	entries := make([]gitrepo.Entry, 50)
	for i := range entries {
		body := []byte(fmt.Sprintf("Document number %02d for approval test", i))
		blob := fmt.Sprintf("%040x", i+1)
		cache.content[blob] = body
		entries[i] = gitrepo.Entry{Path: fmt.Sprintf("%02d.md", i), BlobID: blob, FileHash: fmt.Sprintf("%x", md5.Sum(body)), Size: int64(len(body))}
	}
	h.searchSvc.repo = repository.NewKnowledgeBaseRepository(h.db)
	handler := NewKnowledgePostProcessService(h.svc.repo, h.searchSvc, h.svc.chunkService, h.svc.chunkRepo, h.queue, repository.NewTaskPendingOpsRepository(h.db), nil, h.svc.spanTracker)
	run := func() {
		t.Helper()
		jobs := h.queue.takeTasks(types.TypeGitPublication)
		require.Len(t, jobs, 1)
		require.NoError(t, s.ProcessGitPublication(t.Context(), jobs[0]))
	}
	finish := func(task *types.GitPreviewTask, n int) *types.GitTaskView {
		t.Helper()
		run()
		docs := h.queue.takeTasks(types.TypeDocumentProcess)
		require.Len(t, docs, n)
		for _, doc := range docs {
			require.NoError(t, h.svc.ProcessDocument(t.Context(), doc))
		}
		posts := h.queue.takeTasks(types.TypeKnowledgePostProcess)
		require.Len(t, posts, n)
		for _, job := range posts {
			var post types.KnowledgePostProcessPayload
			require.NoError(t, json.Unmarshal(job.Payload(), &post))
			require.NoError(t, handler.Handle(ctx, job))
			_, ok, err := h.svc.repo.FinalizeSubtask(ctx, post.KnowledgeID, post.Attempt)
			require.NoError(t, err)
			require.True(t, ok)
		}
		if n > 0 {
			run()
		}
		v, err := s.GetGitTask(ctx, ds.ID, task.PreviewID, 1, 100)
		require.NoError(t, err)
		require.Equal(t, "completed", v.Status)
		return v
	}
	reconcile := func(n int) *types.GitTaskView {
		t.Helper()
		_, task, err := s.ReconcileGit(ctx, ds.ID)
		require.NoError(t, err)
		return finish(task, n)
	}
	cache.head = strings.Repeat("1", 40)
	cache.entries = entries[:40]
	initial := reconcile(40)
	require.Len(t, initial.Results, 40)
	require.NoError(t, h.db.Exec("UPDATE git_bindings SET manually_modified=true WHERE path='01.md'").Error)
	cache.entries = entries[1:40]
	mixedDeletion := reconcile(0)
	require.Equal(t, types.GitConflict, mixedDeletion.Results[1].Kind)
	require.Equal(t, "disabled", mixedDeletion.Results[0].Status)
	require.NoError(t, h.db.Exec("UPDATE git_bindings SET manually_modified=false WHERE path='01.md'").Error)
	cache.entries = entries[:40]
	reconcile(0)
	require.NoError(t, h.db.Exec("UPDATE chunks SET index_status='failed' WHERE knowledge_id=?", initial.Results[1].KnowledgeID).Error)
	cache.entries = entries[1:40]
	_, repair, err := s.ReconcileGit(ctx, ds.ID)
	require.NoError(t, err)
	run()
	repairView, err := s.GetGitTask(ctx, ds.ID, repair.PreviewID, 1, 100)
	require.NoError(t, err)
	require.Equal(t, "target_unhealthy", repairView.Results[1].Reason)
	require.Equal(t, "disabled", repairView.Results[0].Status)
	require.NoError(t, h.db.Exec("UPDATE chunks SET index_status='ready' WHERE knowledge_id=?", initial.Results[1].KnowledgeID).Error)
	cache.entries = entries[:40]
	reconcile(0)
	cache.head = strings.Repeat("2", 40)
	cache.entries = entries[12:]
	_, pending, err := s.ReconcileGit(ctx, ds.ID)
	require.NoError(t, err)
	offline := &recoveryCache{previewCache: cache.previewCache, readErr: gitrepo.ErrTransport}
	s.gitCache = offline
	run()
	state, err := s.GetDataSource(ctx, ds.ID)
	require.NoError(t, err)
	var check types.GitCheckState
	require.NoError(t, json.Unmarshal(state.LastSyncResult, &check))
	require.NotNil(t, check.Retry)
	require.Equal(t, pending.ID, check.Retry.TaskID)
	require.NoError(t, s.dsRepo.(*repository.DataSourceRepository).CleanupGitHistory(ctx, time.Now().AddDate(0, 0, 91)))
	require.NoError(t, s.CheckGitSchedules(t.Context(), check.Retry.At))
	require.Len(t, h.queue.takeTasks(types.TypeGitPublication), 1)
	require.NoError(t, h.db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00' WHERE task_id=?", pending.ID).Error)
	s.dsRepo = repository.NewDataSourceRepository(h.db)
	require.NoError(t, s.RecoverGitPublications(t.Context()))
	s.gitCache = cache
	guarded := finish(pending, 10)
	require.Equal(t, pending.ID, guarded.ID)
	require.Equal(t, strings.Repeat("2", 40), guarded.SHA)
	require.Len(t, guarded.Results, 50)
	for _, r := range guarded.Results[:12] {
		require.Equal(t, "approval_required", r.Reason)
	}
	for _, r := range guarded.Results[40:] {
		require.Equal(t, "completed", r.Status)
	}
	p, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.True(t, p.Guarded)
	require.True(t, p.Confirmable)
	ordinary, err := s.PublishGit(ctx, ds.ID, p.ID, true)
	require.NoError(t, err)
	middle := finish(ordinary, 0)
	for _, r := range middle.Results[:12] {
		require.Equal(t, "skipped", r.Status)
	}
	require.NoError(t, h.db.Exec("DELETE FROM git_publish_results WHERE reason='approval_required'").Error)
	s.dsRepo = repository.NewDataSourceRepository(h.db)
	history, err := s.GitHistory(ctx, ds.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, []string{"approval_required"}, history.Alerts)
	require.Equal(t, ordinary.ID, history.Tasks[0].ID)
	after := reconcile(0)
	disabled := 0
	for _, r := range after.Results {
		if r.Status == "disabled" {
			disabled++
		}
	}
	require.Zero(t, disabled, "automatic reconciliation after ordinary publication")
	for _, r := range after.Results[:12] {
		require.Equal(t, "approval_required", r.Reason)
	}

	cache.head = strings.Repeat("5", 40)
	replacement := []byte("Changed while removal is pending")
	updated := entries[12]
	updated.BlobID = strings.Repeat("e", 40)
	updated.FileHash = fmt.Sprintf("%x", md5.Sum(replacement))
	updated.Size = int64(len(replacement))
	cache.entries = append([]gitrepo.Entry{updated}, entries[13:]...)
	mixed, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.True(t, mixed.Guarded)
	require.False(t, mixed.CanDisable())
	require.True(t, mixed.Confirmable)
	mixedTask, err := s.PublishGit(ctx, ds.ID, mixed.ID, true)
	require.NoError(t, err)
	run()
	failed, err := s.GetGitTask(ctx, ds.ID, mixedTask.PreviewID, 1, 100)
	require.NoError(t, err)
	require.True(t, failed.Results[12].Retryable, "%+v", failed.Results[12])
	cache.content[updated.BlobID] = replacement
	retry, err := s.RetryGit(ctx, ds.ID, mixedTask.PreviewID, 12, failed.Generation)
	require.NoError(t, err)
	finish(retry, 1)
	entries[12] = updated
	for _, row := range reconcile(0).Results[:12] {
		require.Equal(t, "approval_required", row.Reason)
	}
	stale, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.True(t, stale.Guarded)
	cache.head = strings.Repeat("3", 40)
	moved := entries[1]
	moved.Path = "moved.md"
	cache.entries = append([]gitrepo.Entry{entries[0]}, entries[12:]...)
	cache.entries = append(cache.entries, moved)
	revised := reconcile(0)
	require.Equal(t, types.GitUnchanged, revised.Results[0].Kind)
	require.Equal(t, types.GitRenamed, revised.Results[49].Kind)
	require.Equal(t, initial.Results[1].KnowledgeID, revised.Results[49].KnowledgeID)
	paths := make([]string, 12)
	for i := range paths {
		paths[i] = entries[i].Path
	}
	_, err = s.DisableGit(ctx, ds.ID, stale.ID, paths)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	review, err := s.PreviewGit(ctx, ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	require.True(t, review.Guarded)
	require.Equal(t, 10, review.Counts[types.GitPendingDisable])
	otherTenant := types.WithCaller(ctx, types.Caller{TenantID: ds.TenantID + 1, UserID: "u", Role: types.TenantRoleAdmin})
	_, err = s.DisableGit(otherTenant, ds.ID, review.ID, paths[2:])
	require.Error(t, err)
	_, err = s.DisableGit(ctx, "other-source", review.ID, paths[2:])
	require.Error(t, err)
	cache.after = func() {
		require.NoError(t, h.db.Model(&types.DataSource{}).Where("id=?", ds.ID).UpdateColumn("error_message", repository.GitAuthorizationFailed).Error)
	}
	_, err = s.DisableGit(ctx, ds.ID, review.ID, paths[2:])
	require.Error(t, err, "revoked during approval")
	cache.after = nil
	require.NoError(t, h.db.Model(&types.DataSource{}).Where("id=?", ds.ID).UpdateColumn("error_message", "").Error)
	_, err = s.DisableGit(ctx, ds.ID, review.ID, paths[2:])
	require.NoError(t, err)
	run()
	approved, err := s.GetGitTask(ctx, ds.ID, review.ID, 1, 100)
	require.NoError(t, err)
	require.Equal(t, "completed", approved.Status)
	bindings, err := s.dsRepo.(GitBindingReader).ReadGitBindings(ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID)
	require.NoError(t, err)
	for _, b := range bindings {
		require.False(t, b.DisableApprovalPending, b.Path)
	}
	history, err = s.GitHistory(ctx, ds.ID, 1, 1)
	require.NoError(t, err)
	require.Empty(t, history.Alerts)
	cache.head = strings.Repeat("4", 40)
	cache.entries = entries[12:]
	next := reconcile(0)
	history, err = s.GitHistory(ctx, ds.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2, history.Tasks[0].Results["disabled"])
	require.Equal(t, "disabled", next.Results[0].Status, "returned document retained stale approval")
	require.Equal(t, "disabled", next.Results[len(next.Results)-1].Status, "renamed document retained stale approval")
}

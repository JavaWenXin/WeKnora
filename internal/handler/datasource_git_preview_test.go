package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type httpGitCache struct{ service.GitSnapshotCache }

func (httpGitCache) ResolveHead(context.Context, *types.DataSourceConfig) (string, error) {
	return strings.Repeat("a", 40), nil
}

type disableHTTPService struct {
	*service.DataSourceService
	t *testing.T
}

func (s disableHTTPService) DisableGit(_ context.Context, source, preview string, paths []string) (*types.GitPreviewTask, error) {
	require.Equal(s.t, "src", source)
	require.Equal(s.t, "preview", preview)
	require.Equal(s.t, []string{"旧目录/a.md"}, paths)
	return &types.GitPreviewTask{ID: "task", PreviewID: preview, Status: "queued", APIKeyID: 42}, nil
}

func TestGitDisableHTTPAccepted(t *testing.T) {
	h := DataSourceHandler{service: disableHTTPService{t: t}}
	r := gin.New()
	r.POST("/:id/git/previews/:previewID/disable", h.DisableGit)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/src/git/previews/preview/disable", strings.NewReader(`{"paths":["旧目录/a.md"]}`)))
	require.Equal(t, 202, w.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, "task", body["id"])
	require.Equal(t, "preview", body["preview_id"])
	require.Equal(t, "queued", body["status"])
	require.NotContains(t, body, "api_key_id")
}

func (httpGitCache) ReadManifest(ctx context.Context, _ uint64, _ string, load func(context.Context) (*types.DataSourceConfig, error), _ *gitrepo.Rules, _ int64) (gitrepo.ManifestResult, error) {
	_, err := load(ctx)
	hash := strings.Repeat("a", 40)
	return gitrepo.ManifestResult{SHA: hash, Entries: []gitrepo.Entry{{Path: "a.md", BlobID: hash}, {Path: "b.md", BlobID: hash, FileHash: strings.Repeat("b", 32)}}}, err
}

func (cache httpGitCache) WithManifest(ctx context.Context, tenant uint64, id string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64, use func(context.Context, gitrepo.ManifestResult) error) error {
	m, err := cache.ReadManifest(ctx, tenant, id, load, rules, limit)
	if err != nil {
		return err
	}
	return use(ctx, m)
}

func installGitHTTPFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, name := range []string{"000062_git_preview", "000063_git_publications", "000064_git_recovery", "000065_git_disable", "000066_git_disable_approval", "000067_git_task_history"} {
		sql, err := os.ReadFile("../../migrations/sqlite/" + name + ".up.sql")
		require.NoError(t, err)
		require.NoError(t, db.Exec(string(sql)).Error)
	}
}

func gitHTTPFixture(t *testing.T) (*gorm.DB, *gin.Engine, *types.Caller, func(string, string, string, int) string) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "git.db")), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	require.NoError(t, db.AutoMigrate(&types.DataSource{}, &types.TenantMember{}))
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamp)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases VALUES (?,1,NULL)`, "kb").Error)
	installGitHTTPFixture(t, db)
	require.NoError(t, db.Exec(`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,file_name text,file_hash text,channel text,metadata text,deleted_at timestamp,updated_at timestamp DEFAULT CURRENT_TIMESTAMP,parse_status text DEFAULT 'completed',pending_subtasks_count integer DEFAULT 0,enable_status text DEFAULT 'enabled')`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE chunks(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,knowledge_id text,content_revision integer,deleted_at timestamp,index_status text DEFAULT 'ready',is_enabled boolean DEFAULT true)`).Error)
	require.NoError(t, db.Exec("CREATE TABLE users(id text PRIMARY KEY,is_active boolean,deleted_at timestamp)").Error)
	require.NoError(t, db.Exec("INSERT INTO users VALUES('u',true,NULL)").Error)
	members := repository.NewTenantMemberRepository(db)
	for _, user := range []string{"u", "other"} {
		require.NoError(t, members.Create(t.Context(), &types.TenantMember{TenantID: 1, UserID: user, Role: types.TenantRoleAdmin}))
	}
	repo := repository.NewDataSourceRepository(db).(*repository.DataSourceRepository)
	require.NoError(t, repo.Create(t.Context(), &types.DataSource{ID: "s", TenantID: 1, KnowledgeBaseID: "kb", Type: "git_repo", Config: types.JSON(`{"type":"git_repo","settings":{"provider":"gitea","repo_url":"https://example.org/a.git","branch":"main","snapshot_authorized":true}}`)}))
	kb := &stubKBServiceForDS{getByID: func(context.Context, string) (*types.KnowledgeBase, error) {
		return &types.KnowledgeBase{ID: "kb", TenantID: 1}, nil
	}}
	svc := service.NewDataSourceService(repo, nil, nil, kb, nil, nil, nil, nil, nil, nil, httpGitCache{})
	h := NewDataSourceHandler(svc, kb)
	r := newDataSourceTestRouter(h)
	base := "/datasource/:id/git/previews"
	r.POST(base, h.PreviewGit)
	r.POST("/datasource/:id/git/reconcile", h.ReconcileGit)
	r.POST("/datasource/:id/git/sync", h.SyncGitNow)
	r.PUT("/datasource/:id/git/sync-settings", h.ConfigureGitSync)
	r.POST("/datasource/:id/git/sync-settings/preview", h.PreviewGitSettings)
	r.GET(base+"/:previewID", h.GetGitPreview)
	r.POST(base+"/:previewID/confirm", h.ConfirmGit)
	r.POST(base+"/:previewID/disable", h.DisableGit)
	r.GET(base+"/:previewID/task", h.GetGitTask)
	r.POST(base+"/:previewID/task/retry", h.RetryGit)
	r.GET("/datasource/:id/git/tasks", h.GitHistory)
	r.GET("/datasource/:id/git/tasks/latest", h.GetGitTask)
	r.POST("/datasource/:id/sync", h.ManualSync)
	caller := types.Caller{TenantID: 1, UserID: "u", Role: types.TenantRoleAdmin}
	call := func(method, path, body string, status int) string {
		t.Helper()
		req := withDSCtx(httptest.NewRequest(method, "/datasource/s"+path, strings.NewReader(body)), 1)
		req = req.WithContext(types.WithCaller(req.Context(), caller))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "config_version")
		require.NotContains(t, w.Body.String(), "repo_url")
		return w.Body.String()
	}
	return db, r, &caller, call
}

const gitAutomaticPolicy = `{"branch":"main","snapshot_authorized":true,"policy":{"mode":"automatic","include":["**"]}}`

func gitDisabledAuthorizerFixture(t *testing.T) (*gorm.DB, *types.Caller, func(string, string, string, int) string) {
	t.Helper()
	db, _, caller, call := gitHTTPFixture(t)
	call("PUT", "/git/sync-settings", gitAutomaticPolicy, 200)
	require.NoError(t, db.Exec("UPDATE users SET is_active=false WHERE id='u'").Error)
	require.NoError(t, db.Exec("INSERT INTO users VALUES('other',true,NULL)").Error)
	caller.UserID = "other"
	caller.Role = types.TenantRoleOwner
	return db, caller, call
}

func TestGitSyncPauseFailureHTTP(t *testing.T) {
	db, _, call := gitDisabledAuthorizerFixture(t)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_pause BEFORE UPDATE ON data_sources
		WHEN NEW.error_message='git_authorization_failed' BEGIN SELECT RAISE(ABORT, 'pause failed'); END`).Error)
	require.JSONEq(t, `{"error":"git_preview_failed"}`, call("POST", "/git/sync", `{}`, 500))
}

func TestGitSyncAuthorizationHTTP(t *testing.T) {
	db, caller, call := gitDisabledAuthorizerFixture(t)
	caller.TenantID = 2
	require.JSONEq(t, `{"error":"git_preview_not_found"}`, call("POST", "/git/sync", `{}`, 404))
	caller.TenantID = 1
	require.JSONEq(t, `{"error":"git_authorization_failed"}`, call("POST", "/git/sync", `{}`, 409))
	caller.Role = types.TenantRoleViewer
	require.JSONEq(t, `{"error":"git_preview_not_found"}`, call("POST", "/git/sync", `{}`, 404))
	caller.Role = types.TenantRoleOwner
	require.NoError(t, db.Exec("UPDATE users SET is_active=false WHERE id='other'").Error)
	require.JSONEq(t, `{"error":"git_preview_not_found"}`, call("POST", "/git/sync", `{}`, 404))
	require.NoError(t, db.Exec("UPDATE users SET is_active=true WHERE id='other'").Error)
	require.JSONEq(t, `{"error":"git_authorization_failed"}`, call("POST", "/git/sync", `{}`, 409))
	call("PUT", "/git/sync-settings", gitAutomaticPolicy, 200)
	call("POST", "/git/sync", `{}`, 202)
}

func TestGitPreviewHTTP(t *testing.T) {
	db, r, caller, call := gitHTTPFixture(t)
	repo := repository.NewDataSourceRepository(db).(*repository.DataSourceRepository)
	call("POST", "/sync", "{}", 400)
	call("POST", "/git/sync", `{"confirm_removal":true}`, 400)
	require.Contains(t, call("POST", "/git/sync", `{}`, 202), `"status":"preview"`)
	require.Contains(t, call("POST", "/git/reconcile", `{}`, 200), `"confirmable":true`)
	policy := `{"branch":"main","snapshot_authorized":true,"policy":{"mode":"automatic","include":["**"],"sync_deletions":false}}`
	caller.Role = types.TenantRoleViewer
	call("PUT", "/git/sync-settings", policy, 404)
	call("POST", "/git/sync", `{}`, 404)
	call("POST", "/git/reconcile", `{}`, 404)
	caller.Role = types.TenantRoleAdmin
	call("PUT", "/git/sync-settings", `{"branch":"main","policy":{"mode":"automatic","include":["**"]}}`, 400)
	call("PUT", "/git/sync-settings", `{"branch":"main","snapshot_authorized":true,"policy":{"mode":"automatic","include":["**"],"schedule":"* * * * * *"}}`, 400)
	require.Contains(t, call("PUT", "/git/sync-settings", policy, 200), `"sync_deletions":false`)
	call("PUT", "/git/sync-settings", `{"repo_url":"https://example.org/b.git","branch":"main","snapshot_authorized":true,"policy":{"mode":"manual"}}`, 400)
	branch := strings.Replace(policy, "main", "release", 1)
	call("PUT", "/git/sync-settings", branch, 409)
	require.Contains(t, call("POST", "/git/sync-settings/preview", branch, 200), `"confirmable":false`)
	call("POST", "/git/previews?page_size=101", "{}", 400)
	call("POST", "/git/previews", `{"include":["**"],"user_id":"u"}`, 400)
	call("POST", "/git/previews", `{"include":[]}`, 400)
	body := call("POST", "/git/previews?page_size=1", `{"include":["**"]}`, 200)
	var p types.GitPreview
	require.NoError(t, json.Unmarshal([]byte(body), &p))
	require.NotEmpty(t, p.ID)
	require.Len(t, p.Changes, 1)
	require.Equal(t, "a.md", p.Changes[0].Path)
	require.Contains(t, body, `"total":2`)
	path := "/git/previews/" + p.ID
	require.Contains(t, call("GET", path+"?page=2&page_size=1", "", 200), "b.md")
	require.Contains(t, call("GET", path, "", 200), `"page_size":50`)
	for _, body := range []string{`{}`, `{"confirm_removal":true}`, `{"all_guarded":false}`, `{"all_guarded":true,"paths":[]}`, `{"paths":null}`, `{"paths":[]}`, `{"paths":["../a.md"]}`, `{"paths":["a.md","a.md"]}`, `{"paths":["a.md"],"paths":["b.md"]}`, `{"paths":["a.md"],"user_id":"u"}`} {
		call("POST", path+"/disable", body, 400)
	}
	call("POST", path+"/disable", `{"all_guarded":true}`, 409)
	call("POST", path+"/disable", `{"paths":["a.md"]}`, 409)
	call("POST", path+"/confirm", `{"include":["b.md"]}`, 400)
	responses := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	for range 2 {
		req := withDSCtx(httptest.NewRequest("POST", "/datasource/s"+path+"/confirm", strings.NewReader(`{"confirm_removal":false}`)), 1)
		req = req.WithContext(types.WithCaller(req.Context(), *caller))
		go func() { w := httptest.NewRecorder(); <-start; r.ServeHTTP(w, req); responses <- w }()
	}
	close(start)
	first, second := <-responses, <-responses
	require.Equal(t, 200, first.Code)
	require.Equal(t, 200, second.Code)
	require.Contains(t, first.Body.String(), `"status":"pending"`)
	require.JSONEq(t, first.Body.String(), second.Body.String())
	require.JSONEq(t, first.Body.String(), call("POST", path+"/confirm", `{}`, 200))
	require.JSONEq(t, first.Body.String(), call("POST", path+"/confirm", `{"confirm_publish":true}`, 200))
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,metadata,deleted_at) VALUES('manual',1,'kb','a.md','abc','web','{}',NULL)`).Error)
	require.Contains(t, call("POST", "/git/previews", `{"include":["**"],"create_separate":["a.md"]}`, 200), `"create_separate":true`)
	call("POST", "/git/previews", `{"include":["**"],"create_separate":["b.md"]}`, 400)
	require.Contains(t, call("GET", path+"/task", "", 200), `"status":"pending"`)
	call("GET", "/git/tasks/latest", "", 404)
	var automatic types.GitPreviewTask
	require.NoError(t, json.Unmarshal([]byte(call("POST", "/git/sync", `{}`, 202)), &automatic))
	require.Equal(t, "queued", automatic.Status)
	require.NotEmpty(t, automatic.PreviewID)
	require.Contains(t, call("POST", "/git/reconcile", `{}`, 202), `"status":"queued"`)

	call("GET", "/git/tasks?page_size=101", "", 400)
	history := call("GET", "/git/tasks?page_size=1", "", 200)
	require.Contains(t, history, automatic.PreviewID)
	require.Contains(t, history, `"total":1`)
	require.NotContains(t, history, "api_key_id")
	require.NotContains(t, history, "scope_digest")
	caller.UserID = "other"
	require.Contains(t, call("GET", "/git/tasks", "", 200), `"total":1`)
	caller.UserID = "u"
	caller.Role = types.TenantRoleViewer
	call("GET", "/git/tasks", "", 404)
	caller.Role = types.TenantRoleAdmin
	var latest types.GitTaskView
	require.NoError(t, json.Unmarshal([]byte(call("GET", "/git/tasks/latest?page=2&page_size=1", "", 200)), &latest))
	require.Equal(t, "queued", latest.Status)
	data := call("GET", "/git/tasks/latest?page=2&page_size=1", "", 200)
	for _, field := range []string{`"generation":0`, `"ordinal":1`, `"retryable":false`, `"retrieval_interrupted":false`} {
		require.Contains(t, data, field)
	}
	for _, body := range []string{`null`, `{}`, `{"generation":1}`, `{"ordinal":0}`, `{"generation":1,"ordinal":-1}`, `{"ordinal":0,"generation":1,"path":"a.md"}`} {
		call("POST", path+"/task/retry", body, 400)
	}
	call("POST", path+"/task/retry", `{"ordinal":0,"generation":1}`, 409)
	require.Len(t, latest.Results, 1)
	require.Equal(t, "queued", latest.Results[0].Status)
	require.Empty(t, latest.Results[0].Reason)
	_, started, err := repo.StartGitTask(t.Context(), latest.ID, "queued", 0)
	require.NoError(t, err)
	require.NoError(t, repo.FinishGitTask(t.Context(), latest.ID, "running", "failed", "submission_failed", started.Generation))
	history = call("GET", "/git/tasks", "", 200)
	require.Contains(t, history, `"alerts":["conflict"]`)
	require.Contains(t, history, `"results":{"failed":1,"skipped":1}`)
	confirmNext := func() string {
		t.Helper()
		var next types.GitPreview
		require.NoError(t, json.Unmarshal([]byte(call("POST", "/git/previews", `{"include":["**"]}`, 200)), &next))
		call("POST", "/git/previews/"+next.ID+"/confirm", `{"confirm_publish":true}`, 200)
		return next.ID
	}
	caller.UserID = "other"
	other := confirmNext()
	require.NotContains(t, call("GET", "/git/tasks/latest", "", 200), "previous_failed_preview_id")
	require.Contains(t, call("GET", "/git/previews/"+automatic.PreviewID+"/task", "", 200), `"retryable":false`)
	call("GET", "/git/previews/"+automatic.PreviewID, "", 404)
	caller.UserID = "u"
	for range 2 {
		next := confirmNext()
		data := call("GET", "/git/tasks/latest", "", 200)
		require.Contains(t, data, `"preview_id":"`+next+`"`)
		require.Contains(t, data, `"previous_failed_preview_id":"`+automatic.PreviewID+`"`)
		require.NotContains(t, data, other)
	}
	require.Contains(t, call("GET", "/git/previews/"+automatic.PreviewID+"/task?page=2&page_size=1", "", 200), `"retryable":true`)
	retryPath := "/git/previews/" + automatic.PreviewID + "/task/retry"
	retryBody := `{"ordinal":1,"generation":1}`
	caller.UserID = "other"
	call("POST", retryPath, retryBody, 409)
	caller.UserID = "u"
	var queued types.GitPreviewTask
	require.NoError(t, json.Unmarshal([]byte(call("POST", retryPath, retryBody, 200)), &queued))
	require.Equal(t, latest.ID, queued.ID)
	require.Equal(t, "queued", queued.Status)
	require.Equal(t, 2, queued.Generation)
	call("POST", retryPath, retryBody, 409)
	caller.UserID = "other"
	require.Contains(t, call("GET", "/git/tasks/latest", "", 200), other)
	call("GET", path+"/task", "", 404)
	call("GET", path, "", 404)
	call("POST", path+"/confirm", `{}`, 404)
	caller.UserID = "u"
	caller.Role = types.TenantRoleViewer
	call("POST", path+"/confirm", `{}`, 404)
}

func TestGitDisablePagination(t *testing.T) {
	var p types.GitPreview
	require.NoError(t, json.Unmarshal([]byte(`{"publication_version":1,"disable_version":1,"counts":{"pending_disable":2},"changes":[{"path":"a.md","kind":"pending_disable","reason":"outside_selection","binding_version":1},{"path":"b.md","kind":"pending_disable","reason":"outside_selection","binding_version":2}],"zero_matches":true}`), &p))
	check := func(want bool) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		writeGitPreview(c, &p, nil, 1, 1)
		var response struct {
			CanDisable *bool             `json:"can_disable"`
			Changes    []types.GitChange `json:"changes"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.NotNil(t, response.CanDisable)
		require.Equal(t, want, *response.CanDisable)
		require.Len(t, response.Changes, 1)
		require.Len(t, p.Changes, 2)
	}
	check(true)
	p.ZeroMatches = false
	p.Confirmable = true
	p.Counts[types.GitPendingDisable] = 1
	p.Counts[types.GitAdded] = 1
	p.Changes[1] = types.GitChange{Path: "new.md", Kind: types.GitAdded}
	check(false)
}

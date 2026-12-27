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
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type httpGitCache struct{ service.GitSnapshotCache }

func (httpGitCache) ReadManifest(ctx context.Context, _ uint64, _ string, load func(context.Context) (*types.DataSourceConfig, error), _ *gitrepo.Rules, _ int64) (gitrepo.ManifestResult, error) {
	_, err := load(ctx)
	hash := strings.Repeat("a", 40)
	return gitrepo.ManifestResult{SHA: hash, Entries: []gitrepo.Entry{{Path: "a.md", BlobID: hash}, {Path: "b.md", BlobID: hash}}}, err
}

func (cache httpGitCache) WithManifest(ctx context.Context, tenant uint64, id string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64, use func(context.Context, gitrepo.ManifestResult) error) error {
	m, err := cache.ReadManifest(ctx, tenant, id, load, rules, limit)
	if err != nil {
		return err
	}
	return use(ctx, m)
}

func TestGitPreviewHTTP(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "git.db")), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.AutoMigrate(&types.DataSource{}, &types.TenantMember{}))
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamp)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases VALUES (?,1,NULL)`, "kb").Error)
	sql, err := os.ReadFile("../../migrations/sqlite/000062_git_preview.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
	sql, err = os.ReadFile("../../migrations/sqlite/000063_git_publications.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
	require.NoError(t, db.Exec(`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,file_name text,file_hash text,channel text,metadata text,deleted_at timestamp,updated_at timestamp DEFAULT CURRENT_TIMESTAMP)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE chunks(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,knowledge_id text,content_revision integer,deleted_at timestamp)`).Error)
	members := repository.NewTenantMemberRepository(db)
	for _, user := range []string{"u", "other"} {
		require.NoError(t, members.Create(t.Context(), &types.TenantMember{TenantID: 1, UserID: user, Role: types.TenantRoleAdmin}))
	}
	repo := repository.NewDataSourceRepository(db)
	require.NoError(t, repo.Create(t.Context(), &types.DataSource{ID: "s", TenantID: 1, KnowledgeBaseID: "kb", Type: "git_repo", Config: types.JSON(`{"type":"git_repo","settings":{"provider":"gitea","repo_url":"https://example.org/a.git","branch":"main","snapshot_authorized":true}}`)}))
	kb := &stubKBServiceForDS{getByID: func(context.Context, string) (*types.KnowledgeBase, error) {
		return &types.KnowledgeBase{ID: "kb", TenantID: 1}, nil
	}}
	svc := service.NewDataSourceService(repo, nil, nil, kb, nil, nil, nil, nil, nil, nil, httpGitCache{})
	h := NewDataSourceHandler(svc, kb)
	r := newDataSourceTestRouter(h)
	base := "/datasource/:id/git/previews"
	r.POST(base, h.PreviewGit)
	r.GET(base+"/:previewID", h.GetGitPreview)
	r.POST(base+"/:previewID/confirm", h.ConfirmGit)
	r.GET(base+"/:previewID/task", h.GetGitTask)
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
	call("POST", "/sync", "{}", 400)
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
	call("POST", path+"/confirm", `{"include":["b.md"]}`, 400)
	responses := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	for range 2 {
		req := withDSCtx(httptest.NewRequest("POST", "/datasource/s"+path+"/confirm", strings.NewReader(`{"confirm_removal":false}`)), 1)
		req = req.WithContext(types.WithCaller(req.Context(), caller))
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
	var fresh types.GitPreview
	require.NoError(t, json.Unmarshal([]byte(call("POST", "/git/previews", `{"include":["**"]}`, 200)), &fresh))
	require.Contains(t, call("POST", "/git/previews/"+fresh.ID+"/confirm", `{"confirm_publish":true}`, 200), `"status":"failed"`)
	require.Contains(t, call("GET", "/git/tasks/latest?page=2&page_size=1", "", 200), `"reason":"enqueue_failed"`)
	caller.UserID = "other"
	call("GET", "/git/tasks/latest", "", 404)
	call("GET", path+"/task", "", 404)
	call("GET", path, "", 404)
	call("POST", path+"/confirm", `{}`, 404)
	caller.UserID = "u"
	caller.Role = types.TenantRoleViewer
	call("POST", path+"/confirm", `{}`, 404)
}

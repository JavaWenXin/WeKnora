package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type gitTestConnector struct {
	datasource.Connector
	calls int
}

func (*gitTestConnector) Type() string { return "git_repo" }

func (c *gitTestConnector) Validate(_ context.Context, cfg *types.DataSourceConfig) error {
	c.calls++
	if cfg.Settings["branch"] != "main" {
		return datasource.ErrInvalidConfig
	}
	return nil
}

func TestGitRepoCredentials(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "01234567890123456789012345678901")
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "git.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.DataSource{}, &types.SyncLog{}))
	installGitHTTPFixture(t, db)
	repo := repository.NewDataSourceRepository(db)
	logs := repository.NewSyncLogRepository(db)
	reg := datasource.NewConnectorRegistry()
	probe := &gitTestConnector{}
	require.NoError(t, reg.Register(probe))
	kb := &stubKBServiceForDS{getByID: func(context.Context, string) (*types.KnowledgeBase, error) {
		return &types.KnowledgeBase{ID: "kb", TenantID: 1}, nil
	}}
	svc := service.NewDataSourceService(repo, logs, nil, kb, nil, reg, datasource.NewScheduler(repo, logs, nil), nil, nil, nil, nil)
	h := NewDataSourceHandler(svc, kb)
	cred := NewDataSourceCredentialsHandler(svc, kb)
	r := newDataSourceTestRouter(h)
	r.POST("/datasource", h.CreateDataSource)
	r.PUT("/datasource/:id", h.UpdateDataSource)
	r.GET("/datasource/:id", h.GetDataSource)
	r.GET("/datasource", h.ListDataSources)
	r.POST("/datasource/validate-credentials", h.ValidateCredentials)
	r.PUT("/datasource/:id/credentials", cred.Put)
	r.DELETE("/datasource/:id/credentials/:field", cred.DeleteField)
	r.POST("/datasource/:id/validate", h.ValidateConnection)
	r.PATCH("/datasource/:id/sync-settings", h.PatchSyncSettings)
	role := types.TenantRoleAdmin
	call := func(method, path, body string, code int) string {
		t.Helper()
		req := withDSCtx(httptest.NewRequest(method, "/datasource"+path, strings.NewReader(body)), 1)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(types.WithCaller(req.Context(), types.Caller{TenantID: 1, Role: role, UserID: "u"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.NotContains(t, w.Body.String(), "synthetic")
		require.NotContains(t, w.Body.String(), "enc:v1:")
		require.NotContains(t, w.Body.String(), "read_only_confirmed")
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	const settings = `"settings":{"provider":"gitea","repo_url":"https://git.example.org/team/demo.git","branch":"main","snapshot_authorized":true}`
	const unconfirmed = `"credentials":{"access_token":"synthetic"}`
	const token = `"credentials":{"access_token":"synthetic","read_only_confirmed":true}`
	const base = `"type":"git_repo","knowledge_base_id":"kb",`
	const test = `{` + base + settings + `,` + token + `}`
	const create = `{` + base + `"name":"docs","config":{` + settings + `,` + token + `}}`
	call("POST", "/validate-credentials", strings.Replace(test, token, unconfirmed, 1), 400)
	call("POST", "", strings.Replace(create, token, unconfirmed, 1), 400)
	require.Zero(t, probe.calls)
	call("POST", "/validate-credentials", test, 200)
	call("POST", "/validate-credentials", `{`+base+settings+`}`, 200)
	require.Equal(t, 2, probe.calls)
	call("POST", "/validate-credentials", `{"type":"git_repo",`+token+`}`, 400)
	role = types.TenantRoleViewer
	call("POST", "/validate-credentials", test, 403)
	role = types.TenantRoleAdmin
	call("POST", "", `{"tenant_id":9,`+create[1:], 400)
	call("POST", "", `{"id":"fake",`+create[1:], 400)
	require.Equal(t, 2, probe.calls)
	call("POST", "", `{"sync_schedule":"synthetic",`+create[1:], 400)
	call("POST", "", `{"error_message":"synthetic",`+create[1:], 400)
	body := call("POST", "", create, 201)
	require.Contains(t, body, `"configured":true`)
	var ds types.DataSource
	require.NoError(t, json.Unmarshal([]byte(body), &ds))
	path := "/" + ds.ID
	call("PUT", path, `{"knowledge_base_id":"other"}`, 400)
	call("PUT", path, `{"id":"other"}`, 400)
	call("PUT", path, `{"last_sync_result":{"stolen":"synthetic"}}`, 400)
	call("PUT", path, `{"name":"edited"}`, 200)
	call("PATCH", path+"/sync-settings", `{"sync_schedule":"synthetic"}`, 400)
	call("PATCH", path+"/sync-settings", `{"sync_deletions":true}`, 400)
	call("PATCH", path+"/sync-settings", `{"sync_deletions":false}`, 200)
	call("POST", path+"/validate", "", 200)
	calls := probe.calls
	call("PUT", path+"/credentials", `{`+unconfirmed+`}`, 400)
	require.Equal(t, calls, probe.calls)
	call("PUT", path+"/credentials", `{`+token+`}`, 200)
	call("GET", path, "", 200)
	call("GET", "?kb_id=kb", "", 200)
	role = types.TenantRoleViewer
	call("GET", path, "", 404)
	require.JSONEq(t, "[]", call("GET", "?kb_id=kb", "", 200))
	call("PUT", path+"/credentials", `{`+token+`}`, 404)
	role = types.TenantRoleAdmin
	call("DELETE", path+"/credentials/credentials", "", 204)
	require.Contains(t, call("GET", path, "", 200), `"configured":false`)
}

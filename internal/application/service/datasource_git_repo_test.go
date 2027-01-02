package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type gitProbe struct {
	datasource.Connector
	calls int
}

func (*gitProbe) Type() string { return "git_repo" }

func (p *gitProbe) Validate(context.Context, *types.DataSourceConfig) error { p.calls++; return nil }

func gitFixture(t *testing.T) (*DataSourceService, *sqliteDataSourceDeleteFixture, *gitProbe, context.Context) {
	t.Helper()
	f := newSQLiteDataSourceDeleteFixture(t)
	f.scheduler.Remove(f.ds.ID)
	f.ds.Type = "git_repo"
	f.ds.SyncSchedule = ""
	f.ds.SyncDeletions = false
	f.ds.Config = types.JSON(`{"type":"git_repo","settings":{"provider":"gitea","repo_url":"https://git.example.org/team/demo.git","branch":"main","snapshot_authorized":true}}`)
	require.NoError(t, f.dsRepo.Update(t.Context(), f.ds))
	registry := datasource.NewConnectorRegistry()
	p := &gitProbe{}
	require.NoError(t, registry.Register(p))
	svc := &DataSourceService{dsRepo: f.dsRepo, syncLogRepo: f.syncLogRepo, scheduler: f.scheduler, connectorRegistry: registry, kbService: &processSyncKBService{kb: &types.KnowledgeBase{ID: f.ds.KnowledgeBaseID, TenantID: 1}}}
	ctx := types.WithCaller(t.Context(), types.Caller{TenantID: 1, UserID: "u", Role: types.TenantRoleAdmin})
	return svc, f, p, ctx
}

func TestGitRepoPermissions(t *testing.T) {
	s, f, p, admin := gitFixture(t)
	id := f.ds.ID
	_, err := s.GetDataSource(admin, id)
	require.NoError(t, err)
	for _, caller := range []types.Caller{{TenantID: 2, UserID: "u", Role: types.TenantRoleAdmin}, {TenantID: 1, UserID: "u", Role: types.TenantRoleViewer}, {TenantID: 1, Role: types.TenantRoleAdmin}} {
		ctx := types.WithCaller(t.Context(), caller)
		_, err := s.GetDataSource(ctx, id)
		require.Error(t, err)
		rows, err := s.ListDataSources(ctx, f.ds.KnowledgeBaseID)
		require.NoError(t, err)
		require.Empty(t, rows)
		draft := *f.ds
		draft.ID = ""
		_, err = s.CreateDataSource(ctx, &draft)
		require.Error(t, err)
		_, err = s.UpdateDataSource(ctx, f.ds)
		require.Error(t, err)
		_, err = s.UpdateDataSourceCredentials(ctx, id, map[string]any{"access_token": "synthetic"})
		require.Error(t, err)
		require.Error(t, s.ClearDataSourceCredentials(ctx, id))
		require.Error(t, s.ValidateConnection(ctx, id))
		require.Error(t, s.ValidateCredentials(ctx, "git_repo", nil))
		cfg, _ := f.ds.ParseConfig()
		require.Error(t, s.ValidateGitCredentials(ctx, f.ds.KnowledgeBaseID, cfg.Settings, nil))
		_, err = s.ResolveResourceAncestors(ctx, id, nil)
		require.Error(t, err)
		_, err = s.ListAvailableResources(ctx, id, "")
		require.Error(t, err)
		_, _, err = s.ListAvailableResourcesPage(ctx, id, "", "", 10)
		require.Error(t, err)
		_, err = s.ResolveResourceAncestors(ctx, id, []string{"x"})
		require.Error(t, err)
		_, err = s.GetSyncLogs(ctx, id, 10, 0)
		require.Error(t, err)
		_, err = s.GetSyncLog(ctx, f.runningLog.ID)
		require.Error(t, err)
		require.Error(t, s.PauseDataSource(ctx, id))
		require.Error(t, s.ResumeDataSource(ctx, id))
		require.Error(t, s.DeleteDataSource(ctx, id))
		_, err = s.ManualSync(ctx, id)
		require.Error(t, err)
		require.Zero(t, p.calls)
	}
	cfg, _ := f.ds.ParseConfig()
	delete(cfg.Settings, "snapshot_authorized")
	draft := *f.ds
	draft.ID = ""
	draft.Config, _ = json.Marshal(cfg)
	_, err = s.CreateDataSource(admin, &draft)
	require.Error(t, err)
	require.Zero(t, p.calls)
}

func TestGitRepoCredentials(t *testing.T) {
	s, f, p, ctx := gitFixture(t)
	const secret = "synthetic-secret"
	t.Setenv("SYSTEM_AES_KEY", "")
	_, err := s.UpdateDataSourceCredentials(ctx, f.ds.ID, map[string]any{"access_token": secret, "read_only_confirmed": true})
	require.Error(t, err)
	t.Setenv("SYSTEM_AES_KEY", "01234567890123456789012345678901")
	for _, bad := range []map[string]any{{"token": secret}, {"access_token": ""}, {"access_token": "enc:v1:dummy"}, {"access_token": "demo.git"}} {
		bad["read_only_confirmed"] = true
		_, err = s.UpdateDataSourceCredentials(ctx, f.ds.ID, bad)
		require.Error(t, err)
	}
	require.Zero(t, p.calls)
	saved, err := s.UpdateDataSourceCredentials(ctx, f.ds.ID, map[string]any{"access_token": secret, "read_only_confirmed": true})
	require.NoError(t, err)
	require.Equal(t, 1, p.calls)
	require.NotContains(t, string(saved.Config), secret)
	for _, k := range []string{"repo_url", "provider", "branch", "snapshot_authorized", "password", "knowledge_base_id", "type", "credentials"} {
		changed := *f.ds
		cfg, _ := changed.ParseConfig()
		switch k {
		case "knowledge_base_id":
			changed.KnowledgeBaseID = "other"
		case "type":
			changed.Type = "gitlab"
		case "credentials":
			cfg.Credentials = map[string]any{"access_token": "other"}
		default:
			cfg.Settings[k] = "other"
		}
		changed.Config, _ = json.Marshal(cfg)
		_, err = s.UpdateDataSource(ctx, &changed)
		require.Error(t, err, k)
	}
	require.Equal(t, 1, p.calls)
	edit := *f.ds
	edit.Name = "updated"
	saved, err = s.UpdateDataSource(ctx, &edit)
	require.NoError(t, err)
	cfg, err := saved.ParseConfig()
	require.NoError(t, err)
	require.Equal(t, secret, cfg.Credentials["access_token"])
	require.NoError(t, s.ClearDataSourceCredentials(ctx, f.ds.ID))
	saved, err = s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	cfg, err = saved.ParseConfig()
	require.NoError(t, err)
	require.Empty(t, cfg.Credentials)
}

func TestGitRepoManualOnly(t *testing.T) {
	s, f, p, ctx := gitFixture(t)
	for _, bad := range []types.DataSource{{SyncSchedule: "0 0 * * * *"}, {SyncDeletions: true}} {
		ds := *f.ds
		ds.SyncSchedule = bad.SyncSchedule
		ds.SyncDeletions = bad.SyncDeletions
		_, err := s.UpdateDataSource(ctx, &ds)
		require.Error(t, err)
		_, err = s.PatchDataSourceSyncSettings(ctx, f.ds, &ds, []string{"sync_deletions", "sync_schedule"})
		require.Error(t, err)
		ds.ID = ""
		_, err = s.CreateDataSource(ctx, &ds)
		require.Error(t, err)
		ds.ID = f.ds.ID
		require.NoError(t, f.dsRepo.Update(ctx, &ds))
		require.NoError(t, s.PauseDataSource(ctx, ds.ID))
		require.Error(t, s.ResumeDataSource(ctx, ds.ID))
		require.NoError(t, f.scheduler.AddOrUpdate(&ds))
		require.Zero(t, f.scheduler.EntryCount())
	}
	require.Zero(t, p.calls)
	require.NoError(t, f.dsRepo.Update(ctx, f.ds))
	draft := *f.ds
	draft.ID = ""
	created, err := s.CreateDataSource(ctx, &draft)
	require.NoError(t, err)
	require.NotEmpty(t, created.ID)
	require.False(t, created.SyncDeletions)
	edit := *created
	edit.Name = "edited"
	updated, err := s.UpdateDataSource(ctx, &edit)
	require.NoError(t, err)
	require.False(t, updated.SyncDeletions)
	after := *updated
	_, err = s.PatchDataSourceSyncSettings(ctx, updated, &after, []string{"sync_deletions"})
	require.NoError(t, err)
	require.NoError(t, s.PauseDataSource(ctx, created.ID))
	require.NoError(t, s.ResumeDataSource(ctx, created.ID))
	require.Zero(t, f.scheduler.EntryCount())
	saved, err := f.dsRepo.FindByID(ctx, created.ID)
	require.NoError(t, err)
	require.False(t, saved.SyncDeletions)
	require.Empty(t, saved.SyncSchedule)
	_, err = s.ManualSync(ctx, created.ID)
	require.ErrorContains(t, err, "preview")
	logs, err := f.syncLogRepo.FindByDataSource(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	require.Empty(t, logs)
	for _, forged := range []types.DataSourceSyncPayload{{TenantID: 2, DataSourceID: f.ds.ID, SyncLogID: f.runningLog.ID}, {TenantID: 1, DataSourceID: created.ID, SyncLogID: f.runningLog.ID}} {
		body, _ := json.Marshal(forged)
		err = s.ProcessSync(ctx, asynq.NewTask(types.TypeDataSourceSync, body))
		require.ErrorIs(t, err, asynq.SkipRetry)
		require.ErrorContains(t, err, "identity mismatch")
	}
	payload, _ := json.Marshal(types.DataSourceSyncPayload{TenantID: 1, DataSourceID: f.ds.ID, SyncLogID: f.runningLog.ID})
	err = s.ProcessSync(t.Context(), asynq.NewTask(types.TypeDataSourceSync, payload))
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.ErrorContains(t, err, "preview")
	log, err := f.syncLogRepo.FindByID(ctx, f.runningLog.ID)
	require.NoError(t, err)
	require.Equal(t, types.SyncLogStatusRunning, log.Status)
}

type gitDocuments struct {
	interfaces.KnowledgeService
	docs []*types.Knowledge
}

func (d gitDocuments) ListKnowledgeByKnowledgeBaseID(context.Context, string) ([]*types.Knowledge, error) {
	return d.docs, nil
}

func TestGitRepoDeleteSnapshot(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	audit := &captureKBActivityAudit{}
	s.audit = audit
	s.knowledgeService = gitDocuments{}
	sql, loadErr := gitTestMigrations(t)
	require.NoError(t, loadErr)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(root, 0700))
	cache, err := gitrepo.NewSnapshotCache(gitrepo.CacheOptions{Root: root, MaxBytes: 1024, MaxTransfer: 1024, MaxExpanded: 1024, MaxEntries: 10, Timeout: time.Second, Idle: time.Minute})
	require.NoError(t, err)
	defer cache.Close()
	s.gitCache = cache
	pack := filepath.Join(root, "57be7454a5062d87bc070424bd31a79621d3737119e28003562d727ee4552f0d.pack")
	require.NoError(t, os.Mkdir(pack, 0700))
	require.Error(t, s.DeleteDataSource(ctx, f.ds.ID))
	_, err = s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.NoError(t, os.Remove(pack))
	require.NoError(t, os.WriteFile(pack, []byte("snapshot"), 0600))
	require.NoError(t, f.db.Exec(`INSERT INTO git_publications(tenant_id,knowledge_base_id,data_source_id,external_id,repo_url,branch,path,intent_id,task_id,intent_sha,intent_blob,intent_hash,binding_version) VALUES(1,?,?,?,'https://git.example.org/team/demo','main','a.md','intent','task','sha','blob','hash',0)`, f.ds.KnowledgeBaseID, f.ds.ID, strings.Repeat("a", 64)).Error)
	require.ErrorIs(t, s.DeleteDataSource(ctx, f.ds.ID), types.ErrGitSourceOccupied)
	data, err := os.ReadFile(pack)
	require.NoError(t, err)
	require.Equal(t, "snapshot", string(data))
	require.NoError(t, f.db.Exec(`DELETE FROM git_publications WHERE intent_id='intent'`).Error)
	if os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(root, 0500))
		err = s.DeleteDataSource(ctx, f.ds.ID)
		require.NoError(t, os.Chmod(root, 0700))
		require.ErrorIs(t, err, os.ErrPermission)
		_, err = s.GetDataSource(ctx, f.ds.ID)
		require.NoError(t, err)
		require.FileExists(t, pack)
		log, err := f.syncLogRepo.FindByID(ctx, f.pendingLog.ID)
		require.NoError(t, err)
		require.Equal(t, "pending", log.Status)
	}
	require.Nil(t, audit.entry)
	require.NoError(t, s.DeleteDataSource(ctx, f.ds.ID))
	require.NotNil(t, audit.entry)
	require.Equal(t, types.AuditActionDataSourceDeleted, audit.entry.Action)
	for _, id := range []string{f.pendingLog.ID, f.runningLog.ID} {
		log, err := f.syncLogRepo.FindByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, types.SyncLogStatusCanceled, log.Status)
	}
	require.NoFileExists(t, pack)
	_, err = s.GetDataSource(ctx, f.ds.ID)
	require.Error(t, err)
}

func TestGitRepoDelete(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	s.knowledgeService = gitDocuments{docs: []*types.Knowledge{{Metadata: types.JSON(`{"datasource_id":"ds-sqlite-delete","external_id":"file"}`)}}}
	require.Error(t, s.DeleteDataSource(ctx, f.ds.ID))
	_, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	s.knowledgeService = gitDocuments{}
	sql, loadErr := gitTestMigrations(t)
	require.NoError(t, loadErr)
	require.NoError(t, f.db.Exec(string(sql)).Error)
	require.NoError(t, s.DeleteDataSource(ctx, f.ds.ID))
}

func TestGitRepoStoredAuthorization(t *testing.T) {
	s, f, p, ctx := gitFixture(t)
	cfg, _ := f.ds.ParseConfig()
	cfg.Settings["snapshot_authorized"] = false
	f.ds.Config, _ = json.Marshal(cfg)
	require.NoError(t, f.dsRepo.Update(ctx, f.ds))
	require.Error(t, s.ValidateConnection(ctx, f.ds.ID))
	require.Zero(t, p.calls)
	cfg.Settings["snapshot_authorized"] = true
	cfg.Credentials = map[string]any{"access_token": "enc:v1:invalid"}
	f.ds.Config, _ = json.Marshal(cfg)
	require.NoError(t, f.dsRepo.Update(ctx, f.ds))
	require.Error(t, s.ValidateConnection(ctx, f.ds.ID))
	require.Zero(t, p.calls)
}

func TestGitRepoReadOnlyDeclaration(t *testing.T) {
	s, f, p, ctx := gitFixture(t)
	t.Setenv("SYSTEM_AES_KEY", "01234567890123456789012345678901")
	cfg, err := f.ds.ParseConfig()
	require.NoError(t, err)
	for _, value := range []any{nil, false, "true", 1} {
		credentials := map[string]any{"access_token": "synthetic"}
		if value != nil {
			credentials["read_only_confirmed"] = value
		}
		cfg.Credentials = credentials
		draft := *f.ds
		draft.ID = ""
		draft.Config, err = json.Marshal(cfg)
		require.NoError(t, err)
		_, err = s.CreateDataSource(ctx, &draft)
		require.ErrorContains(t, err, "read-only")
		require.ErrorContains(t, s.ValidateGitCredentials(ctx, f.ds.KnowledgeBaseID, cfg.Settings, credentials), "read-only")
		_, err = s.UpdateDataSourceCredentials(ctx, f.ds.ID, credentials)
		require.ErrorContains(t, err, "read-only")
		require.Zero(t, p.calls)
	}
	cfg.Credentials = map[string]any{"access_token": "synthetic", "read_only_confirmed": true}
	draft := *f.ds
	draft.ID = ""
	draft.Config, err = json.Marshal(cfg)
	require.NoError(t, err)
	saved, err := s.CreateDataSource(ctx, &draft)
	require.NoError(t, err)
	require.NotContains(t, string(saved.Config), "read_only_confirmed")
	require.NoError(t, s.ValidateConnection(ctx, saved.ID))
	rotated, err := s.UpdateDataSourceCredentials(ctx, saved.ID, map[string]any{"access_token": "replacement", "read_only_confirmed": true})
	require.NoError(t, err)
	require.NotContains(t, string(rotated.Config), "read_only_confirmed")
	require.NoError(t, s.ValidateConnection(ctx, saved.ID))
	require.Equal(t, 4, p.calls)
}

type snapshotProbe struct {
	GitSnapshotCache
	wait   func()
	token  string
	calls  int
	tenant uint64
	source string
}

func (p *snapshotProbe) WithSnapshot(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), use func(context.Context, string, string) error) error {
	p.calls++
	if p.wait != nil {
		p.wait()
	}
	cfg, err := load(ctx)
	if err != nil {
		return err
	}
	p.token, _ = cfg.Credentials["access_token"].(string)
	p.tenant = tenant
	p.source = source
	return use(ctx, "borrowed", "revision")
}
func TestGitRepoSnapshot(t *testing.T) {
	s, f, _, admin := gitFixture(t)
	p := new(snapshotProbe)
	s.gitCache = p
	id := f.ds.ID
	use := func(context.Context, string, string) error { return context.Canceled }
	for _, caller := range []types.Caller{{TenantID: 2, UserID: "u", Role: types.TenantRoleAdmin}, {TenantID: 1, UserID: "u", Role: types.TenantRoleViewer}} {
		require.Error(t, s.WithGitSnapshot(types.WithCaller(t.Context(), caller), id, use))
	}
	require.Zero(t, p.calls)
	require.ErrorIs(t, s.WithGitSnapshot(admin, id, use), context.Canceled)
	require.Equal(t, id, p.source)
	require.EqualValues(t, 1, p.tenant)
	cfg, _ := f.ds.ParseConfig()
	cfg.Settings["snapshot_authorized"] = false
	f.ds.Config, _ = json.Marshal(cfg)
	require.NoError(t, f.dsRepo.Update(admin, f.ds))
	require.Error(t, s.WithGitSnapshot(admin, id, use))
	require.Equal(t, 1, p.calls)
}

func TestGitRepoSnapshotReauthorization(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "01234567890123456789012345678901")
	s, f, _, ctx := gitFixture(t)
	id := f.ds.ID
	rotate := func(token string) {
		_, err := s.UpdateDataSourceCredentials(ctx, id, map[string]any{"access_token": token, "read_only_confirmed": true})
		require.NoError(t, err)
	}
	rotate("synthetic-first")
	p := &snapshotProbe{wait: func() { rotate("synthetic-next") }}
	s.gitCache = p
	uses := 0
	use := func(context.Context, string, string) error { uses++; return nil }
	require.NoError(t, s.WithGitSnapshot(ctx, id, use))
	require.Equal(t, "synthetic-next", p.token)
	p.wait = func() {
		cfg, err := f.ds.ParseConfig()
		require.NoError(t, err)
		cfg.Settings["snapshot_authorized"] = false
		f.ds.Config, err = json.Marshal(cfg)
		require.NoError(t, err)
		require.NoError(t, f.dsRepo.Update(ctx, f.ds))
	}
	require.Error(t, s.WithGitSnapshot(ctx, id, use))
	require.Equal(t, 1, uses)
}

func TestGitAutomaticDefaults(t *testing.T) {
	s, f, _, ctx := gitFixture(t)
	draft := *f.ds
	draft.ID = ""
	draft.Config = types.JSON(`{"type":"git_repo","settings":{"provider":"gitea","repo_url":"https://git.example.org/team/demo.git","branch":"main","snapshot_authorized":true},"git_sync":{"mode":"automatic","include":["docs/"],"authorized_by":"forged"}}`)
	created, err := s.CreateDataSource(ctx, &draft)
	require.NoError(t, err)
	cfg, err := created.ParseConfig()
	require.NoError(t, err)
	require.Equal(t, &types.GitSyncPolicy{Mode: "automatic", Include: []string{"docs/"}, Exclude: []string{}, AuthorizedBy: "u", Schedule: "0 */30 * * * *", SyncDeletions: new(true)}, cfg.GitSync)
	require.Empty(t, created.SyncSchedule)
	require.False(t, created.SyncDeletions)
	require.Zero(t, f.scheduler.EntryCount())
	legacy, err := s.GetDataSource(ctx, f.ds.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(f.ds.Config), string(legacy.Config))
}

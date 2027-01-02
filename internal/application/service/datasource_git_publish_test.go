package service

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type confirmedCache struct {
	*previewCache
	body       string
	reads      int
	beforeLoad func()
	readErr    error
}

func (c *confirmedCache) ReadConfirmed(ctx context.Context, tenant uint64, id string, load func(context.Context) (*types.DataSourceConfig, error), sha string, selected map[string]string, limit int64) (map[string][]byte, error) {
	if c.beforeLoad != nil {
		c.beforeLoad()
	}

	_, err := load(ctx)
	if c.readErr != nil {
		return nil, c.readErr
	}
	if err != nil || tenant != 1 && tenant != 7 || (sha != previewBlob && sha != c.head) || len(selected) == 0 || limit <= 0 {
		return nil, types.ErrGitPreviewInvalid
	}
	files := make(map[string][]byte, len(selected))
	for _, entry := range c.entries {
		if blob, ok := selected[entry.Path]; ok && blob == entry.BlobID {
			files[entry.Path] = []byte(c.body)
		}
	}
	if len(files) != len(selected) {
		return nil, types.ErrGitPreviewInvalid
	}
	c.reads++
	return files, nil
}

func (s *gitWriteStore) GetFile(context.Context, string) (io.ReadCloser, error) {
	if s.transient {
		s.transient = false
		return nil, io.ErrUnexpectedEOF
	}
	return io.NopCloser(strings.NewReader(s.body)), nil
}

type gitWriteStore struct {
	transient bool
	body      string
	interfaces.FileService
	beforeWrite func()
}

func (s *gitWriteStore) SaveFile(ctx context.Context, f *multipart.FileHeader, tenant uint64, id string) (string, error) {
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	return s.FileService.SaveFile(ctx, f, tenant, id)
}

type gitChunkKB struct {
	interfaces.KnowledgeBaseRepository
	kb *types.KnowledgeBase
}

func (r gitChunkKB) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	return r.kb, nil
}

func TestGitPublishQueue(t *testing.T) {
	for _, scenario := range []string{"disable_confirm", "disable_reselected", "disable_revoked", "disable_retry", "disable_rebuild", "disable_restore_failed", "disable_restore", "disable_changed", "disable_rename_failed", "third_generation", "third_paused", "third_mixed", "third_mixed_failed", "third_mixed_queries", "third_queries", "third_limit", "second_engine", "second_no_history", "second_multi", "second_busy", "second_key", "second_write_key", "second_unstarted", "second_root_key", "second_chain", "second_chain_revoke", "second_completion", "repreview_update", "repreview_update_changed", "retry_automatic", "retry_snapshot", "retry_enqueue", "retry_busy", "retry_busy_after", "retry_repreview", "retry_repreview_changed", "retry_repreview_edit", "retry_repreview_revoked", "target_snapshot", "target_moved", "target_changed", "target_modified_binding", "target_busy", "retry_update", "retry_edit", "retry_role", "retry_stale", "retry_edited_after", "edit_before_root", "subtask_stalled", "key_before_root", "index_stalled", "claim_transient", "recover_manual", "recover_long", "recover_queue", "recover_claim", "recover_transient", "recover_unstarted", "recover_legacy", "recover_tampered", "recover_submitted", "recover_processing", "recover_late", "recover_missing", "recover_done", "recover_revoked", "target_missing", "target_unhealthy", "delete_rollback", "question_auto", "question_regenerate_preview", "delete_all_preview", "delete_preview", "question_preview", "delete_write", "question_write", "question_complete", "clear_preview", "copy_preview", "copy_claim", "copy_write", "bounded", "success", "disabled", "disabled_write", "moved", "description", "auto_summary", "quota", "filename", "storage", "save_unknown", "tag", "tag_write", "auto_before", "auto_after", "auto_rollback", "auto_mixed", "auto_clear_write", "storage_update", "revoked", "empty", "edited", "version", "owner", "late", "failed", "updated", "automatic", "unchanged", "cross_repo", "key_wait", "key_revoked", "key_valid", "key_scoped", "index_pending", "missing_index"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx := memberPreviewFixture(t)
			db := f.db
			sql, err := gitTestMigrations(t)
			require.NoError(t, err)
			require.NoError(t, db.Exec(string(sql)).Error)
			require.NoError(t, db.Exec("DROP TABLE knowledges").Error)
			require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}, &types.Knowledge{}, &types.KnowledgeProcessingSpan{}, &types.KnowledgeTag{}, &types.KnowledgeTagRelation{}))
			if strings.HasPrefix(scenario, "question_") {
				require.NoError(t, db.Exec("DROP TABLE chunks").Error)
				require.NoError(t, db.AutoMigrate(&types.Chunk{}))
			}
			if strings.HasPrefix(scenario, "key_") {
				require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}))
				require.NoError(t, db.Exec(`INSERT INTO tenant_api_keys(id,tenant_id,name,key_hash,full_access) VALUES(7,1,'test','synthetic',true)`).Error)
				scope := types.TenantAPIKeyScope{KeyID: 7, FullAccess: true}
				if scenario == "key_scoped" {
					scope.FullAccess = false
					scope.Capabilities = types.StringArray{"manage_datasources"}
					scope.KnowledgeBaseIDs = types.StringArray{f.ds.KnowledgeBaseID}
					require.NoError(t, db.Exec("UPDATE tenant_api_keys SET full_access=false,capabilities=?,knowledge_base_ids=?", scope.Capabilities, scope.KnowledgeBaseIDs).Error)
				}
				ctx = types.WithTenantAPIKeyScope(ctx, scope)
			}
			q := make(chan *asynq.Task, 10)
			s.taskEnqueuer = syncScheduleRecorder{q}
			s.tenantRepo = &processSyncTenantRepo{tenant: &types.Tenant{ID: 1}}
			require.NoError(t, db.Exec("CREATE UNIQUE INDEX span_attempt ON knowledge_processing_spans(knowledge_id,attempt,span_id)").Error)
			h := newReplaceFileHarness(t)
			native := h.svc
			native.repo = repository.NewKnowledgeRepository(db)
			native.kbService = s.kbService
			native.tenantRepo = datasourceReplacementTenant{}
			native.chunkRepo = &datasourceReplacementChunks{}
			native.spanTracker = NewSpanTracker(repository.NewKnowledgeSpanRepository(db), db)
			storage := &gitWriteStore{FileService: h.store}
			native.fileSvc = storage
			s.knowledgeService = native
			cache := &confirmedCache{previewCache: &previewCache{}, body: "sample"}
			s.gitCache = cache
			if scenario == "storage" {
				native.fileSvc = nil
			}
			if scenario == "save_unknown" {
				h.store.saveErr = fmt.Errorf("storage acknowledgement lost")
			}
			if scenario == "quota" {
				s.tenantRepo = &processSyncTenantRepo{tenant: &types.Tenant{ID: 1, StorageQuota: 1, StorageUsed: 1}}
			}
			if scenario == "disabled_write" {
				storage.beforeWrite = func() { require.NoError(t, db.Exec("UPDATE users SET is_active=false").Error) }
			}
			if scenario == "key_wait" {
				cache.beforeLoad = func() { require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP").Error) }
			}
			copyNew := func() {
				require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,file_name,file_hash,channel,custom_metadata) VALUES ('manual',1,?,'other.md',?,'web','{}')`, f.ds.KnowledgeBaseID, fmt.Sprintf("%x", md5.Sum([]byte("new")))).Error)
			}
			if scenario == "automatic" {
				_, err = s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}})
				require.NoError(t, err)
			}
			run := func(body, blob string) *types.GitTaskView {
				cache.body = body
				cache.entries = []gitrepo.Entry{{Path: "a.md", BlobID: blob, Size: int64(len(body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(body)))}}
				if scenario == "filename" {
					cache.entries[0].Path = strings.Repeat("x", types.MaxNameRunes+1) + ".md"
				}
				var p *types.GitPreview
				var task *types.GitPreviewTask
				if scenario == "automatic" {
					task, err = s.SyncGitNow(ctx, f.ds.ID)
					require.NoError(t, err)
					p = &types.GitPreview{ID: task.PreviewID}
				} else {
					p, err = s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				}
				require.NoError(t, err)
				if body == "new" && strings.HasSuffix(scenario, "_preview") {
					require.Equal(t, types.GitConflict, p.Changes[0].Kind)
					reason := "manually_modified"
					if scenario == "copy_preview" {
						reason = "manual_copy"
					}
					require.Equal(t, reason, p.Changes[0].Reason)
					return nil
				}
				if task == nil {
					task, err = s.PublishGit(ctx, f.ds.ID, p.ID, false)
				}
				require.NoError(t, err)
				require.Equal(t, "queued", task.Status)
				again, err := s.PublishGit(ctx, f.ds.ID, p.ID, false)
				require.NoError(t, err)
				require.Equal(t, task.ID, again.ID)
				require.Len(t, q, 1)
				if scenario == "revoked" {
					require.NoError(t, repository.NewTenantMemberRepository(db).UpdateRole(ctx, "u", 1, types.TenantRoleViewer))
				}
				if scenario == "key_revoked" {
					require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP").Error)
				}
				if scenario == "disabled" {
					require.NoError(t, db.Exec("UPDATE users SET is_active=false").Error)
				}
				if scenario == "copy_claim" && body == "new" {
					copyNew()
				}
				if scenario == "bounded" {
					require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:no_payload", func(tx *gorm.DB) {
						query := strings.ToLower(tx.Statement.SQL.String())
						if strings.Contains(query, "git_previews") && (strings.Contains(query, "select *") || strings.Contains(query, "payload")) {
							t.Errorf("full preview after confirmation: %s", query)
						}
					}))
				}
				if scenario == "edit_before_root" {
					require.NoError(t, db.Exec(`CREATE TRIGGER edit_before_root AFTER INSERT ON knowledges BEGIN UPDATE knowledges SET title='manual',folder_path='manual' WHERE id=NEW.id; END`).Error)
				}
				if scenario == "key_before_root" {
					require.NoError(t, db.Exec(`CREATE TRIGGER revoke_before_root AFTER UPDATE OF status ON git_publish_results WHEN NEW.status='submitted' BEGIN UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP; END`).Error)
				}
				job := <-q
				if scenario == "claim_transient" {
					require.NoError(t, db.Exec(`CREATE TRIGGER reject_claim BEFORE INSERT ON git_publications BEGIN SELECT RAISE(ABORT,'temporary failure'); END`).Error)
					require.Error(t, s.ProcessGitPublication(t.Context(), job))
					var state string
					require.NoError(t, db.Table("git_publish_results").Select("status").Row().Scan(&state))
					require.Equal(t, "queued", state)
					require.NoError(t, db.Exec("DROP TRIGGER reject_claim").Error)
					require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
					require.NoError(t, s.RecoverGitPublications(ctx))
					require.Len(t, q, 1)
					job = <-q
				}
				if scenario == "recover_queue" || scenario == "recover_claim" {
					if scenario == "recover_claim" {
						store := s.dsRepo.(gitExecutorStore)
						scope, _, err := store.StartGitTask(ctx, task.ID, "queued", 0)
						require.NoError(t, err)
						_, err = store.ClaimGitPath(ctx, scope, task.ID, "a.md")
						require.NoError(t, err)
					}
					require.NoError(t, s.RecoverGitPublications(ctx))
					require.Empty(t, q)
					require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
					require.NoError(t, s.RecoverGitPublications(ctx))
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), job))
					require.Zero(t, cache.reads)
					job = <-q
				}
				require.NotContains(t, string(job.Payload()), "sample")
				require.NoError(t, s.ProcessGitPublication(t.Context(), job))
				require.NoError(t, s.ProcessGitPublication(t.Context(), job))
				if strings.HasPrefix(scenario, "disabled") {
					require.NoError(t, db.Exec("UPDATE users SET is_active=true").Error)
				}
				view, err := s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 10)
				if scenario == "revoked" {
					require.Error(t, err)
					require.Zero(t, cache.reads)
					return nil
				}
				require.NoError(t, err)
				require.Len(t, view.Results, 1)
				return view
			}
			retry := func(v *types.GitTaskView, interrupted bool) {
				t.Helper()
				data, err := json.Marshal(v)
				require.NoError(t, err)
				require.Contains(t, string(data), `"generation":`)
				require.Contains(t, string(data), `"ordinal":0`)
				require.Contains(t, string(data), `"retryable":true`)
				require.Contains(t, string(data), fmt.Sprintf(`"retrieval_interrupted":%t`, interrupted))
				_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation+1)
				require.Error(t, err)
				task, err := s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
				require.NoError(t, err)
				require.Equal(t, "queued", task.Status)
				_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
				require.Error(t, err)
				require.Len(t, q, 1)
				job := <-q
				if scenario == "target_missing" {
					store := s.dsRepo.(gitExecutorStore)
					scope, _, err := store.StartGitTask(ctx, task.ID, "queued", task.Generation)
					require.NoError(t, err)
					_, err = store.ClaimGitPath(ctx, scope, task.ID, "a.md")
					require.NoError(t, err)
					require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
					require.NoError(t, s.RecoverGitPublications(ctx))
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), job))
					job = <-q
				}
				require.NoError(t, s.ProcessGitPublication(t.Context(), job))
				require.NoError(t, s.ProcessGitPublication(t.Context(), job))
				view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
				require.NoError(t, err)
				r := view.Results[0]
				require.Equal(t, "processing", view.Status, "%+v", r)
				require.Equal(t, v.Results[0].PublishedSHA, r.PublishedSHA)
				if scenario == "failed" || scenario == "retry_update" || scenario == "target_unhealthy" || scenario == "retry_snapshot" || scenario == "target_snapshot" {
					require.Equal(t, v.Results[0].KnowledgeID, r.KnowledgeID)
					require.Equal(t, 2, r.Attempt)
				} else {
					require.NotEqual(t, v.Results[0].KnowledgeID, r.KnowledgeID)
				}
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled'").Error)
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done'").Error)
				require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: r.KnowledgeID, Attempt: r.Attempt, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
				require.NoError(t, db.Exec("UPDATE chunks SET index_status='ready'").Error)
				require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('b',1,?,?,0)", f.ds.KnowledgeBaseID, r.KnowledgeID).Error)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				view, err = s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, "completed", view.Status, "%+v", view.Results)
				var count int64
				require.NoError(t, db.Table("git_publish_attempts").Where("task_id=? AND status='failed' AND reason=?", v.ID, v.Results[0].Reason).Count(&count).Error)
				require.Positive(t, count)
			}
			retryReadFailure := func(v *types.GitTaskView, readErr error) *types.GitTaskView {
				t.Helper()
				cache.readErr = readErr
				_, err := s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
				require.NoError(t, err)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				require.Empty(t, q)
				cache.readErr = nil
				view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, v.Results[0].KnowledgeID, view.Results[0].KnowledgeID)
				if readErr == datasource.ErrGitPreviewRequired {
					require.Equal(t, "preview_required", view.Results[0].Reason)
					require.False(t, view.Results[0].Retryable)
				} else {
					require.Equal(t, "submission_failed", view.Results[0].Reason)
					require.True(t, view.Results[0].Retryable)
				}
				return view
			}
			repreview := func(v *types.GitTaskView) {
				t.Helper()
				v = retryReadFailure(v, datasource.ErrGitPreviewRequired)
				cache.head = strings.Repeat("d", 40)
				cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
					return gitrepo.ManifestResult{SHA: cache.head, Entries: cache.entries}
				}
				if scenario == "retry_repreview_edit" {
					require.NoError(t, db.Exec("UPDATE knowledges SET title='edited'").Error)
				}
				if scenario == "retry_repreview_revoked" {
					require.NoError(t, db.Exec("UPDATE users SET is_active=false").Error)
				}
				if strings.HasSuffix(scenario, "_changed") {
					cache.body = "latest"
					cache.entries[0].BlobID = strings.Repeat("b", 40)
					cache.entries[0].FileHash = fmt.Sprintf("%x", md5.Sum([]byte("latest")))
				}
				fresh, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				if scenario == "retry_repreview_edit" || scenario == "retry_repreview_revoked" {
					require.Equal(t, types.GitConflict, fresh.Changes[0].Kind)
					return
				}
				require.NotEqual(t, types.GitConflict, fresh.Changes[0].Kind)
				_, err = s.PublishGit(ctx, f.ds.ID, fresh.ID, false)
				require.NoError(t, err)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				view, err := s.GetGitTask(ctx, f.ds.ID, fresh.ID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, "processing", view.Status, "%+v", view.Results)
				if !strings.HasSuffix(scenario, "_changed") {
					require.Equal(t, v.Results[0].KnowledgeID, view.Results[0].KnowledgeID)
					require.Equal(t, 2, view.Results[0].Attempt)
				} else {
					require.NotEqual(t, v.Results[0].KnowledgeID, view.Results[0].KnowledgeID)
				}
				r := view.Results[0]
				require.Equal(t, v.Results[0].PublishedSHA, r.PublishedSHA)
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled' WHERE id=?", r.KnowledgeID).Error)
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done' WHERE knowledge_id=? AND attempt=?", r.KnowledgeID, r.Attempt).Error)
				require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: r.KnowledgeID, Attempt: r.Attempt, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
				require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('c',1,?,?,0)", f.ds.KnowledgeBaseID, r.KnowledgeID).Error)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				view, err = s.GetGitTask(ctx, f.ds.ID, fresh.ID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, "completed", view.Status, "%+v", view.Results)
				require.Equal(t, cache.head, view.Results[0].PublishedSHA)
				bindings, err := s.dsRepo.(GitBindingReader).ReadGitBindings(ctx, 1, f.ds.KnowledgeBaseID, f.ds.ID)
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				require.Equal(t, r.KnowledgeID, bindings[0].KnowledgeID)
				require.True(t, bindings[0].FingerprintVerified)
			}
			if strings.HasPrefix(scenario, "second_") || strings.HasPrefix(scenario, "third_") {
				baseCtx := ctx
				require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}))
				require.NoError(t, db.Exec(`INSERT INTO tenant_api_keys(id,tenant_id,name,key_hash,full_access) VALUES(7,1,'test','synthetic',true)`).Error)
				ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 7, FullAccess: true})
				cache.head = previewBlob
				cache.entries = []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob, FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body))), Size: int64(len(cache.body))}}
				if scenario == "third_mixed_queries" {
					for i := range 4 {
						e := cache.entries[0]
						e.Path = fmt.Sprintf("zz%d.md", i)
						cache.entries = append(cache.entries, e)
					}
				}
				if scenario == "second_multi" || scenario == "second_no_history" {
					other := cache.entries[0]
					other.Path = "b.md"
					cache.entries = append(cache.entries, other)
				}
				cache.scan = func(*gitrepo.Rules) gitrepo.ManifestResult {
					return gitrepo.ManifestResult{SHA: cache.head, Entries: cache.entries}
				}
				process := func() {
					t.Helper()
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				}
				view := func(pid string) *types.GitTaskView {
					t.Helper()
					v, err := s.GetGitTask(ctx, f.ds.ID, pid, 1, 10)
					require.NoError(t, err)
					return v
				}
				publish := func() *types.GitPreview {
					t.Helper()
					p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
					require.NoError(t, err)
					require.Len(t, p.Changes, len(cache.entries))
					for _, c := range p.Changes {
						require.NotEqual(t, types.GitConflict, c.Kind, "%+v", c)
					}
					_, err = s.PublishGit(ctx, f.ds.ID, p.ID, false)
					require.NoError(t, err)
					return p
				}
				failNative := func(pid string) *types.GitTaskView {
					t.Helper()
					require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed'").Error)
					require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='failed'").Error)
					process()
					v := view(pid)
					for _, r := range v.Results {
						require.Equal(t, "native_failed", r.Reason)
						require.True(t, r.Retryable)
					}
					return v
				}
				revoke := func() {
					require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=7").Error)
				}
				if scenario == "third_generation" {
					for i := 1; i <= 100; i++ {
						e := cache.entries[0]
						e.Path = fmt.Sprintf("b%03d.md", i)
						cache.entries = append(cache.entries, e)
					}
					cache.beforeLoad = func() {
						if cache.reads == 1 {
							require.Len(t, h.tasks.payloads, 100)
							require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed'").Error)
							require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='failed'").Error)
							cache.readErr = datasource.ErrGitPreviewRequired
						}
					}
				}
				first := publish()
				process()
				if scenario == "third_generation" {
					v := view(first.ID)
					require.Equal(t, "failed", v.Status)
					var history []struct {
						Generation int
						Reason     string
					}
					require.NoError(t, db.Table("git_publish_attempts").Select("generation,reason").Where("task_id=? AND status='failed'", v.ID).Order("ordinal").Find(&history).Error)
					require.Len(t, history, 101)
					require.Equal(t, "native_failed", history[0].Reason)
					require.Equal(t, "preview_required", history[100].Reason)
					for _, r := range history {
						require.Equal(t, v.Generation, r.Generation)
					}
					t.Logf("generation=%d native_failed=100 preview_required=1", v.Generation)
					require.NoError(t, db.Exec("UPDATE git_publish_attempts SET generation=generation+1 WHERE task_id=? AND ordinal=1 AND status='failed'", v.ID).Error)
					cache.beforeLoad = nil
					cache.readErr = nil
					cache.head = strings.Repeat("d", 40)
					p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
					require.NoError(t, err)
					require.Equal(t, v.ID, p.Changes[0].RecoveryTaskID)
					require.Equal(t, types.GitConflict, p.Changes[1].Kind)
					require.Equal(t, 100, p.Counts[types.GitAdded])
					return
				}
				if scenario == "second_completion" {
					id := view(first.ID).Results[0].KnowledgeID
					require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled'").Error)
					require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done'").Error)
					require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: id, Attempt: 1, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
					require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('a',1,?,?,0)", f.ds.KnowledgeBaseID, id).Error)
					revoked := false
					require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:revoke_during_poll", func(tx *gorm.DB) {
						if !revoked && strings.Contains(tx.Statement.SQL.String(), "task_id,ordinal,status,attempt,knowledge_id,previous_id") {
							revoked = true
							revoke()
						}
					}))
					process()
					require.True(t, revoked)
					v := view(first.ID)
					require.Equal(t, "failed", v.Status)
					require.Equal(t, "processing", v.Results[0].Status)
					require.Equal(t, "task_invalid", v.Results[0].Reason)
					require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=NULL").Error)
					_, err = s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "manual"}})
					require.NoError(t, err)
					require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
					require.NoError(t, s.RecoverGitPublications(ctx))
					process()
					require.Equal(t, "completed", view(first.ID).Status)
					require.Equal(t, 1, cache.reads)
					require.Len(t, h.tasks.payloads, 1)
					return
				}
				failed := failNative(first.ID)
				expired := retryReadFailure(failed, datasource.ErrGitPreviewRequired)
				for _, r := range expired.Results {
					require.False(t, r.Retryable)
				}
				ctx = baseCtx
				cache.head = strings.Repeat("d", 40)
				if scenario == "second_no_history" {
					require.NoError(t, db.Exec("DELETE FROM git_publish_attempts WHERE task_id=? AND ordinal=1 AND reason='native_failed'", expired.ID).Error)
					p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
					require.NoError(t, err)
					require.Equal(t, types.GitAdded, p.Changes[0].Kind)
					require.Equal(t, types.GitConflict, p.Changes[1].Kind)
					return
				}
				if scenario == "third_limit" {
					require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:overflow", func(tx *gorm.DB) {
						if strings.Contains(tx.Statement.SQL.String(), "r.task_id,r.knowledge_id,r.external_id") {
							rows := tx.Statement.ReflectValue
							rows.Grow(types.GitPreviewEntryLimit + 1)
							rows.SetLen(types.GitPreviewEntryLimit + 1)
						}
					}))
					_, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
					require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
					return
				}
				if scenario == "third_queries" {
					queries := 0
					require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:preview_queries", func(*gorm.DB) { queries++ }))
					require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:preview_rows", func(*gorm.DB) { queries++ }))
					counts := make(map[int]int)
					for depth := 1; depth <= 8; depth++ {
						cache.head = fmt.Sprintf("%040x", depth+1)
						queries = 0
						p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
						require.NoError(t, err)
						counts[depth] = queries
						require.NotEmpty(t, p.Changes[0].RecoveryTaskID)
						t.Logf("depth=%d queries=%d", depth, queries)
						if depth == 8 {
							break
						}
						_, err = s.PublishGit(ctx, f.ds.ID, p.ID, false)
						require.NoError(t, err)
						process()
						failedView := failNative(p.ID)
						retryReadFailure(failedView, datasource.ErrGitPreviewRequired)
					}
					require.LessOrEqual(t, counts[8]-counts[4], 2*(counts[4]-counts[2])+2)
					return
				}
				mixed := strings.HasPrefix(scenario, "third_mixed")
				if mixed {
					other := cache.entries[0]
					other.Path = "z.md"
					cache.entries = slices.Insert(cache.entries, 1, other)
				}
				if scenario == "second_root_key" || scenario == "second_unstarted" {
					cache.body = "changed"
					cache.entries[0] = gitrepo.Entry{Path: "a.md", BlobID: cache.head, Size: int64(len(cache.body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))}
					require.NoError(t, db.Exec(`INSERT INTO tenant_api_keys(id,tenant_id,name,key_hash,full_access) VALUES(8,1,'second','synthetic2',true)`).Error)
					ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 8, FullAccess: true})
					second := publish()
					require.Equal(t, expired.ID, second.Changes[0].RecoveryTaskID)
					if scenario == "second_unstarted" {
						process()
						r := view(second.ID).Results[0]
						require.Equal(t, "processing", r.Status)
						storage.body = cache.body
						require.NoError(t, db.Exec("DELETE FROM knowledge_processing_spans WHERE knowledge_id=?", r.KnowledgeID).Error)
						require.NoError(t, db.Exec("UPDATE knowledges SET updated_at=created_at WHERE id=?", r.KnowledgeID).Error)
						require.NoError(t, db.Exec("UPDATE git_publish_results SET attempt=0,status='submitted' WHERE task_id=?", r.TaskID).Error)
						require.NoError(t, db.Exec("DELETE FROM git_publish_attempts WHERE task_id=? AND status='processing'", r.TaskID).Error)
						process()
						require.Equal(t, "processing", view(second.ID).Results[0].Status)
						require.Len(t, h.tasks.payloads, 3)
						return
					}
					require.NoError(t, db.Exec(`CREATE TRIGGER revoke_old_before_root AFTER UPDATE OF status ON git_publish_results WHEN NEW.status='submitted' BEGIN UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=7; END`).Error)
					process()
					r := view(second.ID).Results[0]
					require.NotEmpty(t, r.KnowledgeID)
					require.NotEqual(t, failed.Results[0].KnowledgeID, r.KnowledgeID)
					require.Zero(t, r.Attempt)
					require.Len(t, h.tasks.payloads, 1)
					var roots int64
					require.NoError(t, db.Table("knowledge_processing_spans").Where("knowledge_id=? AND kind='root'", r.KnowledgeID).Count(&roots).Error)
					require.Zero(t, roots)
					return
				}
				second := publish()
				if scenario == "third_paused" || mixed {
					process()
					before := view(second.ID)
					complete := func(r types.GitPublishResult) {
						t.Helper()
						require.Equal(t, "processing", r.Status)
						require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled' WHERE id=?", r.KnowledgeID).Error)
						require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done' WHERE knowledge_id=? AND attempt=?", r.KnowledgeID, r.Attempt).Error)
						require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: r.KnowledgeID, Attempt: r.Attempt, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
						require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES(?,1,?,?,0)", uuid.NewString(), f.ds.KnowledgeBaseID, r.KnowledgeID).Error)
					}
					retryB := scenario == "third_mixed_failed" || scenario == "third_mixed_queries"
					for i, r := range before.Results {
						if retryB && i == 1 {
							require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed' WHERE id=?", r.KnowledgeID).Error)
							require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='failed' WHERE knowledge_id=? AND attempt=?", r.KnowledgeID, r.Attempt).Error)
							continue
						}
						complete(r)
					}
					revoke()
					process()
					if scenario == "third_mixed_queries" {
						queries := 0
						require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:history_auth", func(tx *gorm.DB) {
							if tx.Statement.Table == "tenant_api_keys" {
								queries++
							}
						}))
						paused := view(second.ID)
						require.True(t, paused.Results[1].Retryable)
						require.Equal(t, 1, queries)
						queries = 0
						_, err := s.RetryGit(ctx, f.ds.ID, second.ID, 1, paused.Generation)
						require.NoError(t, err)
						require.Equal(t, 1, queries)
						return
					}
					paused := view(second.ID)
					require.Empty(t, q)
					require.Equal(t, "processing", paused.Results[0].Status)
					require.Equal(t, "task_invalid", paused.Results[0].Reason)
					if scenario == "third_mixed" {
						require.Equal(t, "completed", paused.Results[1].Status)
						require.Equal(t, "partial", paused.Status)
					}
					scan := func() {
						t.Helper()
						require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00' WHERE task_id=?", paused.ID).Error)
						require.NoError(t, s.RecoverGitPublications(ctx))
					}
					for range 2 {
						scan()
						require.Empty(t, q)
						require.Equal(t, paused.Generation, view(second.ID).Generation)
					}
					expected := before.Results
					reads, writes := 2, 1+len(expected)
					if retryB {
						require.Equal(t, "failed", paused.Status)
						require.Equal(t, "native_failed", paused.Results[1].Reason)
						require.False(t, paused.Results[0].Retryable)
						blocked := func() {
							t.Helper()
							require.False(t, view(second.ID).Results[1].Retryable)
							_, err := s.RetryGit(ctx, f.ds.ID, second.ID, 1, paused.Generation)
							require.Error(t, err)
							require.Empty(t, q)
						}
						require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=NULL WHERE id=7").Error)
						blocked()
						revoke()
						for _, status := range []string{"queued", "submitted", "processing"} {
							require.NoError(t, db.Exec("UPDATE git_publish_results SET status=?,reason='' WHERE task_id=? AND ordinal=0", status, paused.ID).Error)
							blocked()
						}
						require.NoError(t, db.Exec("UPDATE git_publish_results SET reason='task_invalid' WHERE task_id=? AND ordinal=0", paused.ID).Error)
						require.NotEmpty(t, paused.Results[0].IntentID)
						require.NoError(t, db.Exec("UPDATE git_publish_results SET intent_id='mismatch' WHERE task_id=? AND ordinal=0", paused.ID).Error)
						blocked()
						require.NoError(t, db.Exec("UPDATE git_publish_results SET intent_id=? WHERE task_id=? AND ordinal=0", paused.Results[0].IntentID, paused.ID).Error)
						if !paused.Results[1].Retryable {
							t.Error("GET B retryable=false")
						}
						_, err = s.RetryGit(ctx, f.ds.ID, second.ID, 1, paused.Generation)
						require.NoError(t, err, "POST B")
						process()
						retried := view(second.ID)
						require.Equal(t, "processing", retried.Status)
						b := retried.Results[1]
						require.Equal(t, before.Results[1].KnowledgeID, b.KnowledgeID)
						require.Equal(t, before.Results[1].Attempt+1, b.Attempt)
						complete(b)
						process()
						partial := view(second.ID)
						require.Equal(t, "partial", partial.Status)
						require.Equal(t, "completed", partial.Results[1].Status)
						require.Equal(t, paused.Results[0], partial.Results[0])
						scan()
						require.Empty(t, q)
						expected[1] = b
						reads++
						writes++
					}
					require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=NULL").Error)
					scan()
					process()
					after := view(second.ID)
					require.Equal(t, "completed", after.Status)
					require.Equal(t, reads, cache.reads)
					require.Len(t, h.tasks.payloads, writes)
					for i, r := range after.Results {
						require.Equal(t, expected[i].KnowledgeID, r.KnowledgeID)
						require.Equal(t, expected[i].Attempt, r.Attempt)
						require.Equal(t, "completed", r.Status)
					}
					return
				}
				if scenario == "second_engine" {
					kb := s.kbService.(*processSyncKBService).kb
					kb.ChunkingConfig.ParserEngineRules = []types.ParserEngineRule{{FileTypes: []string{"md"}, Engine: "builtin"}}
					native.documentReader = nil
					process()
					v := view(second.ID)
					require.Equal(t, "submission_failed", v.Results[0].Reason)
					require.True(t, v.Results[0].Retryable)
					require.Len(t, h.tasks.payloads, 1)
					kb.ChunkingConfig.ParserEngineRules = nil
					_, err = s.RetryGit(ctx, f.ds.ID, second.ID, 0, v.Generation)
					require.NoError(t, err)
				}
				if scenario == "second_busy" {
					require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision,index_status) VALUES('a',1,?,?,0,'processing')", f.ds.KnowledgeBaseID, failed.Results[0].KnowledgeID).Error)
					process()
					v := view(second.ID)
					require.Equal(t, "submission_failed", v.Results[0].Reason)
					require.False(t, v.Results[0].Retryable)
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='failed'").Error)
					v = view(second.ID)
					require.True(t, v.Results[0].Retryable)
					_, err = s.RetryGit(ctx, f.ds.ID, second.ID, 0, v.Generation)
					require.NoError(t, err)
				}
				process()
				v := view(second.ID)
				for i, r := range v.Results {
					require.Equal(t, failed.Results[i].KnowledgeID, r.KnowledgeID)
					require.Equal(t, 2, r.Attempt)
					require.Equal(t, "processing", r.Status)
				}
				if scenario == "second_busy" || scenario == "second_multi" || scenario == "second_engine" {
					return
				}
				v = failNative(second.ID)
				if scenario == "second_chain" || scenario == "second_chain_revoke" {
					retryReadFailure(v, datasource.ErrGitPreviewRequired)
					cache.head = strings.Repeat("e", 40)
					if scenario == "second_chain_revoke" {
						revoke()
						p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
						require.NoError(t, err)
						require.Equal(t, types.GitConflict, p.Changes[0].Kind)
						return
					}
					third := publish()
					process()
					last := view(third.ID)
					require.Equal(t, "processing", last.Status)
					require.Equal(t, 3, last.Results[0].Attempt)
					require.Equal(t, failed.Results[0].KnowledgeID, last.Results[0].KnowledgeID)
					id := last.Results[0].KnowledgeID
					require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled'").Error)
					require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done' WHERE attempt=3").Error)
					require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: id, Attempt: 3, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
					require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('a',1,?,?,0)", f.ds.KnowledgeBaseID, id).Error)
					process()
					last = view(third.ID)
					require.Equal(t, "completed", last.Status)
					require.Equal(t, cache.head, last.Results[0].PublishedSHA)
					return
				}
				if scenario == "second_key" {
					revoke()
					require.False(t, view(second.ID).Results[0].Retryable)
					_, err = s.RetryGit(ctx, f.ds.ID, second.ID, 0, v.Generation)
					require.Error(t, err)
					require.Empty(t, q)
					return
				}
				_, err = s.RetryGit(ctx, f.ds.ID, second.ID, 0, v.Generation)
				require.NoError(t, err)
				revoke()
				process()
				require.Len(t, h.tasks.payloads, 2)
				require.Empty(t, q)
				return
			}
			body := "sample"
			if scenario == "empty" {
				body = ""
			}
			v := run(body, previewBlob)
			if strings.HasPrefix(scenario, "disabled") {
				require.Empty(t, h.tasks.payloads)
				require.Equal(t, "failed", v.Status)
				if scenario == "disabled" {
					require.Zero(t, cache.reads)
				}
				return
			}
			if scenario == "quota" || scenario == "filename" || scenario == "storage" || scenario == "save_unknown" {
				require.Empty(t, h.tasks.payloads)
				var n int64
				require.NoError(t, db.Table("git_publications").Where("intent_id<>''").Count(&n).Error)
				if scenario == "save_unknown" {
					require.EqualValues(t, 1, n)
					require.Equal(t, "uncertain", v.Results[0].Status)
					require.Equal(t, "write_unverified", v.Results[0].Reason)
					for range 2 {
						require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
						require.NoError(t, s.RecoverGitPublications(ctx))
						require.Empty(t, q)
						var task types.GitPreviewTask
						require.NoError(t, db.Where("id=?", v.ID).Take(&task).Error)
						require.Equal(t, v.Generation, task.Generation)
						require.NoError(t, db.Table("git_publications").Where("task_id=? AND intent_id<>''", v.ID).Count(&n).Error)
						require.EqualValues(t, 1, n)
					}
					return
				}
				require.Zero(t, n)
				require.Equal(t, "write_rejected", v.Results[0].Reason)
				require.Equal(t, "failed", v.Results[0].Status)
				if scenario == "storage" {
					native.fileSvc = storage
					retry(v, false)
				}
				return
			}
			if scenario == "revoked" {
				return
			}
			if scenario == "key_before_root" || scenario == "edit_before_root" {
				require.Empty(t, h.tasks.payloads)
				var n int64
				require.NoError(t, db.Table("knowledge_processing_spans").Count(&n).Error)
				require.Zero(t, n)
				require.Empty(t, v.Results[0].PublishedSHA)
				return
			}
			if scenario == "key_wait" || scenario == "key_revoked" {
				require.Zero(t, cache.reads)
				require.Equal(t, "failed", v.Status)
				return
			}
			if scenario == "empty" {
				require.Equal(t, "invalid_content", v.Results[0].Reason)
				return
			}
			require.Equal(t, "processing", v.Status, "%+v", v.Results)
			require.Len(t, q, 1)
			id := v.Results[0].KnowledgeID
			require.NotEmpty(t, id)
			if strings.HasPrefix(scenario, "recover_") && scenario != "recover_queue" && scenario != "recover_claim" && scenario != "recover_done" {
				old := <-q
				if scenario == "recover_long" {
					require.NoError(t, db.Exec("UPDATE git_preview_tasks SET created_at='2000-01-01 00:00:00'").Error)
				}
				if scenario != "recover_processing" && scenario != "recover_revoked" {
					require.NoError(t, db.Exec("UPDATE git_publish_results SET status='submitted'").Error)
					require.NoError(t, db.Exec("DELETE FROM git_publish_attempts WHERE status='processing'").Error)
				}
				if scenario == "recover_transient" || scenario == "recover_unstarted" || scenario == "recover_legacy" || scenario == "recover_tampered" {
					require.NoError(t, db.Exec("UPDATE knowledges SET updated_at=created_at").Error)
					storage.body = cache.body
					if scenario == "recover_transient" {
						storage.transient = true
					}
					if scenario == "recover_tampered" {
						storage.body = "wrong"
					}
					require.NoError(t, db.Exec("UPDATE git_publish_results SET attempt=0").Error)
					require.NoError(t, db.Exec("DELETE FROM knowledge_processing_spans").Error)
					if scenario == "recover_legacy" {
						require.NoError(t, db.Exec("UPDATE knowledges SET created_at='2026-01-01 00:00:00.000001', updated_at='2026-01-01 00:00:00.000002'").Error)
						require.NoError(t, db.Exec("UPDATE git_publish_attempts SET recorded_at='2026-01-01 00:00:00.000003'").Error)
						require.NoError(t, db.Exec("UPDATE git_publish_results SET status='uncertain',reason='completion_unverified'").Error)
						require.NoError(t, db.Exec("UPDATE git_preview_tasks SET status='partial'").Error)
						view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
						require.NoError(t, err)
						require.True(t, view.Results[0].Retryable)
						_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, view.Generation)
						require.NoError(t, err)
						_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, view.Generation)
						require.Error(t, err)
						require.Len(t, q, 1)
						require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					} else {
						require.NoError(t, db.Exec("UPDATE git_preview_tasks SET status='running'").Error)
						require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
						require.NoError(t, s.RecoverGitPublications(ctx))
						require.Len(t, q, 1)
						require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					}
					require.NoError(t, s.ProcessGitPublication(t.Context(), old))
					view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
					require.NoError(t, err)
					require.Equal(t, id, view.Results[0].KnowledgeID)
					require.Equal(t, 1, h.store.saved)
					if scenario == "recover_tampered" {
						require.Equal(t, "uncertain", view.Results[0].Status)
						require.Empty(t, q)
						return
					}
					require.Equal(t, "processing", view.Results[0].Status)
					require.Equal(t, 1, view.Results[0].Attempt)
					require.Len(t, q, 1)
				} else {
					if scenario == "recover_manual" {
						require.NoError(t, db.Exec("UPDATE git_publish_results SET attempt=0").Error)
						require.NoError(t, db.Exec("DELETE FROM knowledge_processing_spans").Error)
						_, n, err := native.tracker().OpenAttempt(ctx, id, "")
						require.NoError(t, err)
						require.Equal(t, 1, n)
					}
					if scenario == "recover_late" {
						require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET attempt=2").Error)
					}
					if scenario == "recover_missing" {
						require.NoError(t, db.Exec("DELETE FROM knowledge_processing_spans").Error)
					}
					if scenario == "recover_revoked" {
						require.NoError(t, db.Exec("UPDATE users SET is_active=false").Error)
					}
					require.NoError(t, db.Exec("UPDATE git_preview_tasks SET status='running'").Error)
					require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
					require.NoError(t, s.RecoverGitPublications(ctx))
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), old))
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					require.Equal(t, 1, cache.reads)
					var state string
					require.NoError(t, db.Table("git_publish_results").Select("status").Row().Scan(&state))
					if scenario == "recover_manual" || scenario == "recover_late" || scenario == "recover_missing" {
						require.Equal(t, "uncertain", state)
						require.Empty(t, q)
						return
					}
					if scenario == "recover_revoked" {
						require.Equal(t, "processing", state)
						require.Empty(t, q)
						require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
						require.NoError(t, s.RecoverGitPublications(ctx))
						require.Empty(t, q)
						require.NoError(t, db.Exec("UPDATE users SET is_active=true").Error)
						_, err = s.ConfigureGitSync(ctx, f.ds.ID, types.GitSyncSettings{Branch: "main", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "manual"}})
						require.NoError(t, err)
						require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
						require.NoError(t, s.RecoverGitPublications(ctx))
						require.Len(t, q, 1)
						require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
						require.Equal(t, 1, cache.reads)
					}
					require.Len(t, q, 1)
				}
			}
			require.Contains(t, v.Results[0].SourceURL, "/src/commit/"+previewBlob+"/a.md")
			require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled'").Error)
			require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('a',1,?,?,0)", f.ds.KnowledgeBaseID, id).Error)
			require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done'").Error)
			require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: id, Attempt: 1, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
			edit := func() {
				kb, err := s.kbService.GetKnowledgeBaseByID(ctx, f.ds.KnowledgeBaseID)
				require.NoError(t, err)
				granted, err := access.WithKBTaskWrite(ctx, kb, 1)
				require.NoError(t, err)
				chunks := chunkService{chunkRepository: repository.NewChunkRepository(db), knowledgeRepo: native.repo, kbRepository: gitChunkKB{kb: kb}}
				if scenario == "question_regenerate_preview" {
					require.NoError(t, db.Exec("UPDATE chunks SET chunk_type='text',metadata=? WHERE id='a'", `{"generated_questions":[{"id":"previous","question":"old?"}]}`).Error)
					kb.SummaryModelID = "summary"
					native.modelService = &questionSelectionModels{}
					native.chunkRepo = chunks.chunkRepository
					_, err = native.RegenerateChunkQuestions(granted, "a")
					require.NoError(t, err)
					return
				}
				if scenario == "delete_all_preview" {
					require.ErrorContains(t, chunks.DeleteChunksByKnowledgeID(granted, id), "Git")
					require.NoError(t, db.Exec("UPDATE chunks SET content_revision=1").Error)
					return
				}
				if strings.HasPrefix(scenario, "delete_") {
					require.ErrorContains(t, chunks.DeleteChunk(granted, "a"), "Git")
					content := "edit"
					_, err = chunks.UpdateDocumentChunk(granted, "a", &content, nil, nil)
					require.ErrorContains(t, err, "Git")
					require.NoError(t, db.Exec("UPDATE chunks SET content_revision=1").Error)
					return
				}
				_, err = chunks.UpsertGeneratedQuestion(granted, "a", "", "manual?")
				require.NoError(t, err)
			}
			if scenario == "delete_rollback" {
				require.NoError(t, db.Exec(`CREATE TRIGGER reject_marker BEFORE UPDATE OF chunks_manually_edited ON git_publish_results BEGIN SELECT RAISE(ABORT,'reject marker'); END`).Error)
				k, err := native.repo.GetKnowledgeByID(ctx, 1, id)
				require.NoError(t, err)
				repo := repository.NewChunkRepository(db)
				require.ErrorContains(t, repo.DeleteChunk(repository.WithManualChunkEdit(ctx, k), 1, "a"), "reject marker")
				_, err = repo.GetChunkByID(ctx, 1, "a")
				require.NoError(t, err)
			}
			if scenario == "question_auto" {
				repo := repository.NewChunkRepository(db)
				chunk, err := repo.GetChunkByID(ctx, 1, "a")
				require.NoError(t, err)
				require.NoError(t, chunk.SetDocumentMetadata(&types.DocumentChunkMetadata{GeneratedQuestions: []types.GeneratedQuestion{{ID: "auto", Question: "generated?"}}}))
				require.NoError(t, repo.UpdateChunk(ctx, chunk))
			}
			if scenario == "question_complete" {
				edit()
			}
			if scenario == "subtask_stalled" {
				require.NoError(t, db.Exec("UPDATE knowledges SET pending_subtasks_count=1,updated_at='2000-01-01 00:00:00'").Error)
			}
			if scenario == "index_stalled" {
				require.NoError(t, db.Exec("UPDATE knowledges SET updated_at='2000-01-01 00:00:00'").Error)
			}
			if scenario == "index_pending" || scenario == "index_stalled" {
				require.NoError(t, db.Exec("UPDATE chunks SET index_status='processing'").Error)
			}
			if scenario == "missing_index" {
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='skipped' WHERE kind='stage'").Error)
			}
			if scenario == "late" {
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET attempt=2").Error)
			}
			if scenario == "failed" || strings.HasPrefix(scenario, "retry_") && scenario != "retry_update" {
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed'").Error)
			}
			if scenario == "moved" {
				n, err := native.repo.UpdateKnowledgeFolderPath(ctx, 1, f.ds.KnowledgeBaseID, []string{id}, "manual")
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
			}
			switch scenario {
			case "auto_before", "auto_after", "auto_rollback", "auto_mixed", "auto_clear_write":
				require.NoError(t, db.Create(&types.KnowledgeTag{ID: "tag-a", Name: "HR", TenantID: 1, KnowledgeBaseID: f.ds.KnowledgeBaseID}).Error)
				if scenario == "auto_mixed" {
					require.NoError(t, db.Create(&types.KnowledgeTag{ID: "manual", Name: "Manual", TenantID: 1, KnowledgeBaseID: f.ds.KnowledgeBaseID}).Error)
					require.NoError(t, native.repo.SetKnowledgeTags(ctx, id, []string{"manual"}))
				}
				if scenario != "auto_after" {
					runGitAutoTag(t, native.repo, f.ds.KnowledgeBaseID, id)
				}
			}
			if scenario == "auto_mixed" {
				tags, err := native.repo.GetKnowledgeTags(ctx, []string{id})
				require.NoError(t, err)
				require.Len(t, tags[id], 2)
			}
			if scenario == "auto_rollback" {
				require.NoError(t, db.Exec(`CREATE TRIGGER reject_manual BEFORE INSERT ON knowledge_tag_relations WHEN NEW.tag_id='manual' BEGIN SELECT RAISE(ABORT, 'reject manual'); END`).Error)
				require.ErrorContains(t, native.repo.SetKnowledgeTags(ctx, id, []string{"manual"}), "reject manual")
				tags, err := native.repo.GetKnowledgeTags(ctx, []string{id})
				require.NoError(t, err)
				require.Len(t, tags[id], 1)
				require.Equal(t, "tag-a", tags[id][0].ID)
			}
			if scenario == "tag" {
				require.NoError(t, native.repo.SetKnowledgeTags(ctx, id, []string{"manual"}))
			}
			if scenario == "auto_summary" {
				require.NoError(t, db.Exec("UPDATE knowledges SET description='generated', summary_status='completed'").Error)
			}
			if scenario == "description" {
				kb, err := s.kbService.GetKnowledgeBaseByID(ctx, f.ds.KnowledgeBaseID)
				require.NoError(t, err)
				granted, err := access.WithKBTaskWrite(ctx, kb, 1)
				require.NoError(t, err)
				require.NoError(t, native.UpdateKnowledge(granted, &types.Knowledge{ID: id, DescriptionSpecified: true, Description: "manual"}))
			}
			poll := <-q
			if scenario == "failed" {
				require.NoError(t, db.Exec(`CREATE TRIGGER reject_failure BEFORE INSERT ON git_publish_attempts WHEN NEW.status='failed' BEGIN SELECT RAISE(ABORT,'temporary failure'); END`).Error)
				failure := s.ProcessGitPublication(t.Context(), poll)
				var count int64
				require.NoError(t, db.Table("git_publications").Where("intent_id<>''").Count(&count).Error)
				require.EqualValues(t, 1, count)
				require.Error(t, failure)
				require.NoError(t, db.Exec("DROP TRIGGER reject_failure").Error)
				require.NoError(t, db.Exec("UPDATE git_recovery SET lease_until='2000-01-01 00:00:00'").Error)
				require.NoError(t, s.RecoverGitPublications(ctx))
				require.Len(t, q, 1)
				poll = <-q
			}
			require.NoError(t, s.ProcessGitPublication(t.Context(), poll))
			require.NoError(t, s.ProcessGitPublication(t.Context(), poll))
			v, err = s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
			require.NoError(t, err)
			if scenario == "question_complete" || scenario == "moved" || scenario == "description" || scenario == "tag" || scenario == "auto_mixed" {
				require.Empty(t, v.Results[0].PublishedSHA)
				require.Equal(t, "uncertain", v.Results[0].Status)
				require.Equal(t, "manually_modified", v.Results[0].Reason)
				return
			}
			if scenario == "index_stalled" || scenario == "subtask_stalled" {
				require.Equal(t, "uncertain", v.Results[0].Status)
				require.Empty(t, q)
				return
			}
			if scenario == "index_pending" {
				require.Equal(t, "processing", v.Status)
				require.Len(t, q, 1)
				return
			}
			if strings.HasPrefix(scenario, "retry_") && scenario != "retry_update" {
				require.Equal(t, "native_failed", v.Results[0].Reason)
				switch scenario {
				case "retry_automatic":
					require.NoError(t, s.CheckGitSchedules(t.Context(), time.Now().Add(time.Minute)))
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
					require.NoError(t, err)
					require.Equal(t, "processing", view.Status)
					require.Equal(t, 2, view.Results[0].Attempt)
					require.Equal(t, v.Results[0].KnowledgeID, view.Results[0].KnowledgeID)
					return
				case "retry_snapshot":
					v = retryReadFailure(v, fmt.Errorf("synthetic snapshot error"))
					retry(v, false)
					return
				case "retry_busy":
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='processing'").Error)
				case "retry_busy_after":
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.NoError(t, err)
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='processing'").Error)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					require.Len(t, h.tasks.payloads, 1)
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='failed'").Error)
					view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
					require.NoError(t, err)
					require.True(t, view.Results[0].Retryable)
					return
				case "retry_enqueue":
					h.tasks.err = fmt.Errorf("synthetic enqueue failure")
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.NoError(t, err)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					var root types.KnowledgeProcessingSpan
					require.NoError(t, db.Where("knowledge_id=? AND attempt=2 AND kind='root'", id).Take(&root).Error)
					require.Equal(t, "failed", root.Status)
					require.NotNil(t, root.FinishedAt)
					view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
					require.NoError(t, err)
					require.True(t, view.Results[0].Retryable)
					return
				case "retry_repreview", "retry_repreview_changed", "retry_repreview_edit", "retry_repreview_revoked":
					repreview(v)
					return
				case "retry_edit":
					require.NoError(t, native.repo.SetKnowledgeTags(ctx, id, []string{"manual"}))
				case "retry_stale":
					require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET attempt=3").Error)
				case "retry_role":
					require.NoError(t, repository.NewTenantMemberRepository(db).UpdateRole(ctx, "u", 1, types.TenantRoleViewer))
				case "retry_edited_after":
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.NoError(t, err)
					require.NoError(t, db.Exec("UPDATE knowledges SET title='edited'").Error)
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					require.Empty(t, q)
					require.Len(t, h.tasks.payloads, 1)
					return
				}
				_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
				require.Error(t, err)
				require.Empty(t, q)
				if scenario != "retry_role" {
					view, err := s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
					require.NoError(t, err)
					require.False(t, view.Results[0].Retryable)
				}
				return
			}
			if scenario == "failed" {
				require.Equal(t, "native_failed", v.Results[0].Reason)
				retry(v, false)
			}
			if scenario == "late" || scenario == "failed" || scenario == "missing_index" {
				require.Equal(t, "failed", v.Status)
				return
			}
			require.Equal(t, "completed", v.Status, "%+v", v.Results)
			require.Equal(t, "completed", v.Results[0].Status)
			if strings.HasPrefix(scenario, "recover_") {
				if scenario == "recover_done" {
					require.NoError(t, db.Exec("UPDATE git_preview_tasks SET status='running'").Error)
					require.NoError(t, db.Exec("DELETE FROM git_recovery").Error)
					require.NoError(t, db.Exec("UPDATE git_preview_tasks SET created_at='2000-01-01 00:00:00'").Error)
					require.NoError(t, s.RecoverGitPublications(ctx))
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				}
				var count int64
				require.NoError(t, db.Table("knowledges").Count(&count).Error)
				require.EqualValues(t, 1, count)
				require.NoError(t, db.Table("git_bindings").Where("knowledge_id=? AND version=1", id).Count(&count).Error)
				require.EqualValues(t, 1, count)
				require.Equal(t, 1, cache.reads)
				require.Equal(t, 1, v.Results[0].Attempt)
				require.NoError(t, db.Table("git_preview_tasks").Where("status='completed'").Count(&count).Error)
				require.EqualValues(t, 1, count)
				return
			}
			if scenario == "disable_rename_failed" {
				cache.entries[0].Path = "renamed.md"
				cache.body = "renamed with changes"
				cache.entries[0].BlobID = strings.Repeat("f", 40)
				cache.entries[0].FileHash = fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))
				cache.entries[0].Size = int64(len(cache.body))
				renamed, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				require.Equal(t, 1, renamed.Counts[types.GitPendingDisable])
				_, err = s.PublishGit(ctx, f.ds.ID, renamed.ID, true)
				require.NoError(t, err)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed' WHERE id<>?", id).Error)
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='failed' WHERE knowledge_id<>?", id).Error)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				failed, err := s.GetGitTask(ctx, f.ds.ID, renamed.ID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, "native_failed", failed.Results[1].Reason)
				fresh, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				require.False(t, fresh.CanDisable())
				_, err = s.DisableGit(ctx, f.ds.ID, fresh.ID, []string{"a.md"})
				require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
				var enabled int64
				require.NoError(t, db.Table("knowledges").Where("id=? AND enable_status='enabled' AND deleted_at IS NULL", id).Count(&enabled).Error)
				require.EqualValues(t, 1, enabled)
				return
			}
			if scenario == "disable_reselected" || scenario == "disable_revoked" {
				entry := cache.entries[0]
				testGitDisableConfirm(t, s, f, ctx, cache.previewCache, id)
				cache.err = nil
				if scenario == "disable_reselected" {
					cache.entries = []gitrepo.Entry{entry}
				} else {
					require.NoError(t, db.Exec("UPDATE users SET is_active=false").Error)
				}
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				var n int64
				require.NoError(t, db.Table("git_disable_items").Where("knowledge_id=? AND status='failed' AND disabled_at IS NULL", id).Count(&n).Error)
				require.EqualValues(t, 1, n)
				require.NoError(t, db.Table("knowledges").Where("id=? AND enable_status='enabled'", id).Count(&n).Error)
				require.EqualValues(t, 1, n)
				if scenario == "disable_reselected" {
					require.NoError(t, db.Exec("UPDATE git_preview_tasks SET status='partial' WHERE id=?", v.ID).Error)
					failed, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
					require.NoError(t, err)
					require.Equal(t, v.PreviewID, failed.PreviousFailedPreviewID)
					fresh, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
					require.NoError(t, err)
					_, err = s.PublishGit(ctx, f.ds.ID, fresh.ID, true)
					require.NoError(t, err)
					latest, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
					require.NoError(t, err)
					require.Equal(t, fresh.ID, latest.PreviewID)
					require.Equal(t, failed.PreviewID, latest.PreviousFailedPreviewID)
					history, err := s.GetGitTask(ctx, f.ds.ID, latest.PreviousFailedPreviewID, 1, 10)
					require.NoError(t, err)
					require.Equal(t, v.PreviewID, history.PreviousFailedPreviewID)
				}
				return
			}
			if scenario == "disable_retry" {
				testGitDisableConfirm(t, s, f, ctx, cache.previewCache, id)
				require.Len(t, q, 1)
				lost := <-q
				require.NoError(t, s.RecoverGitPublications(t.Context()))
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				failed, err := s.GetGitTask(ctx, f.ds.ID, "", 1, 10)
				require.NoError(t, err)
				require.Equal(t, types.GitDisableTaskVersion, failed.PublicationVersion)
				pid := failed.PreviewID
				other := types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "other", Role: types.TenantRoleAdmin})
				for _, preview := range []string{"", pid} {
					_, err := s.GetGitTask(other, f.ds.ID, preview, 1, 10)
					require.Error(t, err)
				}
				require.Equal(t, "failed", failed.Status)
				require.True(t, failed.Results[0].Retryable)
				cache.err = nil
				task, err := s.RetryGit(ctx, f.ds.ID, pid, 0, failed.Generation)
				require.NoError(t, err)
				require.Greater(t, task.Generation, failed.Generation)
				_, err = s.RetryGit(ctx, f.ds.ID, pid, 0, failed.Generation)
				require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
				require.NoError(t, s.ProcessGitPublication(t.Context(), lost))
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				done, err := s.GetGitTask(ctx, f.ds.ID, pid, 1, 10)
				require.NoError(t, err)
				require.Equal(t, "completed", done.Status)
				require.Equal(t, "disabled", done.Results[0].Status)
				require.Equal(t, id, done.Results[0].KnowledgeID)
				return
			}
			if scenario == "disable_rebuild" || scenario == "disable_restore" || scenario == "disable_changed" || scenario == "disable_restore_failed" {
				original := cache.entries[0]
				testGitDisableConfirm(t, s, f, ctx, cache.previewCache, id)
				cache.err = nil
				require.Len(t, q, 1)
				job := <-q
				require.NoError(t, s.ProcessGitPublication(t.Context(), job))
				check := func(status string) {
					t.Helper()
					var n int64
					require.NoError(t, db.Table("knowledges").Where("id=? AND enable_status=?", id, status).Count(&n).Error)
					require.EqualValues(t, 1, n)
				}
				check("disabled")
				empty, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				require.Empty(t, empty.Changes)
				if scenario == "disable_rebuild" {
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='failed' WHERE knowledge_id=?", id).Error)
				} else if scenario != "disable_restore" {
					cache.body = "new body"
					original.BlobID = strings.Repeat("d", 40)
					original.FileHash = fmt.Sprintf("%x", md5.Sum([]byte(cache.body)))
					original.Size = int64(len(cache.body))
				}
				cache.entries = []gitrepo.Entry{original}
				fresh, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				require.Equal(t, "restore", fresh.Changes[0].Reason)
				if scenario == "disable_restore" {
					require.Equal(t, "restore", fresh.Changes[0].Kind)
					require.NoError(t, db.Exec("UPDATE chunks SET content_revision=1 WHERE knowledge_id=?", id).Error)
					_, err = s.PublishGit(ctx, f.ds.ID, fresh.ID, false)
					require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
					check("disabled")
					require.NoError(t, db.Exec("UPDATE chunks SET content_revision=0 WHERE knowledge_id=?", id).Error)
				}
				check("disabled")
				_, err = s.PublishGit(ctx, f.ds.ID, fresh.ID, false)
				require.NoError(t, err)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				if scenario != "disable_restore" {
					pending, err := s.GetGitTask(ctx, f.ds.ID, fresh.ID, 1, 10)
					require.NoError(t, err)
					require.Equal(t, id, pending.Results[0].PreviousID)
					id = pending.Results[0].KnowledgeID
					require.NotEmpty(t, id)
					if scenario == "disable_restore_failed" {
						require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed' WHERE id=?", id).Error)
						require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='failed' WHERE knowledge_id=?", id).Error)
						require.Len(t, q, 1)
						require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
						failed, e := s.GetGitTask(ctx, f.ds.ID, fresh.ID, 1, 10)
						require.NoError(t, e)
						require.Equal(t, "native_failed", failed.Results[0].Reason)
						require.True(t, failed.Results[0].Retryable)
						var count int64
						require.NoError(t, db.Table("git_publications").Where("disabled_task_id<>'' AND knowledge_id=?", pending.Results[0].PreviousID).Count(&count).Error)
						require.EqualValues(t, 1, count)
						_, e = s.RetryGit(ctx, f.ds.ID, fresh.ID, 0, failed.Generation)
						require.NoError(t, e)
						require.Len(t, q, 1)
						require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
						pending, e = s.GetGitTask(ctx, f.ds.ID, fresh.ID, 1, 10)
						require.NoError(t, e)
						require.Equal(t, id, pending.Results[0].KnowledgeID)
					}
					require.Len(t, q, 1)
					require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled' WHERE id=?", id).Error)
					require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='done' WHERE knowledge_id=? AND attempt=?", id, pending.Results[0].Attempt).Error)
					require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{KnowledgeID: id, Attempt: pending.Results[0].Attempt, Kind: "stage", Name: "embedding", Status: "done", SpanID: uuid.NewString()}).Error)
					require.NoError(t, db.Exec("INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content_revision) VALUES('restored',1,?,?,0)", f.ds.KnowledgeBaseID, id).Error)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				}
				view, err := s.GetGitTask(ctx, f.ds.ID, fresh.ID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, "completed", view.Status, "%+v", view.Results)
				require.Equal(t, id, view.Results[0].KnowledgeID)
				require.NoError(t, s.ProcessGitPublication(t.Context(), job))
				check("enabled")
				next, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				require.Equal(t, types.GitUnchanged, next.Changes[0].Kind, "%+v", next.Changes[0])
				return
			}
			if scenario == "disable_confirm" {
				testGitDisableConfirm(t, s, f, ctx, cache.previewCache, id)
				return
			}
			if scenario == "success" {
				bindings, err := s.dsRepo.(GitBindingReader).ReadGitBindings(ctx, 1, f.ds.KnowledgeBaseID, f.ds.ID)
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				require.True(t, bindings[0].FingerprintVerified)
				bad := strings.Repeat("c", 32)
				require.NoError(t, db.Exec("UPDATE git_publications SET file_hash=?", bad).Error)
				require.NoError(t, db.Exec("UPDATE knowledges SET file_hash=? WHERE id=?", bad, id).Error)
				bindings, err = s.dsRepo.(GitBindingReader).ReadGitBindings(ctx, 1, f.ds.KnowledgeBaseID, f.ds.ID)
				require.NoError(t, err)
				require.False(t, bindings[0].FingerprintVerified)
				var statuses []string
				require.NoError(t, db.Table("git_publish_attempts").Where("task_id=? AND ordinal=0", v.ID).Pluck("status", &statuses).Error)
				require.ElementsMatch(t, []string{"submitted", "processing", "completed"}, statuses)
			}
			if scenario == "claim_transient" || scenario == "bounded" || scenario == "key_scoped" || scenario == "key_valid" || scenario == "success" || scenario == "auto_summary" {
				return
			}
			if strings.HasPrefix(scenario, "target_") {
				if scenario == "target_moved" {
					require.NoError(t, db.Exec("UPDATE knowledges SET knowledge_base_id='elsewhere' WHERE id=?", id).Error)
				} else if scenario == "target_missing" || scenario == "target_modified_binding" {
					require.NoError(t, db.Exec("DELETE FROM knowledges WHERE id=?", id).Error)
				} else {
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='failed'").Error)
				}
				old := v.Results[0]
				if scenario == "target_changed" || scenario == "target_busy" {
					v = run("new", strings.Repeat("a", 40))
				} else {
					v = run(body, previewBlob)
				}
				require.Equal(t, "failed", v.Status)
				if scenario == "target_moved" {
					require.Equal(t, "target_missing", v.Results[0].Reason)
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.Error(t, err)
					require.Empty(t, q)
					return
				}
				if scenario == "target_modified_binding" {
					require.NoError(t, db.Exec("UPDATE git_publications SET source_url='changed'").Error)
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.Error(t, err)
					require.Empty(t, q)
					return
				}
				if scenario == "target_busy" {
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.NoError(t, err)
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='processing'").Error)
					require.Len(t, q, 1)
					require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
					require.Empty(t, q)
					_, err = native.repo.GetKnowledgeByID(ctx, 1, id)
					require.NoError(t, err)
					require.NoError(t, db.Exec("UPDATE chunks SET index_status='failed'").Error)
					v, err = s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
					require.NoError(t, err)
					require.True(t, v.Results[0].Retryable)
					_, err = s.RetryGit(ctx, f.ds.ID, v.PreviewID, 0, v.Generation)
					require.NoError(t, err)
					require.Len(t, q, 1)
					return
				}
				if scenario == "target_snapshot" {
					v = retryReadFailure(v, fmt.Errorf("synthetic snapshot error"))
					retry(v, true)
					return
				}
				if scenario != "target_changed" {
					require.Equal(t, scenario, v.Results[0].Reason)
				}
				require.Equal(t, id, v.Results[0].KnowledgeID)
				require.Equal(t, old.PublishedSHA, v.Results[0].PublishedSHA)
				require.Equal(t, 1, cache.reads)
				retry(v, true)
				return
			}
			if scenario == "automatic" {
				task, err := s.SyncGitNow(ctx, f.ds.ID)
				require.NoError(t, err)
				require.Equal(t, "unchanged", task.Status)
				require.Empty(t, q)
				require.Equal(t, 1, cache.reads)
			}
			if scenario == "unchanged" {
				old := v.Results[0]
				v = run(body, previewBlob)
				require.Equal(t, "unchanged", v.Results[0].Kind)
				require.Equal(t, old.SourceURL, v.Results[0].SourceURL)
				require.Equal(t, id, v.Results[0].KnowledgeID)
				require.Equal(t, 1, cache.reads)
				return
			}
			if scenario == "automatic" {
				change := types.GitSyncSettings{Branch: "release", SnapshotAuthorized: true, Policy: types.GitSyncPolicy{Mode: "automatic", Include: []string{"**"}}}
				_, err = s.ConfigureGitSync(ctx, f.ds.ID, change)
				require.Error(t, err)
				preview, err := s.PreviewGitSettings(ctx, f.ds.ID, change)
				require.NoError(t, err)
				require.Equal(t, 1, preview.Counts[types.GitAdded])
				require.False(t, preview.Confirmable)
				change.PreviewID = preview.ID
				cache.entries[0].BlobID = strings.Repeat("b", 40)
				_, err = s.ConfigureGitSync(ctx, f.ds.ID, change)
				require.Error(t, err)
				cache.entries[0].BlobID = previewBlob
				change.Branch = "other"
				_, err = s.ConfigureGitSync(ctx, f.ds.ID, change)
				require.Error(t, err)
				change.Branch = "release"
				_, err = s.ConfigureGitSync(ctx, f.ds.ID, change)
				require.NoError(t, err)
				require.Len(t, q, 1)
				release, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
				require.NoError(t, err)
				require.Equal(t, 1, release.Counts[types.GitAdded])
				change.Branch = "main"
				preview, err = s.PreviewGitSettings(ctx, f.ds.ID, change)
				require.NoError(t, err)
				require.Equal(t, 1, preview.Counts[types.GitUnchanged])
				change.PreviewID = preview.ID
				_, err = s.ConfigureGitSync(ctx, f.ds.ID, change)
				require.NoError(t, err)
				rows, err := s.dsRepo.(GitBindingReader).ReadGitBindings(ctx, 1, f.ds.KnowledgeBaseID, f.ds.ID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, id, rows[0].KnowledgeID)
				return
			}
			if scenario == "cross_repo" {
				other := *f.ds
				other.ID = uuid.NewString()
				other.Config = types.JSON(strings.ReplaceAll(string(other.Config), "demo.git", "another.git"))
				require.NoError(t, s.dsRepo.Create(ctx, &other))
				f.ds.ID = other.ID
				v = run(body, previewBlob)
				require.Equal(t, "processing", v.Status)
				require.NotEqual(t, id, v.Results[0].KnowledgeID)
				require.Contains(t, v.Results[0].SourceURL, "/another/src/commit/")
				_, err = native.repo.GetKnowledgeByID(ctx, 1, id)
				require.NoError(t, err)
				return
			}
			if scenario == "auto_after" {
				runGitAutoTag(t, native.repo, f.ds.KnowledgeBaseID, id)
			}
			switch scenario {
			case "clear_preview":
				require.NoError(t, native.repo.SetKnowledgeTags(ctx, id, nil))
			case "copy_preview":
				copyNew()
			case "question_regenerate_preview", "question_preview", "delete_preview", "delete_all_preview":
				edit()
			}
			storage.beforeWrite = func() {
				switch scenario {
				case "copy_write":
					copyNew()
				case "question_write", "delete_write":
					edit()
				case "auto_clear_write":
					require.NoError(t, native.repo.SetKnowledgeTags(ctx, id, nil))
				case "tag_write":
					require.NoError(t, native.repo.SetKnowledgeTags(ctx, id, []string{"manual"}))
				case "edited":
					require.NoError(t, db.Exec("UPDATE chunks SET content_revision=1").Error)
				case "version":
					require.NoError(t, db.Exec("UPDATE knowledges SET updated_at='2020-01-01 00:00:00'").Error)
				case "owner":
					require.NoError(t, db.Exec("UPDATE knowledges SET channel='web'").Error)
				}
			}
			if scenario == "storage_update" {
				native.fileSvc = nil
			}
			v = run("new", strings.Repeat("a", 40))
			if scenario == "retry_update" || strings.HasPrefix(scenario, "repreview_update") {
				require.NotEqual(t, id, v.Results[0].KnowledgeID)
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='failed'").Error)
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='failed' WHERE knowledge_id=?", v.Results[0].KnowledgeID).Error)
				require.Len(t, q, 1)
				require.NoError(t, s.ProcessGitPublication(t.Context(), <-q))
				v, err = s.GetGitTask(ctx, f.ds.ID, v.PreviewID, 1, 10)
				require.NoError(t, err)
				require.Equal(t, previewBlob, v.Results[0].PublishedSHA)
				if strings.HasPrefix(scenario, "repreview_update") {
					repreview(v)
					return
				}
				retry(v, true)
				return
			}
			if strings.HasSuffix(scenario, "_preview") {
				return
			}
			if scenario == "copy_claim" || scenario == "copy_write" {
				require.Equal(t, "manual_copy", v.Results[0].Reason)
			}
			if scenario == "delete_write" || scenario == "question_write" {
				require.Equal(t, "manually_modified", v.Results[0].Reason)
			}
			_, err = native.repo.GetKnowledgeByID(ctx, 1, id)
			if scenario == "delete_rollback" || scenario == "question_auto" || scenario == "updated" || scenario == "auto_before" || scenario == "auto_after" || scenario == "auto_rollback" {
				require.Error(t, err)
				require.Equal(t, "processing", v.Status)
				return
			}
			require.NoError(t, err)
			require.Empty(t, q)
			require.NotEqual(t, "completed", v.Results[0].Status)
			if scenario == "auto_clear_write" {
				require.Equal(t, "manually_modified", v.Results[0].Reason)
			}
			if scenario == "storage_update" || scenario == "tag_write" {
				var n int64
				require.NoError(t, db.Table("git_publications").Where("intent_id<>''").Count(&n).Error)
				require.Zero(t, n)
				if scenario == "tag_write" {
					require.Equal(t, "manually_modified", v.Results[0].Reason)
					require.NoError(t, db.Table("knowledge_tag_relations").Where("knowledge_id=? AND tag_id='manual'", id).Count(&n).Error)
					require.EqualValues(t, 1, n)
				} else {
					require.Equal(t, "write_rejected", v.Results[0].Reason)
				}
			}
		})
	}
}

func TestGitNoURLFallback(t *testing.T) {
	ks := &atomicIngestService{sweepFakeKS: sweepFakeKS{repo: &atomicIngestRepo{}}}
	s := &DataSourceService{knowledgeService: ks}
	item := &types.FetchedItem{URL: "https://example.invalid/document", FileName: "a.md"}
	_, err := s.ingestItem(t.Context(), &types.DataSource{Type: types.ConnectorTypeGitRepo}, item, nil)
	require.Empty(t, ks.events)
	require.Error(t, err)
	h := newReplaceFileHarness(t)
	_, err = h.svc.ReplaceKnowledgeFromDataSource(h.ctx, h.original.ID, item, nil, nil, types.ConnectorTypeGitRepo)
	require.ErrorIs(t, err, types.ErrGitClaimInvalid)
}

func TestGitProcessConfigRejected(t *testing.T) {
	h, _, _, _ := datasourceReplacementFixture(t)
	file, err := bytesToFileHeader([]byte("sample"), "sample.md")
	require.NoError(t, err)
	o := &types.KnowledgeProcessOverrides{ChunkingConfig: &types.ChunkingConfigOverride{ChunkSize: 1}}
	_, err = h.svc.CreateKnowledgeFromFile(h.ctx, "kb-1", file, nil, nil, "sample.md", nil, types.ConnectorTypeGitRepo, o)
	require.ErrorContains(t, err, "chunk_size")
	require.ErrorIs(t, err, errGitFileRejected)
}

func TestGitTaskBoundedReads(t *testing.T) {
	s, f, ctx := memberPreviewFixture(t)
	installGitPreviewTables(t, f)
	cache := &previewCache{}
	for i := range 257 {
		cache.entries = append(cache.entries, gitrepo.Entry{Path: fmt.Sprintf("%03d.md", i), BlobID: previewBlob, FileHash: strings.Repeat("a", 32)})
	}
	s.gitCache = cache
	s.taskEnqueuer = syncScheduleRecorder{make(chan *asynq.Task, 1)}
	p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
	require.NoError(t, err)
	task, err := s.PublishGit(ctx, f.ds.ID, p.ID, false)
	require.NoError(t, err)
	store := s.dsRepo.(gitExecutorStore)
	p, _, err = store.StartGitTask(ctx, task.ID, "queued", 0)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(`UPDATE git_publish_results SET change_data='{}' WHERE task_id=? AND ordinal=0`, task.ID).Error)
	var maxRows int64
	require.NoError(t, f.db.Callback().Query().After("gorm:query").Register("test:bound", func(tx *gorm.DB) {
		if tx.Statement.Table == "git_publish_results" {
			maxRows = max(maxRows, tx.RowsAffected)
		}
	}))
	p.Changes = nil
	c, err := store.ClaimGitPath(ctx, p, task.ID, "256.md")
	require.NoError(t, err)
	require.NotNil(t, c)
	require.EqualValues(t, 1, maxRows)
	_, err = store.ClaimGitPath(ctx, p, task.ID, "000.md")
	require.Error(t, err)
	view, err := s.GetGitTask(ctx, f.ds.ID, "", 26, 10)
	require.NoError(t, err)
	require.Equal(t, 257, view.Total)
	require.Len(t, view.Results, 7)
	require.Equal(t, "256.md", view.Results[6].Path)
	require.EqualValues(t, 7, maxRows)
	_, err = s.GetGitTask(ctx, f.ds.ID, p.ID, 1, 10)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	require.NoError(t, f.db.Exec(`UPDATE git_preview_tasks SET api_key_id=99 WHERE id=?`, task.ID).Error)
	require.ErrorIs(t, store.CheckGitExecution(ctx, p, task.ID), types.ErrGitPreviewInvalid)
}

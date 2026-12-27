package service

import (
	"context"
	"crypto/md5"
	"fmt"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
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
}

func (c *confirmedCache) ReadConfirmed(ctx context.Context, tenant uint64, id string, load func(context.Context) (*types.DataSourceConfig, error), sha string, selected map[string]string, limit int64) (map[string][]byte, error) {
	if c.beforeLoad != nil {
		c.beforeLoad()
	}

	_, err := load(ctx)
	if err != nil || tenant != 1 || sha != previewBlob || selected[c.entries[0].Path] != c.entries[0].BlobID || limit <= 0 {
		return nil, types.ErrGitPreviewInvalid
	}
	c.reads++
	return map[string][]byte{c.entries[0].Path: []byte(c.body)}, nil
}

type gitWriteStore struct {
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
	for _, scenario := range []string{"delete_rollback", "question_auto", "question_regenerate_preview", "delete_all_preview", "delete_preview", "question_preview", "delete_write", "question_write", "question_complete", "clear_preview", "copy_preview", "copy_claim", "copy_write", "bounded", "success", "disabled", "disabled_write", "moved", "description", "auto_summary", "quota", "filename", "storage", "save_unknown", "tag", "tag_write", "auto_before", "auto_after", "auto_rollback", "auto_mixed", "auto_clear_write", "storage_update", "revoked", "empty", "edited", "version", "owner", "late", "failed", "updated", "unchanged", "cross_repo", "key_wait", "key_revoked", "key_valid", "key_scoped", "index_pending", "missing_index"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, ctx := memberPreviewFixture(t)
			db := f.db
			sql, err := gitTestMigrations(t)
			require.NoError(t, err)
			require.NoError(t, db.Exec(string(sql)).Error)
			require.NoError(t, db.Exec("DROP TABLE knowledges").Error)
			require.NoError(t, db.AutoMigrate(&types.Knowledge{}, &types.KnowledgeProcessingSpan{}, &types.KnowledgeTag{}, &types.KnowledgeTagRelation{}))
			require.NoError(t, db.Exec("ALTER TABLE chunks ADD COLUMN index_status text DEFAULT 'ready'").Error)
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
			run := func(body, blob string) *types.GitTaskView {
				cache.body = body
				cache.entries = []gitrepo.Entry{{Path: "a.md", BlobID: blob, Size: int64(len(body)), FileHash: fmt.Sprintf("%x", md5.Sum([]byte(body)))}}
				if scenario == "filename" {
					cache.entries[0].Path = strings.Repeat("x", types.MaxNameRunes+1) + ".md"
				}
				p, err := s.PreviewGit(ctx, f.ds.ID, []string{"**"}, nil)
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
				task, err := s.PublishGit(ctx, f.ds.ID, p.ID, false)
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
				job := <-q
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
					return
				}
				require.Zero(t, n)
				require.Equal(t, "write_rejected", v.Results[0].Reason)
				require.Equal(t, "failed", v.Results[0].Status)
				return
			}
			if scenario == "revoked" {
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
			require.Contains(t, v.Results[0].SourceURL, "/src/commit/"+previewBlob+"/a.md")
			require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed'").Error)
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
					require.NoError(t, chunks.DeleteChunksByKnowledgeID(granted, id))
					return
				}
				if strings.HasPrefix(scenario, "delete_") {
					require.NoError(t, chunks.DeleteChunk(granted, "a"))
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
			if scenario == "index_pending" {
				require.NoError(t, db.Exec("UPDATE chunks SET index_status='processing'").Error)
			}
			if scenario == "missing_index" {
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET status='skipped' WHERE kind='stage'").Error)
			}
			if scenario == "late" {
				require.NoError(t, db.Exec("UPDATE knowledge_processing_spans SET attempt=2").Error)
			}
			if scenario == "failed" {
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
			if scenario == "index_pending" {
				require.Equal(t, "processing", v.Status)
				require.Len(t, q, 1)
				return
			}
			if scenario == "late" || scenario == "failed" || scenario == "missing_index" {
				require.Equal(t, "failed", v.Status)
				return
			}
			require.Equal(t, "completed", v.Status, "%+v", v.Results)
			require.Equal(t, "completed", v.Results[0].Status)
			if scenario == "bounded" || scenario == "key_scoped" || scenario == "key_valid" || scenario == "success" || scenario == "auto_summary" {
				return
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
	_, _, err = store.StartGitTask(ctx, task.ID, "queued", 0)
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

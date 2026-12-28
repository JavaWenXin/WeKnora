package service

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func testGitDisableConfirm(t *testing.T, s *DataSourceService, f *sqliteDataSourceDeleteFixture, ctx context.Context, cache *previewCache, doc string) {
	db := f.db
	source := f.ds.ID
	cache.entries = []gitrepo.Entry{}
	p, err := s.PreviewGit(ctx, source, []string{"**"}, nil)
	require.NoError(t, err)
	require.True(t, p.CanDisable())
	require.True(t, p.ZeroMatches)
	sql, err := os.ReadFile("../../../migrations/sqlite/000065_git_disable.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
	paths := []string{"a.md"}
	invalid := func(ctx context.Context, id string, paths []string) {
		t.Helper()
		task, err := s.DisableGit(ctx, source, id, paths)
		require.Error(t, err)
		require.Nil(t, task)
	}
	invalid(ctx, p.ID, nil)
	invalid(ctx, p.ID, []string{"other.md"})
	invalid(ctx, p.ID, []string{"a.md", "a.md"})
	expired := *p
	expired.ID = uuid.NewString()
	expired.ExpiresAt = time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	require.NoError(t, s.dsRepo.(interfaces.GitPreviewRepository).SaveGitPreview(ctx, &expired))
	invalid(ctx, expired.ID, paths)
	invalid(types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "other", Role: types.TenantRoleAdmin}), p.ID, paths)
	cache.after = func() { require.NoError(t, db.Exec("UPDATE data_sources SET sync_deletions=true").Error) }
	invalid(ctx, p.ID, paths)
	cache.after = nil
	require.NoError(t, db.Exec("UPDATE data_sources SET sync_deletions=false").Error)
	cache.err = errors.New("network unavailable")
	invalid(ctx, p.ID, paths)
	cache.err = nil
	cache.head = strings.Repeat("d", 40)
	invalid(ctx, p.ID, paths)
	cache.head = ""
	cache.entries = []gitrepo.Entry{{Path: "renamed.md", BlobID: previewBlob}}
	invalid(ctx, p.ID, paths)
	renamed, err := s.PreviewGit(ctx, source, []string{"**"}, nil)
	require.NoError(t, err)
	invalid(ctx, renamed.ID, paths)
	cache.entries = []gitrepo.Entry{{Path: "a.md", BlobID: previewBlob}}
	invalid(ctx, p.ID, paths)
	cache.entries = []gitrepo.Entry{}
	require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}))
	require.NoError(t, db.Exec(`INSERT INTO tenant_api_keys(id,tenant_id,name,key_hash,full_access) VALUES(7,1,'test','synthetic',true)`).Error)
	keyed := types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 7, FullAccess: true})
	cache.after = func() { require.NoError(t, db.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP").Error) }
	invalid(keyed, p.ID, paths)
	cache.after = func() { require.NoError(t, db.Exec("UPDATE knowledges SET title='manual'").Error) }
	_, err = s.DisableGit(ctx, source, p.ID, paths)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	require.NoError(t, db.Exec("UPDATE knowledges SET title=file_name").Error)
	cache.after = func() { require.NoError(t, db.Exec("UPDATE users SET is_active=false").Error) }
	invalid(ctx, p.ID, paths)
	require.NoError(t, db.Exec("UPDATE users SET is_active=true").Error)
	cache.after = nil
	var n int64
	require.NoError(t, db.Table("git_disable_items").Count(&n).Error)
	require.Zero(t, n)
	task, err := s.DisableGit(ctx, source, p.ID, paths)
	require.NoError(t, err)
	require.Equal(t, "queued", task.Status)
	cache.err = errors.New("offline")
	again, err := s.DisableGit(ctx, source, p.ID, paths)
	require.NoError(t, err)
	require.Equal(t, task.ID, again.ID)
	invalid(ctx, p.ID, []string{"other.md"})
	invalid(keyed, p.ID, paths)
	_, err = s.PublishGit(ctx, source, p.ID, true)
	require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
	require.NoError(t, db.Table("git_disable_items").Where("knowledge_id=? AND task_id=? AND status='queued'", doc, task.ID).Count(&n).Error)
	require.EqualValues(t, 1, n)
	require.NoError(t, db.Table("knowledges").Where("id=? AND enable_status='enabled' AND deleted_at IS NULL", doc).Count(&n).Error)
	require.EqualValues(t, 1, n)
}

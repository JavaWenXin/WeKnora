package git_repo

import (
	"context"
	"errors"
	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

type streamRecorder struct {
	items            []types.FetchedItem
	checkpoints      []*types.SyncCursor
	emitErr, saveErr error
}

func (r *streamRecorder) Emit(_ context.Context, item types.FetchedItem) error {
	r.items = append(r.items, item)
	return r.emitErr
}
func (r *streamRecorder) Checkpoint(_ context.Context, c *types.SyncCursor) error {
	r.checkpoints = append(r.checkpoints, c)
	return r.saveErr
}

func TestGitConfirmedStream(t *testing.T) {
	cfg := &types.DataSourceConfig{Settings: map[string]any{"provider": "gitea", "repo_url": "https://example.org/team/sample.git", "branch": "main", "snapshot_authorized": true}}
	cp := types.GitCheckpoint{TaskID: "task", SHA: strings.Repeat("a", 40), RulesDigest: "rules", BindingVersion: "version", NextOrdinal: 3}
	rows := make([]types.GitPublishResult, 101)
	for i := range rows {
		rows[i] = types.GitPublishResult{TaskID: cp.TaskID, Ordinal: i + 3, Status: "completed"}
	}
	rows[99].Status = "processing"
	rows[100].Status = "queued"
	rows[100].GitChange = types.GitChange{Kind: types.GitAdded, Path: "doc/a.md", BlobID: strings.Repeat("b", 40)}
	stream := NewConfirmedConnector(cfg, cp, rows, func(context.Context, map[string]string) (map[string][]byte, error) {
		return map[string][]byte{"doc/a.md": []byte("sample")}, nil
	})
	ctx := t.Context()
	for _, fetch := range []func(context.Context, *types.DataSourceConfig, *types.SyncCursor, datasource.StreamHandler) (*types.SyncCursor, error){stream.FetchStream, stream.FetchFullStream} {
		rec := &streamRecorder{}
		out, err := fetch(ctx, cfg, cp.Cursor(), rec)
		require.NoError(t, err)
		require.Len(t, rec.items, 1)
		require.Equal(t, "sample", string(rec.items[0].Content))
		require.Contains(t, rec.items[0].Metadata["source_url"], cp.SHA+"/doc/a.md")
		want := cp
		want.NextOrdinal = 102
		require.Equal(t, want.Cursor(), out)
		require.Equal(t, []*types.SyncCursor{want.Cursor(), want.Cursor()}, rec.checkpoints)
		bad := cp
		bad.TaskID = "other"
		_, err = fetch(ctx, cfg, bad.Cursor(), rec)
		require.ErrorIs(t, err, types.ErrGitPreviewInvalid)
		failure := errors.New("checkpoint failed")
		rec = &streamRecorder{saveErr: failure}
		_, err = fetch(ctx, cfg, cp.Cursor(), rec)
		require.ErrorIs(t, err, failure)
		require.Empty(t, rec.items)
		rec = &streamRecorder{emitErr: failure}
		_, err = fetch(ctx, cfg, cp.Cursor(), rec)
		require.ErrorIs(t, err, failure)
		require.Len(t, rec.checkpoints, 1)
	}
	_, err := NewConnector().FetchStream(ctx, cfg, cp.Cursor(), &streamRecorder{})
	require.ErrorIs(t, err, datasource.ErrGitPreviewRequired)
	_, err = NewConnector().FetchFullStream(ctx, cfg, nil, &streamRecorder{})
	require.ErrorIs(t, err, datasource.ErrGitPreviewRequired)
}

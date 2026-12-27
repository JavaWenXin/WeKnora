package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitCheckpointEncoding(t *testing.T) {
	want := GitCheckpoint{TaskID: "task", SHA: "commit", RulesDigest: "rules", BindingVersion: "bindings", NextOrdinal: 100}
	data, err := want.Cursor().ToJSON()
	require.NoError(t, err)
	var saved SyncCursor
	require.NoError(t, json.Unmarshal(data, &saved))
	got, err := ParseGitCheckpoint(&saved)
	require.NoError(t, err)
	require.Equal(t, want, got)
	for key := range saved.ConnectorCursor {
		cursor := want.Cursor()
		delete(cursor.ConnectorCursor, key)
		_, err = ParseGitCheckpoint(cursor)
		require.ErrorIs(t, err, ErrGitPreviewInvalid, key)
	}
	for _, value := range []any{nil, -1, 0.5, "1", true, 1e50} {
		cursor := want.Cursor()
		cursor.ConnectorCursor["next_ordinal"] = value
		_, err = ParseGitCheckpoint(cursor)
		require.ErrorIs(t, err, ErrGitPreviewInvalid)
	}
}

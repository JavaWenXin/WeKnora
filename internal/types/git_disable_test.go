package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitDisableSelection(t *testing.T) {
	a := GitChange{Kind: GitPendingDisable, Reason: "outside_selection", Path: "A.md", BindingVersion: 3}
	b := GitChange{Kind: GitPendingDisable, Reason: "outside_selection", Path: "b.md", BindingVersion: 7}
	p := GitPreview{PublicationVersion: 1, DisableVersion: 1, ZeroMatches: true, Counts: map[string]int{GitPendingDisable: 2}, Changes: []GitChange{a, b}}
	require.True(t, p.CanDisable())
	for _, paths := range [][]string{nil, {}, {""}, {"a.md"}, {"./A.md"}, {"A.md", "A.md"}, {"A.md", "missing.md"}} {
		got, err := p.DisableSelection(paths)
		require.ErrorIs(t, err, ErrGitPreviewInvalid)
		require.Nil(t, got)
	}
	got, err := p.DisableSelection([]string{"b.md"})
	require.NoError(t, err)
	require.Equal(t, []GitChange{b}, got)
	got, err = p.DisableSelection([]string{"b.md", "A.md"})
	require.NoError(t, err)
	require.Equal(t, []GitChange{a, b}, got)
	p.DisableVersion = 0
	require.False(t, p.CanDisable())
	_, err = p.DisableSelection([]string{"A.md"})
	require.ErrorIs(t, err, ErrGitPreviewInvalid)
	p.DisableVersion = 1
	p.Changes = p.Changes[:1]
	require.False(t, p.CanDisable())
	p.Changes = []GitChange{a, a}
	require.False(t, p.CanDisable())
	p.Changes = []GitChange{a, b}
	p.Changes[1].BindingVersion = 0
	require.False(t, p.CanDisable())
}

func TestGitDisableRename(t *testing.T) {
	for _, kind := range []string{GitAdded, GitUpdated, GitConflict, GitSkipped, GitUnchanged, "unknown"} {
		t.Run(kind, func(t *testing.T) {
			p := GitPreview{PublicationVersion: 1, DisableVersion: 1, Confirmable: true, Counts: map[string]int{GitPendingDisable: 1, kind: 1}, Changes: []GitChange{{Kind: GitPendingDisable, Reason: "outside_selection", Path: "a.md", BindingVersion: 1}, {Path: "new.md", Kind: kind, BindingVersion: 2}}}
			require.Equal(t, kind == GitUnchanged, p.CanDisable())
			_, err := p.DisableSelection([]string{"new.md"})
			require.ErrorIs(t, err, ErrGitPreviewInvalid)
			_, err = p.DisableSelection([]string{"a.md"})
			if kind == GitUnchanged {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrGitPreviewInvalid)
			}
		})
	}
}

package types

import (
	"errors"
	"fmt"
	"testing"
)

func TestGitDisableGuard(t *testing.T) {
	for _, c := range []struct {
		planned, enabled int
		guarded          bool
	}{{9, 20, false}, {10, 40, false}, {12, 40, true}, {10, 30, true}, {3, 3, true}, {0, 0, false}, {100, 400, false}, {120, 400, true}} {
		if GitDisableRequiresApproval(c.planned, c.enabled) != c.guarded {
			t.Errorf("%d/%d want approval %v", c.planned, c.enabled, c.guarded)
		}
	}
}

func TestGitGuardedSelectionCannotBeSplitAcrossPages(t *testing.T) {
	p := GitPreview{Guarded: true, PublicationVersion: 1, DisableVersion: 1, Counts: map[string]int{GitPendingDisable: 120}}
	paths := make([]string, 120)
	for i := range paths {
		paths[i] = fmt.Sprintf("old/%03d.md", i)
		p.Changes = append(p.Changes, GitChange{Kind: GitPendingDisable, Path: paths[i], BindingVersion: 1, Reason: "outside_selection"})
	}
	if _, err := p.DisableSelection(paths[:100]); !errors.Is(err, ErrGitPreviewInvalid) {
		t.Fatal("first page was accepted", err)
	}
	selected, err := p.DisableSelection(paths)
	if err != nil || len(selected) != 120 {
		t.Fatalf("selected %d, error %v", len(selected), err)
	}
	p.Guarded = false
	if _, err := p.DisableSelection(paths[:1]); err != nil {
		t.Fatal(err)
	}
}

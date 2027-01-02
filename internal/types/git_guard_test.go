package types

import "testing"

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

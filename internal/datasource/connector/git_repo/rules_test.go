package git_repo

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRules(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"**/*.md", "a.md", true}, {"**/*.md", "d/a.md", true}, {"*.md", "d/a.md", false},
		{"docs/", "docs/a/b.md", true}, {"docs/", "docs", false}, {"docs/", "docs/private/x.md", false},
		{"docs/", "Docs/a.md", false}, {"**/*.md", "a.MD", false}, {"a/**/b/**/c?.[mh]d", "a/b/d/c1.md", true},
	} {
		r, err := CompileRules([]string{tc.pattern}, []string{"docs/private/"})
		require.NoError(t, err)
		require.Equal(t, tc.want, r.Match(tc.name), "%v", tc)
	}
	_, err := CompileRules(nil, nil)
	require.Error(t, err)
	for _, bad := range []string{"", " ", "/a", "C:/a", "c:/a", `a\b`, "a/../b", "./a", "a//b", "a[", "a**b", "a\x00b"} {
		_, err := CompileRules([]string{bad}, nil)
		require.Error(t, err, bad)
		_, err = CompileRules([]string{"**"}, []string{bad})
		require.Error(t, err, bad)
	}
}

func TestRulesNumericPrefix(t *testing.T) {
	rules, err := CompileRules([]string{"1:/a.md"}, nil)
	require.NoError(t, err)
	require.True(t, rules.Match("1:/a.md"))
}

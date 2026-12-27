package git_repo

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDocumentIdentity(t *testing.T) {
	const repo = "https://git.example.invalid/group/sub/repo"
	const name = "目录/x y/#%2F.md"
	const escaped = "%E7%9B%AE%E5%BD%95/x%20y/%23%252F.md"
	sha := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	a, err := DocumentIdentity("gitea", "https://GIT.Example.invalid:443/group/sub/r%65po.git/", "docs/main", name, sha)
	require.NoError(t, err)
	require.Equal(t, repo, a.RepoURL)
	require.NotEmpty(t, a.ExternalID)
	require.Equal(t, repo+"/src/commit/"+sha+"/"+escaped, a.SourceURL)
	b, err := DocumentIdentity("gitlab", repo, "docs/main", name, other)
	require.NoError(t, err)
	require.Equal(t, a.ExternalID, b.ExternalID)
	require.Equal(t, repo+"/-/blob/"+other+"/"+escaped, b.SourceURL)
	for _, tc := range [][3]string{
		{repo + "2", "docs/main", name},
		{repo, "docs", "main/" + name},
		{repo, "docs/main", " " + name},
		{repo, "docs/Main", name},
	} {
		id, err := DocumentIdentity("gitlab", tc[0], tc[1], tc[2], sha)
		require.NoError(t, err)
		require.NotEqual(t, a.ExternalID, id.ExternalID)
	}
	for _, tc := range [][5]string{
		{"other", repo, "main", name, sha},
		{"gitea", repo, "main", "../a.md", sha},
		{"gitea", repo, "main", name, "HEAD"},
		{"gitea", repo, "HEAD", name, sha},
		{"gitlab", "https://token@git.example.invalid/repo", "main", name, sha},
		{"gitlab", repo + "?secret", "main", name, sha},
		{"gitlab", repo + "/../b", "main", name, sha},
	} {
		id, err := DocumentIdentity(tc[0], tc[1], tc[2], tc[3], tc[4])
		require.Error(t, err)
		require.Empty(t, id)
	}
}

func TestDocumentIdentityPort(t *testing.T) {
	for _, tc := range [][2]string{{":0443", ""}, {":008443", ":8443"}} {
		get := func(port string) Identity {
			id, err := DocumentIdentity("gitlab", "https://git.example.invalid"+port+"/team/repo.git", "main", "x.md", strings.Repeat("a", 40))
			require.NoError(t, err)
			return id
		}
		require.Equal(t, get(tc[1]), get(tc[0]))
	}
}

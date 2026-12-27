package git_repo

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGitRepoConnector(t *testing.T) {
	var c datasource.Connector = NewConnector()
	require.Equal(t, "git_repo", c.Type())
	require.Equal(t, "git_repo", datasource.ConnectorMetadataRegistry[c.Type()].Type)
	ctx := t.Context()
	cfg := &types.DataSourceConfig{Settings: map[string]any{"provider": "gitea", "branch": "main", "repo_url": "https://user:synthetic@localhost/demo.git"}}
	require.ErrorContains(t, c.Validate(ctx, cfg), "authorization")
	cfg.Settings["snapshot_authorized"] = true
	err := c.Validate(ctx, cfg)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "synthetic")
	_, err = c.ListResources(ctx, cfg, "")
	require.ErrorContains(t, err, "preview")
	_, err = c.ResolveResourceAncestors(ctx, cfg, nil)
	require.ErrorContains(t, err, "preview")
	_, err = c.FetchAll(ctx, cfg, nil)
	require.ErrorContains(t, err, "preview")
	_, _, err = c.FetchIncremental(ctx, cfg, nil)
	require.ErrorContains(t, err, "preview")
}

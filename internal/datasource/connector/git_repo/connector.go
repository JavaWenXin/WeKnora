package git_repo

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

type Connector struct{ batch *confirmedBatch }

func NewConnector() *Connector { return &Connector{} }

func (*Connector) Type() string { return types.ConnectorTypeGitRepo }

func (*Connector) Validate(ctx context.Context, cfg *types.DataSourceConfig) error {
	if cfg == nil || cfg.Settings["snapshot_authorized"] != true {
		return errors.New("git snapshot and reader authorization required")
	}
	t, err := parseTarget(cfg)
	if err != nil {
		return err
	}
	token, _ := cfg.Credentials["access_token"].(string)
	_, err = resolveHead(ctx, t, token)
	return err
}

func (*Connector) ListResources(context.Context, *types.DataSourceConfig, string) ([]types.Resource, error) {
	return nil, datasource.ErrGitPreviewRequired
}

func (*Connector) ResolveResourceAncestors(context.Context, *types.DataSourceConfig, []string) ([]string, error) {
	return nil, datasource.ErrGitPreviewRequired
}

func (*Connector) FetchAll(context.Context, *types.DataSourceConfig, []string) ([]types.FetchedItem, error) {
	return nil, datasource.ErrGitPreviewRequired
}

func (*Connector) FetchIncremental(context.Context, *types.DataSourceConfig, *types.SyncCursor) ([]types.FetchedItem, *types.SyncCursor, error) {
	return nil, nil, datasource.ErrGitPreviewRequired
}

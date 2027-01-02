package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

func (s *DataSourceService) ReconcileGit(ctx context.Context, id string) (*types.GitPreview, *types.GitPreviewTask, error) {
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil || ds.Type != types.ConnectorTypeGitRepo {
		return nil, nil, datasource.ErrInvalidConfig
	}
	if cfg.GitSync == nil || cfg.GitSync.Mode == "manual" {
		p, err := s.PreviewGit(ctx, id, []string{"**"}, nil)
		return p, nil, err
	}
	task, err := s.requestGitCheck(ctx, id, true)
	return nil, task, err
}

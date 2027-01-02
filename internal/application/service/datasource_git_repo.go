package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
)

func checkGitAccess(ctx context.Context, ds *types.DataSource, kb *types.KnowledgeBase) error {
	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 || caller.UserID == "" || !caller.Role.HasPermission(types.TenantRoleAdmin) ||
		caller.TenantID != ds.TenantID || kb == nil || kb.ID == "" || kb.ID != ds.KnowledgeBaseID ||
		kb.TenantID != caller.TenantID || types.AuthorizeTenantAPIKeyKnowledgeBases(ctx, kb.ID) != nil {
		return datasource.ErrDataSourceNotFound
	}
	return nil
}

func (s *DataSourceService) authorizeGitSource(ctx context.Context, ds *types.DataSource) error {
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, ds.KnowledgeBaseID)
	if err != nil {
		return datasource.ErrDataSourceNotFound
	}
	return checkGitAccess(ctx, ds, kb)
}

func validateGitConfig(name string, cfg *types.DataSourceConfig) error {
	if cfg == nil || (cfg.Type != "" && cfg.Type != types.ConnectorTypeGitRepo) || len(cfg.ResourceIDs) > 0 ||
		cfg.Settings["snapshot_authorized"] != true || len(cfg.Settings) != 4 {
		return datasource.ErrInvalidConfig
	}
	token, _ := cfg.Credentials["access_token"].(string)
	if len(cfg.Credentials) > 0 && (len(cfg.Credentials) != 1 || strings.TrimSpace(token) == "" ||
		strings.HasPrefix(token, utils.EncPrefix) || strings.Contains(name, token) || gitRulesContainToken(cfg.GitSync, token)) {
		return datasource.ErrInvalidConfig
	}
	for _, key := range []string{"provider", "repo_url", "branch"} {
		v, _ := cfg.Settings[key].(string)
		if v == "" || token != "" && strings.Contains(v, token) {
			return datasource.ErrInvalidConfig
		}
	}
	return nil
}

func prepareGitSubmission(name string, cfg *types.DataSourceConfig) error {
	if len(cfg.Credentials) > 0 {
		if cfg.Credentials["read_only_confirmed"] != true {
			return errors.New("confirm that the git access token is read-only")
		}
		if len(cfg.Credentials) != 2 {
			return datasource.ErrInvalidConfig
		}
		cfg.Credentials = map[string]any{"access_token": cfg.Credentials["access_token"]}
	}
	return validateGitConfig(name, cfg)
}

func encodeGitConfig(name string, cfg *types.DataSourceConfig) (types.JSON, error) {
	if err := prepareGitSubmission(name, cfg); err != nil {
		return nil, err
	}
	stored := *cfg
	stored.Type = types.ConnectorTypeGitRepo
	if len(cfg.Credentials) > 0 {
		key := utils.GetAESKey()
		if key == nil {
			return nil, datasource.ErrInvalidConfig
		}
		token, _ := cfg.Credentials["access_token"].(string)
		encrypted, err := utils.EncryptAESGCMAlways(token, key)
		if err != nil {
			return nil, datasource.ErrInvalidConfig
		}
		stored.Credentials = map[string]any{"access_token": encrypted}
	}
	return json.Marshal(stored)
}

func prepareGitEdit(existing, ds *types.DataSource, patch bool) error {
	if existing.Type != types.ConnectorTypeGitRepo || (ds.Type != "" && ds.Type != existing.Type) {
		return datasource.ErrInvalidConfig
	}
	saved, err := existing.ParseConfig()
	if err != nil || validateGitConfig(ds.Name, saved) != nil {
		return datasource.ErrInvalidConfig
	}
	if len(ds.Config) > 0 {
		var cfg types.DataSourceConfig
		if json.Unmarshal(ds.Config, &cfg) != nil || (cfg.Type != "" && cfg.Type != existing.Type) || len(cfg.ResourceIDs) > 0 ||
			!reflect.DeepEqual(cfg.Settings, saved.Settings) || len(cfg.Credentials) > 0 && !patch {
			return datasource.ErrInvalidConfig
		}
	}
	// Omit config from the update so a concurrent token rotation cannot be rolled back.
	ds.Config = nil
	ds.Type = existing.Type
	return nil
}

func (s *DataSourceService) saveGitCredentials(ctx context.Context, ds *types.DataSource, credentials map[string]any) (*types.DataSource, error) {
	cfg, err := ds.ParseConfig()
	if err != nil || cfg == nil {
		return nil, datasource.ErrInvalidConfig
	}
	cfg.Credentials = credentials
	updated := *ds
	updated.Config, err = encodeGitConfig(ds.Name, cfg)
	if err != nil {
		return nil, err
	}
	if credentials != nil {
		if err := s.validateDataSourceConfig(ctx, &updated, false); err != nil {
			return nil, err
		}
	}
	if err := s.dsRepo.PatchSyncSettings(ctx, &updated, ds.Config, []string{"config"}); err != nil {
		return nil, err
	}
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceUpdated,
		"data_source", ds.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": ds.Name, "type": ds.Type, "changed_fields": []string{"credentials"}})
	return &updated, nil
}

func validateGitInput(ds *types.DataSource) error {
	if ds.ErrorMessage != "" || ds.LastSyncAt != nil || len(ds.LastSyncResult) > 0 || len(ds.LastSyncCursor) > 0 || ds.LatestSyncLog != nil || ds.DeletedAt.Valid ||
		(ds.Status != "" && ds.Status != types.DataSourceStatusActive && ds.Status != types.DataSourceStatusPaused) ||
		(ds.SyncMode != "" && ds.SyncMode != types.SyncModeIncremental && ds.SyncMode != types.SyncModeFull) ||
		(ds.ConflictStrategy != "" && ds.ConflictStrategy != types.ConflictStrategyOverwrite && ds.ConflictStrategy != types.ConflictStrategySkip) {
		return datasource.ErrInvalidConfig
	}
	return checkGitManual(ds)
}

func checkGitManual(ds *types.DataSource) error {
	if ds.SyncDeletions || ds.SyncSchedule != "" {
		return errors.New("git sources require manual sync with deletions disabled")
	}
	return nil
}

func (s *DataSourceService) readGitSource(ctx context.Context, id string) (*types.DataSource, error) {
	ds, err := s.GetDataSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkGitManual(ds); err != nil {
		return nil, err
	}
	return ds, nil
}

func (s *DataSourceService) unlinkGitSource(ctx context.Context, ds *types.DataSource) error {
	if err := s.checkGitUnlink(ctx, ds); err != nil {
		return err
	}
	store, ok := s.dsRepo.(interfaces.GitUnlinkRepository)
	if !ok {
		return datasource.ErrInvalidConfig
	}
	if s.gitCache == nil {
		return store.DeleteGitSource(ctx, ds, func() error { return nil })
	}
	var cfg types.DataSourceConfig
	if json.Unmarshal(ds.Config, &cfg) != nil {
		return datasource.ErrInvalidConfig
	}
	return s.gitCache.Unlink(ctx, ds.TenantID, ds.ID, &cfg, func(ctx context.Context, cleanup func() error) error {
		return store.DeleteGitSource(ctx, ds, cleanup)
	})
}

func (s *DataSourceService) checkGitUnlink(ctx context.Context, ds *types.DataSource) error {
	docs, err := s.knowledgeService.ListKnowledgeByKnowledgeBaseID(types.WithExecutionTenant(ctx, ds.TenantID), ds.KnowledgeBaseID)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		if doc.GetMetadata()["datasource_id"] == ds.ID {
			return errors.New("git source still has linked documents")
		}
	}
	return nil
}

func (s *DataSourceService) ValidateGitCredentials(ctx context.Context, kbID string, settings, credentials map[string]any) error {
	ds := &types.DataSource{TenantID: types.CallerFromContext(ctx).TenantID, KnowledgeBaseID: kbID, Type: types.ConnectorTypeGitRepo}
	if err := s.authorizeGitSource(ctx, ds); err != nil {
		return err
	}
	cfg := &types.DataSourceConfig{Type: ds.Type, Settings: settings, Credentials: credentials}
	if err := prepareGitSubmission("", cfg); err != nil {
		return err
	}
	connector, err := s.connectorRegistry.Get(ds.Type)
	if err != nil {
		return err
	}
	return connector.Validate(ctx, cfg)
}

type GitSnapshotCache interface {
	ResolveHead(context.Context, *types.DataSourceConfig) (string, error)
	ReadConfirmed(context.Context, uint64, string, func(context.Context) (*types.DataSourceConfig, error), string, map[string]string, int64) (map[string][]byte, error)
	ReadManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64) (gitrepo.ManifestResult, error)
	WithManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *gitrepo.Rules, limit int64, use func(context.Context, gitrepo.ManifestResult) error) error
	Unlink(ctx context.Context, tenant uint64, source string, cfg *types.DataSourceConfig, remove func(context.Context, func() error) error) error
	WithSnapshot(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), use func(ctx context.Context, dir, sha string) error) error
}

func (s *DataSourceService) WithGitSnapshot(ctx context.Context, id string, use func(ctx context.Context, dir, sha string) error) error {
	if use == nil {
		return datasource.ErrInvalidConfig
	}
	source, err := s.gitSource(ctx, id)
	if err != nil {
		return err
	}
	return s.gitCache.WithSnapshot(ctx, source.tenant, id, source.load, use)
}

type gitSourceLoader struct {
	tenant  uint64
	load    func(context.Context) (*types.DataSourceConfig, error)
	current *types.DataSource
}

func (s *DataSourceService) gitSource(ctx context.Context, id string) (*gitSourceLoader, error) {
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if ds.Type != types.ConnectorTypeGitRepo || ds.ID != id || s.gitCache == nil {
		return nil, datasource.ErrInvalidConfig
	}
	cfg, err := ds.ParseConfig()
	if err != nil || validateGitConfig(ds.Name, cfg) != nil {
		return nil, datasource.ErrInvalidConfig
	}
	source := &gitSourceLoader{tenant: ds.TenantID}
	source.load = func(ctx context.Context) (*types.DataSourceConfig, error) {
		current, err := s.readGitSource(ctx, id)
		if err != nil {
			return nil, err
		}
		if current.Type != types.ConnectorTypeGitRepo || current.ID != id || current.TenantID != ds.TenantID || current.KnowledgeBaseID != ds.KnowledgeBaseID {
			return nil, datasource.ErrInvalidConfig
		}
		fresh, err := current.ParseConfig()
		if err != nil || validateGitConfig(current.Name, fresh) != nil || !reflect.DeepEqual(fresh.Settings, cfg.Settings) {
			return nil, datasource.ErrInvalidConfig
		}
		source.current = current
		return fresh, nil
	}
	return source, nil
}

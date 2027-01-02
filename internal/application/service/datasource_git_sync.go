package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
)

func prepareGitPolicy(ctx context.Context, cfg *types.DataSourceConfig) error {
	policy := cfg.GitSync
	if policy == nil {
		return nil
	}
	if policy.Mode == "manual" {
		if policy.Schedule != "" || policy.SyncDeletions != nil && *policy.SyncDeletions {
			return datasource.ErrInvalidConfig
		}
		cfg.GitSync = nil
		return nil
	}
	if policy.Mode != "automatic" {
		return datasource.ErrInvalidConfig
	}
	switch policy.Schedule {
	case "":
		policy.Schedule = "0 */30 * * * *"
	case "0 */5 * * * *", "0 */15 * * * *", "0 */30 * * * *", "0 0 * * * *", "0 0 */6 * * *", "0 0 */12 * * *", "0 0 2 * * *":
	default:
		return datasource.ErrInvalidConfig
	}
	if policy.SyncDeletions == nil {
		policy.SyncDeletions = new(true)
	}
	policy.AuthorizedBy = types.CallerFromContext(ctx).UserID
	in, out, _, err := previewRules(policy.Include, policy.Exclude)
	if err != nil {
		return err
	}
	policy.Include, policy.Exclude = in, out
	return nil
}

func gitRulesContainToken(policy *types.GitSyncPolicy, token string) bool {
	if policy == nil || token == "" {
		return false
	}
	for _, rules := range [][]string{policy.Include, policy.Exclude} {
		for _, rule := range rules {
			if strings.Contains(rule, token) {
				return true
			}
		}
	}
	return false
}

type gitSettingsChange struct {
	original, updated           *types.DataSource
	config                      *types.DataSourceConfig
	branchChanged, rulesChanged bool
}

func (s *DataSourceService) gitSettingsChange(ctx context.Context, id string, req types.GitSyncSettings) (*gitSettingsChange, error) {
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	var cfg types.DataSourceConfig
	if ds.Type != types.ConnectorTypeGitRepo || !req.SnapshotAuthorized || json.Unmarshal(ds.Config, &cfg) != nil || cfg.Settings == nil {
		return nil, datasource.ErrInvalidConfig
	}
	reader, ok := s.dsRepo.(interfaces.GitPreviewRepository)
	if !ok {
		return nil, errGitBindings
	}
	if err := reader.CheckGitPreviewMember(ctx, ds.TenantID, types.CallerFromContext(ctx).UserID); err != nil {
		return nil, err
	}

	changed := cfg.Settings["branch"] != req.Branch
	cfg.Settings["branch"] = req.Branch
	previous := cfg.GitSync
	enabling := previous == nil
	cfg.GitSync = &req.Policy
	if err := prepareGitPolicy(ctx, &cfg); err != nil {
		return nil, err
	}
	updated := *ds
	if req.Name != "" {
		updated.Name = strings.TrimSpace(req.Name)
		if _, long := types.NameTooLong(updated.Name); long || updated.Name == "" {
			return nil, datasource.ErrInvalidConfig
		}
	}
	updated.Config, err = json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	parsed, err := updated.ParseConfig()
	if err != nil || validateGitConfig(updated.Name, parsed) != nil {
		return nil, datasource.ErrInvalidConfig
	}
	if _, _, err := gitrepo.BindingScope(&updated); err != nil {
		return nil, err
	}
	if previous == nil {
		previous = &types.GitSyncPolicy{Include: []string{"**"}}
	}
	rulesChanged := cfg.GitSync != nil && (!slices.Equal(previous.Include, cfg.GitSync.Include) || !slices.Equal(previous.Exclude, cfg.GitSync.Exclude))
	if enabling && rulesChanged && !changed && req.PreviewID == "" {
		bindings, err := reader.ReadGitBranchBindings(ctx, ds)
		if err != nil {
			return nil, err
		}
		rulesChanged = slices.ContainsFunc(bindings, func(b types.GitBinding) bool { return b.Owned })
	}
	return &gitSettingsChange{rulesChanged: rulesChanged, original: ds, updated: &updated, config: parsed, branchChanged: changed}, nil
}

func (s *DataSourceService) PreviewGitSettings(ctx context.Context, id string, req types.GitSyncSettings) (*types.GitPreview, error) {
	change, err := s.gitSettingsChange(ctx, id, req)
	if err != nil {
		return nil, err
	}
	p, err := s.previewGitSettings(ctx, change)
	if err != nil {
		return nil, err
	}
	return s.saveGitPreview(ctx, p)
}

func (s *DataSourceService) previewGitSettings(ctx context.Context, change *gitSettingsChange) (*types.GitPreview, error) {
	ds := change.updated
	include, exclude := []string{"**"}, []string{}
	if policy := change.config.GitSync; policy != nil {
		include, exclude = policy.Include, policy.Exclude
	}
	p, err := s.computeGitSourcePreview(ctx, ds.ID, gitPreviewOptions{include: include, exclude: exclude, change: change})
	if err != nil {
		return nil, err
	}
	if change.rulesChanged && !change.branchChanged {
		rules, err := gitrepo.CompileRules(include, exclude)
		if err != nil {
			return nil, err
		}
		for _, c := range rules.RemovedFromScope(p.Changes) {
			p.ScopeRemoved = append(p.ScopeRemoved, c.Path)
		}
	}
	p.Confirmable = false
	p.DisableVersion = 0
	return p, nil
}

func (s *DataSourceService) verifyGitReauthorization(ctx context.Context, change *gitSettingsChange) error {
	ds := change.original
	store, ok := s.dsRepo.(gitScheduleStore)
	if !ok || s.gitCache == nil {
		return errGitBindings
	}
	key, scoped := types.TenantAPIKeyScopeFromContext(ctx)
	if scoped && key.KeyID == 0 {
		return datasource.ErrDataSourceNotFound
	}
	if err := store.CheckGitActor(ctx, ds, types.CallerFromContext(ctx).UserID, key.KeyID); err != nil {
		return err
	}
	sha, err := s.gitCache.ResolveHead(ctx, change.config)
	if err != nil {
		return err
	}
	if !validGitHash(sha) {
		return types.ErrGitPreviewInvalid
	}
	if change.config.GitSync == nil && !change.branchChanged {
		original, err := ds.ParseConfig()
		if err != nil {
			return err
		}
		if original.GitSync == nil {
			change.updated.Config = ds.Config
		}
	}
	return nil
}

func (s *DataSourceService) ConfigureGitSync(ctx context.Context, id string, req types.GitSyncSettings) (*types.GitSyncPolicy, error) {
	change, err := s.gitSettingsChange(ctx, id, req)
	if err != nil {
		return nil, err
	}
	var scope *types.GitPreview
	if change.rulesChanged && !change.branchChanged && req.PreviewID == "" {
		fresh, err := s.previewGitSettings(ctx, change)
		if err != nil {
			return nil, err
		}
		if len(fresh.ScopeRemoved) > 0 {
			return nil, types.ErrGitPreviewInvalid
		}
	}
	if change.branchChanged || change.rulesChanged && req.PreviewID != "" {
		if req.PreviewID == "" {
			return nil, types.ErrGitPreviewInvalid
		}
		saved, err := s.GetGitPreview(ctx, id, req.PreviewID)
		if err != nil {
			return nil, err
		}
		fresh, err := s.previewGitSettings(ctx, change)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(saved.ScopeRemoved, fresh.ScopeRemoved) || saved.Confirmable || saved.ConfigVersion != fresh.ConfigVersion || saved.BindingVersion != fresh.BindingVersion ||
			saved.SHA != fresh.SHA || saved.RulesDigest != fresh.RulesDigest || !slices.Equal(saved.Changes, fresh.Changes) {
			return nil, types.ErrGitPreviewInvalid
		}
		if len(saved.ScopeRemoved) > 0 {
			scope = saved
		}
	}
	ds := change.original
	fields := []string{"config"}
	reauthorize := ds.ErrorMessage == repository.GitAuthorizationFailed
	if reauthorize {
		if err := s.verifyGitReauthorization(ctx, change); err != nil {
			return nil, err
		}
		fields = append(fields, "git_reauthorize")
	}
	if change.updated.Name != ds.Name {
		fields = append(fields, "name")
	}
	if scope != nil {
		store, ok := s.dsRepo.(interface {
			ApplyGitScope(context.Context, *types.DataSource, *types.DataSource, []string, *types.GitPreview, func([]types.GitBinding) string) error
		})
		if !ok {
			return nil, errGitBindings
		}
		err = store.ApplyGitScope(ctx, ds, change.updated, fields, scope, gitDigest[types.GitBinding])
	} else {
		err = s.dsRepo.PatchSyncSettings(ctx, change.updated, ds.Config, fields)
	}
	if err != nil {
		return nil, err
	}
	recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceUpdated, "data_source", id, types.AuditOutcomeSuccess, map[string]any{"type": ds.Type, "changed_fields": append([]string{"git_sync"}, fields[1:]...)})
	if !reauthorize && scope != nil && scope.Counts[types.GitAdded]+scope.Counts[types.GitUpdated]+scope.Counts[types.GitRestore] == 0 {
		return change.config.GitSync, nil
	}
	if change.branchChanged || change.rulesChanged || reauthorize && change.config.GitSync != nil {
		if _, _, err := s.ReconcileGit(ctx, id); err != nil {
			return change.config.GitSync, types.ErrGitReconcileAfterSave
		}
	}
	return change.config.GitSync, nil
}

func (s *DataSourceService) publishGitSnapshot(ctx context.Context, ds *types.DataSource, version, sha string) (*types.GitPreviewTask, error) {
	id := ds.ID
	cfg, err := ds.ParseConfig()
	if err != nil || ds.Type != types.ConnectorTypeGitRepo || cfg == nil || cfg.GitSync == nil ||
		cfg.GitSync.Mode != "automatic" || cfg.GitSync.AuthorizedBy == "" {
		return nil, datasource.ErrInvalidConfig
	}
	reader, ok := s.dsRepo.(interfaces.GitPreviewRepository)
	if !ok {
		return nil, errGitBindings
	}
	if err := reader.CheckGitPreviewMember(ctx, ds.TenantID, cfg.GitSync.AuthorizedBy); err != nil {
		return nil, err
	}
	p, err := s.computeGitSourcePreview(ctx, id, gitPreviewOptions{include: cfg.GitSync.Include, exclude: cfg.GitSync.Exclude, automatic: true})
	if err != nil {
		return nil, err
	}
	if p.SHA != sha || p.ConfigVersion != version || p.ConfigVersion != gitrepo.ConfigVersion(ds, utils.GetMaxFileSize()) {
		return nil, types.ErrGitPreviewInvalid
	}
	store, ok := s.dsRepo.(gitScheduleStore)
	if !ok {
		return nil, errGitBindings
	}
	if err := store.CheckGitActor(ctx, ds, cfg.GitSync.AuthorizedBy, 0); err != nil {
		return nil, err
	}
	if len(p.Changes) == 0 {
		return &types.GitPreviewTask{Status: types.GitCheckUnchanged}, nil
	}
	if _, err := s.saveGitPreview(ctx, p); err != nil {
		return nil, err
	}
	disable := slices.ContainsFunc(p.Changes, func(c types.GitChange) bool {
		return c.Kind == types.GitPendingDisable && c.Reason == "disable_after_index"
	})
	task, err := s.PublishGit(ctx, id, p.ID, disable)
	if err == nil && p.RewrittenFrom != "" {
		recordKBActivity(ctx, s.audit, ds.TenantID, ds.KnowledgeBaseID, types.AuditActionDataSourceSyncStarted, "data_source", id, types.AuditOutcomeSuccess, map[string]any{"event": "git_history_rewritten", "previous_sha": p.RewrittenFrom, "sha": p.SHA, "task_id": task.ID})
	}
	return task, err
}

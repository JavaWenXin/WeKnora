package service

import (
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"slices"
)

func planGitVisibility(ds *types.DataSource, p *types.GitPreview, bindings map[string]types.GitBinding, docs types.GitDocuments, automatic bool) error {
	cfg, err := ds.ParseConfig()
	if err != nil {
		return err
	}
	if cfg == nil || cfg.GitSync == nil || cfg.GitSync.Mode != "automatic" {
		if automatic {
			return types.ErrGitPreviewInvalid
		}
		return nil
	}
	policy := cfg.GitSync
	if !slices.Equal(policy.Include, p.Include) || !slices.Equal(policy.Exclude, p.Exclude) {
		if automatic {
			return types.ErrGitPreviewInvalid
		}
		p.DisableVersion = 0
		return nil
	}
	rules, err := gitrepo.CompileRules(p.Include, p.Exclude)
	if err != nil {
		return err
	}
	enabled, missing := 0, 0
	for _, b := range bindings {
		if doc, ok := docs.ByID[b.KnowledgeID]; b.Owned && ok && !doc.Disabled {
			enabled++
		}
	}
	for _, c := range p.Changes {
		if c.Kind == types.GitPendingDisable && rules.Match(c.Path) {
			missing++
		}
	}
	deletions := policy.SyncDeletions != nil && *policy.SyncDeletions
	p.Guarded = deletions && types.GitDisableRequiresApproval(missing, enabled)
	if !automatic {
		return nil
	}
	p.Automatic = true
	p.Confirmable = !p.ZeroMatches || p.Counts[types.GitPendingDisable] > 0
	for i := range p.Changes {
		c := &p.Changes[i]
		if c.RestoreTaskID != "" && !bindings[c.Path].AutoDisabled {
			p.Counts[c.Kind]--
			p.Counts[types.GitSkipped]++
			c.Kind, c.Reason, c.RestoreTaskID = types.GitSkipped, "manual_disable", ""
			continue
		}
		if c.Kind != types.GitPendingDisable {
			continue
		}
		switch {
		case !rules.Match(c.Path):
			c.Reason = "scope_review"
		case !deletions:
			c.Reason = "source_deleted"
		case p.Counts[types.GitConflict] > 0 || p.DisableVersion == 0:
			c.Reason = "index_unverified"
		case p.Guarded:
			c.Reason = "approval_required"
		default:
			c.Reason = "disable_after_index"
		}
	}
	return nil
}

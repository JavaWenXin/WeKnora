package service

import (
	"slices"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
)

func planGitVisibility(ds *types.DataSource, p *types.GitPreview, bindings map[string]types.GitBinding, docs types.GitDocuments, automatic bool) error {
	cfg, err := ds.ParseConfig()
	if err != nil {
		return err
	}
	rules, err := gitrepo.CompileRules(p.Include, p.Exclude)
	if err != nil {
		return err
	}
	if cfg == nil || cfg.GitSync == nil || cfg.GitSync.Mode != "automatic" {
		if automatic {
			return types.ErrGitPreviewInvalid
		}
		detectGitRenames(p, rules, bindings)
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
	if automatic {
		detectGitRenames(p, rules, bindings)
	}
	enabled, missing := 0, 0
	for _, doc := range docs.ByID {
		if doc.SourceID == ds.ID && doc.Channel == types.ConnectorTypeGitRepo && doc.Enabled {
			enabled++
		}
	}
	held := false
	conflictedBlobs := map[string]bool{}
	for _, c := range p.Changes {
		if c.Kind == types.GitConflict && c.BlobID != "" {
			conflictedBlobs[c.BlobID] = true
		}
		if c.Kind == types.GitPendingDisable && rules.Match(c.Path) {
			held = held || bindings[c.Path].DisableApprovalPending
			missing++
		}
	}
	deletions := policy.SyncDeletions != nil && *policy.SyncDeletions
	p.Guarded = deletions && (held || missing > 0 && p.ZeroMatches || types.GitDisableRequiresApproval(missing, enabled))
	if !automatic {
		return nil
	}
	p.Automatic = true
	p.Confirmable = len(p.Changes) > 0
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
		case p.Guarded:
			c.Reason = "approval_required"
		case !bindings[c.Path].FingerprintVerified || conflictedBlobs[bindings[c.Path].BlobID] || p.DisableVersion == 0:
			c.Reason = "index_unverified"
		default:
			c.Reason = "disable_after_index"
		}
	}
	return nil
}

func detectGitRenames(p *types.GitPreview, rules *gitrepo.Rules, bindings map[string]types.GitBinding) {
	if p.Counts[types.GitAdded] == 0 || p.Counts[types.GitPendingDisable] == 0 {
		return
	}
	old := map[string][]types.GitBinding{}
	added := map[string]int{}
	for _, c := range p.Changes {
		if c.Kind == types.GitAdded || c.Kind == types.GitConflict {
			added[c.BlobID]++
		}
		if c.Kind == types.GitPendingDisable && rules.Match(c.Path) {
			b := bindings[c.Path]
			old[b.BlobID] = append(old[b.BlobID], b)
		}
	}
	moved := map[string]bool{}
	for i := range p.Changes {
		c := &p.Changes[i]
		if c.Kind != types.GitAdded || c.RecoveryTaskID != "" || added[c.BlobID] != 1 || len(old[c.BlobID]) != 1 {
			continue
		}
		b := old[c.BlobID][0]
		if !b.FingerprintVerified || b.ProcessingVersion != types.GitProcessingVersion || b.FileHash != c.FileHash || len(c.FileHash) != 32 {
			continue
		}
		c.Kind, c.PreviousPath, c.BindingVersion = types.GitRenamed, b.Path, b.Version
		moved[b.Path] = true
		p.Counts[types.GitAdded]--
		p.Counts[types.GitPendingDisable]--
		p.Counts[types.GitRenamed]++
	}
	p.Changes = slices.DeleteFunc(p.Changes, func(c types.GitChange) bool { return moved[c.Path] })
}

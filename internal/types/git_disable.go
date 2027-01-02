package types

const GitDisableTaskVersion = 2

func (p *GitPreview) CanDisable() bool {
	if p == nil || p.PublicationVersion != 1 || p.DisableVersion != 1 || p.Counts[GitPendingDisable] <= 0 {
		return false
	}
	counts := map[string]int{}
	for i, c := range p.Changes {
		if c.Path == "" || i > 0 && p.Changes[i-1].Path >= c.Path {
			return false
		}
		switch c.Kind {
		case GitPendingDisable:
			if c.Reason != "outside_selection" || c.BindingVersion == 0 {
				return false
			}
		case GitUnchanged:
			if c.BindingVersion == 0 || c.RestoreTaskID != "" {
				return false
			}
		case GitSkipped:
			if c.Reason != "unsupported_extension" {
				return false
			}
		default:
			return false
		}
		counts[c.Kind]++
		if counts[c.Kind] > p.Counts[c.Kind] {
			return false
		}
	}
	for kind, n := range p.Counts {
		if n != counts[kind] {
			return false
		}
	}
	return true
}

func (p *GitPreview) DisableSelection(paths []string) ([]GitChange, error) {
	if p != nil && p.Guarded && len(paths) != p.Counts[GitPendingDisable] {
		return nil, ErrGitPreviewInvalid
	}
	if len(paths) == 0 || !p.CanDisable() || len(paths) > p.Counts[GitPendingDisable] {
		return nil, ErrGitPreviewInvalid
	}
	selected := make(map[string]bool, len(paths))
	for _, name := range paths {
		selected[name] = true
	}
	changes := make([]GitChange, 0, len(paths))
	for _, c := range p.Changes {
		if c.Kind == GitPendingDisable && selected[c.Path] {
			changes = append(changes, c)
		}
	}
	if len(changes) != len(paths) {
		return nil, ErrGitPreviewInvalid
	}
	return changes, nil
}

func GitDisableRequiresApproval(planned, enabled int) bool {
	return planned > 0 && (planned >= enabled || planned >= 10 && planned*10 >= enabled*3)
}

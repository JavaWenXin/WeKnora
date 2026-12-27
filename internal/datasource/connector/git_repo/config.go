package git_repo

import (
	"errors"
	"net/url"
	"strings"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/go-git/go-git/v5/plumbing"
)

type target struct {
	provider string
	repoURL  string
	branch   string
}

func parseTarget(cfg *types.DataSourceConfig) (target, error) {
	if cfg == nil {
		return target{}, errors.New("missing git configuration")
	}
	provider, _ := cfg.Settings["provider"].(string)
	if provider != "gitea" && provider != "gitlab" {
		return target{}, errors.New("unsupported git provider")
	}
	if _, ok := cfg.Settings["access_token"]; ok {
		return target{}, errors.New("git token belongs in credentials")
	}
	for key, value := range cfg.Credentials {
		if _, ok := value.(string); key != "access_token" || !ok {
			return target{}, errors.New("invalid git credentials")
		}
	}
	branch, _ := cfg.Settings["branch"].(string)
	if !validBranch(branch) {
		return target{}, errors.New("invalid git branch")
	}
	raw, _ := cfg.Settings["repo_url"].(string)
	token, _ := cfg.Credentials["access_token"].(string)
	if err := validateRepoURL(raw, token); err != nil {
		return target{}, err
	}
	return target{provider: provider, repoURL: raw, branch: branch}, nil
}

func validBranch(branch string) bool {
	return branch != "HEAD" && !strings.HasPrefix(branch, "refs/") && plumbing.NewBranchReferenceName(branch).Validate() == nil
}

func validateRepoURL(raw, token string) error {
	if _, err := parseRepoURL(raw, token); err != nil {
		return err
	}
	return datasource.ValidateConnectorBaseURL(raw)
}

func parseRepoURL(raw, token string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(raw, "?#") || strings.ContainsAny(u.Path, "?#") || strings.Trim(u.Path, "/") == "" {
		return nil, errors.New("invalid HTTPS git repository URL")
	}
	// go-git reconstructs the endpoint using the decoded path.
	if strings.Contains(u.Path, "%") || token != "" && (strings.Contains(u.EscapedPath(), token) || strings.Contains(u.Path, token)) {
		return nil, errors.New("invalid git repository path")
	}
	return u, nil
}

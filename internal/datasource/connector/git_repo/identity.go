package git_repo

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
)

type Identity struct {
	RepoURL, ExternalID, SourceURL string
}

func DocumentIdentity(provider, repo, branch, name, sha string) (Identity, error) {
	if !validBranch(branch) || !ValidPreviewPath(name) || !validObjectID(sha) {
		return Identity{}, errors.New("invalid git document identity")
	}
	var route string
	switch provider {
	case "gitea":
		route = "/src/commit/"
	case "gitlab":
		route = "/-/blob/"
	default:
		return Identity{}, errors.New("unsupported git provider")
	}
	canonical, err := CanonicalRepoURL(repo)
	if err != nil {
		return Identity{}, err
	}
	parts := strings.Split(name, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return Identity{RepoURL: canonical, ExternalID: ExternalID(canonical, branch, name), SourceURL: canonical + route + sha + "/" + strings.Join(parts, "/")}, nil
}

func ExternalID(canonical, branch, name string) string {
	key := fmt.Sprintf("%q/%q/%q", canonical, branch, name)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func CanonicalRepoURL(repo string) (string, error) {
	u, err := parseRepoURL(repo, "")
	if err != nil {
		return "", err
	}
	port := u.Port()
	u.Host = strings.ToLower(strings.TrimSuffix(u.Host, ":"+port))
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", errors.New("invalid git repository port")
		}
		if n != 443 {
			u.Host += ":" + strconv.FormatUint(n, 10)
		}
	}
	u.RawPath = ""
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	relative := strings.TrimPrefix(u.Path, "/")
	if relative == "." || !fs.ValidPath(relative) || strings.ContainsAny(relative, "\\\x00") {
		return "", errors.New("invalid git repository path")
	}
	return u.String(), nil
}

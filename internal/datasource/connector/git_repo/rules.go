package git_repo

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
)

type Rules struct {
	include, exclude []pattern
	PublishedPaths   map[string]bool
	published        map[string]publishedBlob
}

type publishedBlob struct{ id, hash string }

func (r *Rules) SetPublishedBindings(source string, bindings []types.GitBinding) {
	r.PublishedPaths = make(map[string]bool, len(bindings))
	r.published = make(map[string]publishedBlob, len(bindings))
	for _, b := range bindings {
		if !b.Owned || b.IntentID != "" && b.KnowledgeID == "" {
			continue
		}
		r.PublishedPaths[b.Path] = true
		if !b.FingerprintVerified || b.IntentID != "" || b.ManuallyModified || source == "" || b.DataSourceID != source || b.KnowledgeID == "" || b.Version == 0 || b.ProcessingVersion != types.GitProcessingVersion ||
			b.ExternalID == "" || b.SourceURL == "" || !validObjectID(b.PublishedSHA) || !validObjectID(b.BlobID) || len(b.FileHash) != md5.Size*2 || strings.ToLower(b.FileHash) != b.FileHash {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, b.TargetVersion); err != nil {
			continue
		}
		if _, err := hex.DecodeString(b.FileHash); err != nil {
			continue
		}
		r.published[b.Path] = publishedBlob{id: b.BlobID, hash: b.FileHash}
	}
}

type pattern struct {
	raw   string
	parts []string
}

func CompileRules(include, exclude []string) (*Rules, error) {
	if len(include) == 0 {
		return nil, fmt.Errorf("empty git include list")
	}
	in, err := compilePatterns(include)
	if err != nil {
		return nil, err
	}
	out, err := compilePatterns(exclude)
	if err != nil {
		return nil, err
	}
	return &Rules{include: in, exclude: out}, nil
}

func hasDrivePrefix(name string) bool {
	if len(name) < 3 || name[1:3] != ":/" {
		return false
	}
	c := name[0]
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z'
}

func compilePatterns(values []string) ([]pattern, error) {
	result := make([]pattern, 0, len(values))
	for _, raw := range values {
		if strings.TrimSpace(raw) == "" || !utf8.ValidString(raw) || strings.ContainsAny(raw, "\\\x00") || hasDrivePrefix(raw) {
			return nil, fmt.Errorf("invalid git pattern %q", raw)
		}
		parts := strings.Split(strings.TrimSuffix(raw, "/"), "/")
		for _, part := range parts {
			_, err := path.Match(part, "")
			if err != nil || part == "" || part == "." || part == ".." || part != "**" && strings.Contains(part, "**") {
				return nil, fmt.Errorf("invalid git pattern %q", raw)
			}
		}
		if strings.HasSuffix(raw, "/") {
			parts = append(parts, "*", "**")
		}
		result = append(result, pattern{raw, parts})
	}
	return result, nil
}

func (p pattern) matches(names []string) bool {
	// dp[i] 表示已处理的模式段能匹配前 i 个路径段。
	dp := make([]bool, len(names)+1)
	dp[0] = true
	for _, part := range p.parts {
		if part == "**" {
			for i := range names {
				dp[i+1] = dp[i+1] || dp[i]
			}
			continue
		}
		for i := len(names) - 1; i >= 0; i-- {
			dp[i+1] = false
			if dp[i] {
				dp[i+1], _ = path.Match(part, names[i])
			}
		}
		dp[0] = false
	}
	return dp[len(names)]
}

func (r *Rules) Match(path string) bool { return r.match(path, nil, nil) }

func (r *Rules) match(name string, inHits, outHits []bool) bool {
	if hasDrivePrefix(name) {
		return false
	}
	parts := strings.Split(name, "/")
	included := matchPatterns(r.include, parts, inHits)
	excluded := matchPatterns(r.exclude, parts, outHits)
	return included && !excluded
}

func matchPatterns(patterns []pattern, parts []string, hits []bool) bool {
	found := false
	for i, p := range patterns {
		if p.matches(parts) {
			if hits == nil {
				return true
			}
			hits[i] = true
			found = true
		}
	}
	return found
}

func unmatched(patterns []pattern, hits []bool) []string {
	var missing []string
	for i, p := range patterns {
		if !hits[i] {
			missing = append(missing, p.raw)
		}
	}
	return missing
}

func (r *Rules) RemovedFromScope(changes []types.GitChange) []types.GitChange {
	var removed []types.GitChange
	for _, c := range changes {
		if c.Kind == types.GitPendingDisable && !r.Match(c.Path) {
			removed = append(removed, c)
		}
	}
	return removed
}

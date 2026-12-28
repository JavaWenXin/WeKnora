package git_repo

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

func BindingScope(ds *types.DataSource) (string, string, error) {
	var cfg types.DataSourceConfig
	if json.Unmarshal(ds.Config, &cfg) != nil {
		return "", "", datasource.ErrInvalidConfig
	}
	raw, _ := cfg.Settings["repo_url"].(string)
	branch, _ := cfg.Settings["branch"].(string)
	canonical, err := CanonicalRepoURL(raw)
	if err != nil || !validBranch(branch) {
		return "", "", datasource.ErrInvalidConfig
	}
	return canonical, branch, nil
}

func Conflict(docs types.GitDocuments, source, external string, b types.GitBinding, c types.GitChange) string {
	if b.DataSourceID != "" && b.DataSourceID != source {
		return "other_source"
	}
	if b.IntentID != "" {
		return "publication_in_progress"
	}
	if b.ManuallyModified {
		return "manually_modified"
	}
	for _, id := range docs.External[external] {
		if id != b.KnowledgeID {
			return "existing_source"
		}
	}
	if c.FileHash != "" && docs.Hashes[c.FileHash] {
		return "manual_copy"
	}
	if b.KnowledgeID != "" {
		doc, found := docs.ByID[b.KnowledgeID]
		if doc.ManuallyEdited || doc.EditedChunks || found && b.TargetVersion != "" && doc.UpdatedAt.UTC().Format(time.RFC3339Nano) != b.TargetVersion {
			return "manually_modified"
		}
		if c.Kind == types.GitPendingDisable && !found && b.FileHash == "" {
			return ""
		}
		if b.FileHash == "" || b.TargetVersion == "" || !validObjectID(b.PublishedSHA) || b.SourceURL == "" {
			return "target_unverified"
		}
		if !found {
			return "target_missing"
		}
		if doc.Channel != types.ConnectorTypeGitRepo || doc.SourceID != source || doc.ExternalID != external || doc.FileHash != b.FileHash || doc.FileName != path.Base(c.Path) ||
			doc.Path != c.Path || ExternalID(doc.RepoURL, doc.Branch, doc.Path) != external || doc.PublishedSHA != b.PublishedSHA || doc.BlobID != b.BlobID || doc.SourceURL != b.SourceURL {
			return "manually_modified"
		}
		if b.BlobID == c.BlobID && b.FileHash != c.FileHash {
			return "target_unverified"
		}
		if b.DisabledTaskID != "" || c.RestoreTaskID != "" {
			if b.DisabledTaskID == "" || b.DisabledTaskID != c.RestoreTaskID || !doc.Disabled || !doc.IndexReady && !(c.Kind == types.GitUpdated && doc.Rebuildable) {
				return "restore_conflict"
			}
			return ""
		}
		if !doc.Healthy {
			return "target_unhealthy"
		}
		return ""
	}
	if docs.Names[path.Base(c.Path)] {
		return "manual_name"
	}
	return ""
}

func ConfigVersion(ds *types.DataSource, limit int64) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, value := range []string{ds.UpdatedAt.UTC().String(), string(ds.Config), types.GitProcessingVersion, strconv.FormatInt(limit, 10)} {
		if enc.Encode(value) != nil {
			return ""
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

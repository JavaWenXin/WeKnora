package repository

import (
	"encoding/json"
	"path"
	"time"

	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func renameGitDocument(tx *gorm.DB, ds *types.DataSource, p *types.GitPreview, c types.GitChange, b types.GitBinding, result *types.GitPublishResult) error {
	if !p.Automatic || !b.FingerprintVerified || !b.Owned || b.DataSourceID != ds.ID || b.Path != c.PreviousPath || b.Version != c.BindingVersion || b.BlobID != c.BlobID || b.FileHash != c.FileHash || b.IntentID != "" || b.DisabledTaskID != "" {
		return types.ErrGitPreviewInvalid
	}
	cfg, err := ds.ParseConfig()
	if err != nil {
		return err
	}
	provider, _ := cfg.Settings["provider"].(string)
	repo, _ := cfg.Settings["repo_url"].(string)
	branch, _ := cfg.Settings["branch"].(string)
	id, err := gitrepo.DocumentIdentity(provider, repo, branch, c.Path, p.SHA)
	if err != nil {
		return err
	}
	item := gitDisableItem{KnowledgeID: b.KnowledgeID, TargetVersion: b.TargetVersion}
	if err := lockDisableTargets(tx, p, []gitDisableItem{item}, "enabled"); err != nil {
		return err
	}
	var k types.Knowledge
	if err := tx.Select("id,metadata").Where("tenant_id=? AND knowledge_base_id=? AND id=?", ds.TenantID, ds.KnowledgeBaseID, b.KnowledgeID).Take(&k).Error; err != nil {
		return err
	}
	meta, err := k.Metadata.Map()
	if err != nil {
		return err
	}
	meta["external_id"], meta["path"], meta["source_url"], meta["published_sha"] = id.ExternalID, c.Path, id.SourceURL, p.SHA
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	name := path.Base(c.Path)
	if err := gitCAS(tx.Table("knowledges").Where("tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL", ds.TenantID, ds.KnowledgeBaseID, b.KnowledgeID).Updates(map[string]any{"metadata": types.JSON(data), "file_name": name, "title": name, "updated_at": now})); err != nil {
		return err
	}
	scope := func(table string) *gorm.DB {
		return tx.Table(table).Where("tenant_id=? AND knowledge_base_id=? AND data_source_id=? AND branch=? AND path=? AND knowledge_id=?", ds.TenantID, ds.KnowledgeBaseID, ds.ID, branch, b.Path, b.KnowledgeID)
	}
	if err := gitCAS(scope("git_bindings").Where("version=? AND manually_modified=false", b.Version).Updates(map[string]any{"path": c.Path, "version": b.Version + 1})); err != nil {
		return err
	}
	if err := gitCAS(scope("git_publications").Where("external_id=? AND intent_id='' AND target_version=?", b.ExternalID, b.TargetVersion).Updates(map[string]any{"disable_approval_pending": false, "path": c.Path, "external_id": id.ExternalID, "source_url": id.SourceURL, "published_sha": p.SHA, "task_id": result.TaskID, "binding_version": b.Version, "target_version": now.Format(time.RFC3339Nano)})); err != nil {
		return err
	}
	result.Status, result.Reason, result.KnowledgeID, result.PublishedSHA, result.ExternalID, result.SourceURL = "completed", "renamed", b.KnowledgeID, p.SHA, id.ExternalID, id.SourceURL
	return nil
}

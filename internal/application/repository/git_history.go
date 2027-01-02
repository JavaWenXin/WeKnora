package repository

import (
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// 浅快照只提供直接父提交，保留最近的已知边，缺失的祖先按未知处理。
func recordGitHistory(db *gorm.DB, p *types.GitPreview) error {
	if len(p.History) != 1 {
		return types.ErrGitPreviewInvalid
	}
	var rows []gitPreviewRecord
	err := db.Table("git_previews p").Select("p.*").
		Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").
		Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND t.publication_version=1 AND t.status<>'pending'", p.TenantID, p.KnowledgeBaseID, p.DataSourceID).
		Order("t.created_at DESC,t.id DESC").Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return err
	}
	row := rows[0]
	var last struct {
		BranchScope string            `json:"branch_scope"`
		History     []types.GitCommit `json:"history"`
	}
	if row.checksum() != row.Digest || json.Unmarshal([]byte(row.Payload), &last) != nil {
		return types.ErrGitPreviewInvalid
	}
	if last.BranchScope != p.BranchScope || len(last.History) == 0 {
		return nil
	}
	old := last.History[0].SHA
	graph := map[string]types.GitCommit{p.SHA: p.History[0]}
	for _, commit := range last.History {
		if len(p.History) >= 64 {
			break
		}
		if _, seen := graph[commit.SHA]; seen {
			continue
		}
		graph[commit.SHA] = commit
		p.History = append(p.History, commit)
	}
	if old == p.SHA {
		return nil
	}
	ancestors, _ := gitAncestors(graph, old, nil)
	// 新提交的全部父链都已到达根或旧提交的严格祖先时，才能排除快进。
	delete(ancestors, old)
	current, complete := gitAncestors(graph, p.SHA, ancestors)
	if !current[old] && complete {
		p.RewrittenFrom = old
	}
	return nil
}

func gitAncestors(graph map[string]types.GitCommit, head string, stop map[string]bool) (map[string]bool, bool) {
	pending := []string{head}
	seen := map[string]bool{}
	complete := true
	for len(pending) > 0 {
		id := pending[0]
		pending = pending[1:]
		if seen[id] || stop[id] {
			continue
		}
		seen[id] = true
		c := graph[id]
		if len(c.Parents) == 0 && !c.Root {
			complete = false
		}
		pending = append(pending, c.Parents...)
	}
	return seen, complete
}

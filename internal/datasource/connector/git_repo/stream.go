package git_repo

import (
	"context"
	"path"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

var _ datasource.FullStreamingConnector = (*Connector)(nil)

type ConfirmedReader func(context.Context, map[string]string) (map[string][]byte, error)

type confirmedBatch struct {
	config     *types.DataSourceConfig
	checkpoint types.GitCheckpoint
	rows       []types.GitPublishResult
	read       ConfirmedReader
}

// 仅绑定已确认快照的实例可执行；注册表中的连接器始终没有批次。
func NewConfirmedConnector(config *types.DataSourceConfig, checkpoint types.GitCheckpoint, rows []types.GitPublishResult, read ConfirmedReader) *Connector {
	return &Connector{batch: &confirmedBatch{config, checkpoint, rows, read}}
}

func (c *Connector) FetchFullStream(ctx context.Context, config *types.DataSourceConfig, cursor *types.SyncCursor, h datasource.StreamHandler) (*types.SyncCursor, error) {
	return c.FetchStream(ctx, config, cursor, h)
}

func (c *Connector) FetchStream(ctx context.Context, config *types.DataSourceConfig, cursor *types.SyncCursor, h datasource.StreamHandler) (*types.SyncCursor, error) {
	b := c.batch
	if b == nil || b.read == nil || config == nil || b.config != config || h == nil {
		return nil, datasource.ErrGitPreviewRequired
	}
	cp, err := types.ParseGitCheckpoint(cursor)
	if err != nil || cp != b.checkpoint {
		return nil, types.ErrGitPreviewInvalid
	}
	provider, _ := config.Settings["provider"].(string)
	repo, _ := config.Settings["repo_url"].(string)
	branch, _ := config.Settings["branch"].(string)
	start := cp.NextOrdinal
	var files map[string][]byte
	for i, row := range b.rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i%100 == 0 {
			selected := make(map[string]string)
			for j, item := range b.rows[i:min(i+100, len(b.rows))] {
				if item.TaskID != cp.TaskID || item.Ordinal != start+i+j {
					return nil, types.ErrGitPreviewInvalid
				}
				if item.Status == "queued" {
					selected[item.Path] = item.BlobID
				}
			}
			files = nil
			if len(selected) > 0 {
				files, err = b.read(ctx, selected)
				if err != nil {
					return nil, err
				}
				if len(files) != len(selected) {
					return nil, types.ErrGitPreviewInvalid
				}
			}
		}
		switch row.Status {
		case "completed", "skipped":
			if row.Ordinal == cp.NextOrdinal {
				cp.NextOrdinal++
			}
		case "queued":
			content, ok := files[row.Path]
			if !ok || row.Kind != types.GitAdded && row.Kind != types.GitUpdated && !row.RepairTarget() {
				return nil, types.ErrGitPreviewInvalid
			}
			id, err := DocumentIdentity(provider, repo, branch, row.Path, cp.SHA)
			if err != nil {
				return nil, err
			}
			name := path.Base(row.Path)
			item := types.FetchedItem{ExternalID: id.ExternalID, FileName: name, Title: name, Content: content, Metadata: map[string]string{"path": row.Path, "published_sha": cp.SHA, "blob_id": row.BlobID, "repo_url": id.RepoURL, "branch": branch, "source_url": id.SourceURL, "external_id": id.ExternalID}}
			if err := h.Emit(ctx, item); err != nil {
				return nil, err
			}
		case "submitted", "processing", "uncertain", "failed":
		default:
			return nil, types.ErrGitPreviewInvalid
		}
		if (i+1)%100 == 0 || i+1 == len(b.rows) {
			if err := h.Checkpoint(ctx, cp.Cursor()); err != nil {
				return nil, err
			}
		}
	}
	return cp.Cursor(), nil
}

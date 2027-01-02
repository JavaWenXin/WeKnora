package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/uuid"
)

const GitPreviewEntryLimit = types.GitPreviewEntryLimit

// 仅非 nil 空切片表示查询成功且无历史映射，避免读取失败时将全部文件标为新增。
type GitBindingReader interface {
	ReadGitBindings(ctx context.Context, tenant uint64, kb, source string) ([]types.GitBinding, error)
}

func BuildDiff(entries []gitrepo.Entry, previous []types.GitBinding) []types.GitChange {
	remaining := make(map[string]types.GitBinding, len(previous))
	for _, b := range previous {
		remaining[b.Path] = b
	}
	changes := make([]types.GitChange, 0, len(entries))
	for _, e := range entries {
		b, found := remaining[e.Path]
		delete(remaining, e.Path)
		c := types.GitChange{Path: e.Path, BlobID: e.BlobID, FileHash: e.FileHash, Size: e.Size, BindingVersion: b.Version}
		switch {
		case e.Reason != "":
			c.Kind, c.Reason = types.GitSkipped, e.Reason
		case !found:
			c.Kind = types.GitAdded
		case !b.Owned:
			c.Kind, c.Reason = types.GitConflict, "other_source"
		case b.IntentID != "":
			c.Kind, c.Reason = types.GitConflict, "publication_in_progress"
		case b.ManuallyModified:
			c.Kind, c.Reason = types.GitConflict, "manually_modified"
		case b.BlobID != e.BlobID:
			c.Kind, c.Reason = types.GitUpdated, "blob_changed"
		case b.ProcessingVersion != types.GitProcessingVersion:
			c.Kind, c.Reason = types.GitUpdated, "processing_changed"
		default:
			c.Kind = types.GitUnchanged
		}
		if b.DisabledTaskID != "" && (c.Kind == types.GitUpdated || c.Kind == types.GitUnchanged) {
			if c.Kind == types.GitUnchanged {
				c.Kind = types.GitRestore
			}
			c.Reason = "restore"
			c.RestoreTaskID = b.DisabledTaskID
		}
		changes = append(changes, c)
	}
	for _, b := range remaining {
		if !b.Owned || b.DisabledTaskID != "" || b.IntentID != "" && b.KnowledgeID == "" {
			continue
		}
		c := types.GitChange{Path: b.Path, Kind: types.GitPendingDisable, Reason: "outside_selection", BindingVersion: b.Version}
		if b.ManuallyModified {
			c.Kind, c.Reason = types.GitConflict, "manually_modified"
		}
		changes = append(changes, c)
	}
	slices.SortFunc(changes, func(a, b types.GitChange) int { return strings.Compare(a.Path, b.Path) })
	return changes
}

func previewRules(include, exclude []string) ([]string, []string, *gitrepo.Rules, error) {
	if len(include) > 128 || len(exclude) > 128-len(include) {
		return nil, nil, nil, datasource.ErrInvalidConfig
	}
	budget := 16 << 10
	for _, list := range [][]string{include, exclude} {
		for _, raw := range list {
			budget -= len(raw)
			if budget < 0 || len(raw) > 1024 || strings.Count(raw, "/") > 128 {
				return nil, nil, nil, datasource.ErrInvalidConfig
			}
		}
	}
	normalize := func(values []string) []string {
		v := append([]string{}, values...)
		slices.Sort(v)
		return slices.Compact(v)
	}
	in, out := normalize(include), normalize(exclude)
	rules, err := gitrepo.CompileRules(in, out)
	if err != nil {
		return nil, nil, nil, datasource.ErrInvalidConfig
	}
	return in, out, rules, nil
}

func gitDigest[T string | []string | types.GitBinding](values []T) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, v := range values {
		if err := enc.Encode(v); err != nil {
			return ""
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func validGitHash(value string) bool {
	return plumbing.IsHash(value) && !plumbing.NewHash(value).IsZero()
}

func validGitManifest(m gitrepo.ManifestResult) bool {
	if !validGitHash(m.SHA) || len(m.Entries) > GitPreviewEntryLimit {
		return false
	}
	for i, e := range m.Entries {
		if !gitrepo.ValidPreviewPath(e.Path) || i > 0 && m.Entries[i-1].Path >= e.Path || e.Size < 0 || e.Reason != "submodule" && e.Reason != "directory" && !validGitHash(e.BlobID) {
			return false
		}
	}
	return true
}

var errGitAlreadyConfirmed = errors.New("git preview already confirmed")
var errGitBindings = errors.New("git binding snapshot unavailable")

func loadGitManifestBindings(ctx context.Context, r GitBindingReader, ds *types.DataSource, rules *gitrepo.Rules) ([]types.GitBinding, error) {
	rows, err := r.ReadGitBindings(ctx, ds.TenantID, ds.KnowledgeBaseID, ds.ID)
	if errors.Is(err, types.ErrGitPreviewInvalid) {
		return nil, types.ErrGitPreviewInvalid
	}
	if err != nil {
		return nil, errGitBindings
	}
	previous, err := validateGitBindings(rows)
	if err != nil {
		return nil, err
	}
	rules.SetPublishedBindings(ds.ID, previous)
	return previous, nil
}

func validateGitBindings(rows []types.GitBinding) ([]types.GitBinding, error) {
	if rows == nil || len(rows) > GitPreviewEntryLimit {
		return nil, errGitBindings
	}
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b types.GitBinding) int { return strings.Compare(a.Path, b.Path) })
	for i, b := range rows {
		if !gitrepo.ValidPreviewPath(b.Path) ||
			i > 0 && rows[i-1].Path == b.Path || (b.IntentID == "" || b.KnowledgeID != "") && (b.Version == 0 || !validGitHash(b.BlobID) ||
			b.ProcessingVersion == "" || len(b.ProcessingVersion) > 128 || !utf8.ValidString(b.ProcessingVersion)) {
			return nil, errGitBindings
		}
	}
	return rows, nil
}

func (s *DataSourceService) computeGitPreview(ctx context.Context, id string, include, exclude []string, separate ...string) (*types.GitPreview, error) {
	return s.computeGitSourcePreview(ctx, id, gitPreviewOptions{include: include, exclude: exclude, separate: separate})
}

type gitPreviewOptions struct {
	include, exclude, separate []string
	change                     *gitSettingsChange
	automatic                  bool
}

func (s *DataSourceService) computeGitSourcePreview(ctx context.Context, id string, opts gitPreviewOptions) (*types.GitPreview, error) {
	in, out, rules, err := previewRules(opts.include, opts.exclude)
	if err != nil {
		return nil, err
	}
	source, err := s.gitSource(ctx, id)
	if err != nil {
		return nil, err
	}
	reader, ok := s.dsRepo.(interfaces.GitPreviewRepository)
	if !ok {
		return nil, errGitBindings
	}
	change := opts.change
	var previous []types.GitBinding
	limit := utils.GetMaxFileSize()
	load := func(ctx context.Context) (*types.DataSourceConfig, error) {
		if err := reader.CheckGitPreviewMember(ctx, source.tenant, types.CallerFromContext(ctx).UserID); err != nil {
			return nil, err
		}
		cfg, err := source.load(ctx)
		if err != nil {
			return nil, err
		}
		if change == nil && source.current.ErrorMessage == repository.GitAuthorizationFailed {
			return nil, datasource.ErrDataSourceNotFound
		}
		if change != nil {
			if gitrepo.ConfigVersion(source.current, limit) != gitrepo.ConfigVersion(change.original, limit) {
				return nil, types.ErrGitPreviewInvalid
			}
			source.current = change.updated
			cfg = change.config
			rows, err := reader.ReadGitBranchBindings(ctx, source.current)
			if err != nil {
				return nil, err
			}
			previous, err = validateGitBindings(rows)
			if err != nil {
				return nil, err
			}
			rules.SetPublishedBindings(id, previous)
			return cfg, nil
		}
		previous, err = loadGitManifestBindings(ctx, reader, source.current, rules)
		if err != nil {
			return nil, err
		}
		return cfg, nil
	}
	m, err := s.gitCache.ReadManifest(ctx, source.tenant, id, load, rules, limit)
	if err != nil && change == nil {
		return nil, s.gitSnapshotFailure(ctx, source.current, err)
	}
	if err != nil {
		return nil, err
	}
	ds := source.current
	if ds == nil || !validGitManifest(m) {
		return nil, datasource.ErrInvalidConfig
	}

	docs, err := reader.ReadGitDocuments(ctx, ds, previous)
	if err != nil {
		return nil, err
	}
	return buildGitPreview(ctx, ds, in, out, limit, m, previous, docs, opts.separate, opts.automatic)
}

func buildGitPreview(ctx context.Context, ds *types.DataSource, in, out []string, limit int64, m gitrepo.ManifestResult, previous []types.GitBinding, docs types.GitDocuments, separate []string, automatic bool) (*types.GitPreview, error) {
	preview := &types.GitPreview{
		PublicationVersion: 1, CreateSeparate: append([]string(nil), separate...),
		TenantID:         ds.TenantID,
		UserID:           types.CallerFromContext(ctx).UserID,
		KnowledgeBaseID:  ds.KnowledgeBaseID,
		DataSourceID:     ds.ID,
		ConfigVersion:    gitrepo.ConfigVersion(ds, limit),
		BindingVersion:   gitDigest(previous),
		RulesDigest:      gitDigest([][]string{in, out}),
		SHA:              m.SHA,
		Include:          in,
		Exclude:          out,
		UnmatchedInclude: m.Unmatched.Include,
		UnmatchedExclude: m.Unmatched.Exclude,
		Changes:          BuildDiff(m.Entries, previous),
		Counts: map[string]int{
			types.GitAdded: 0, types.GitUpdated: 0, types.GitUnchanged: 0,
			types.GitPendingDisable: 0, types.GitConflict: 0, types.GitSkipped: 0,
		},
	}
	if preview.BindingVersion == "" || preview.ConfigVersion == "" || preview.RulesDigest == "" {
		return nil, datasource.ErrInvalidConfig
	}
	repo, branch, err := gitrepo.BindingScope(ds)
	if err != nil {
		return nil, err
	}
	preview.BranchScope = gitDigest([]string{repo, branch})
	preview.History = []types.GitCommit{{SHA: m.SHA, Parents: m.Parents, Root: m.RootCommit}}
	disableReady := true
	byPath := map[string]types.GitBinding{}
	for _, b := range previous {
		byPath[b.Path] = b
		if b.Owned && (b.IntentID != "" || b.KnowledgeID == "" || b.FileHash == "" || b.DataSourceID != ds.ID) {
			disableReady = false
		}
	}
	choices := map[string]bool{}
	for _, name := range separate {
		if choices[name] {
			return nil, datasource.ErrInvalidConfig
		}
		choices[name] = true
	}
	for i := range preview.Changes {
		c := &preview.Changes[i]
		if c.Kind != types.GitSkipped && c.Kind != types.GitConflict {
			doc := docs.ByID[byPath[c.Path].KnowledgeID]
			if c.Kind == types.GitRestore && !doc.IndexReady && doc.Rebuildable {
				c.Kind = types.GitUpdated
			}
			reason := gitrepo.Conflict(docs, ds.ID, gitrepo.ExternalID(repo, branch, c.Path), byPath[c.Path], *c)
			if old, ok := docs.Recoveries[c.Path]; ok && (reason == "existing_source" || reason == "target_unhealthy" || reason == "manually_modified") && !docs.Hashes[c.FileHash] && c.Kind != types.GitPendingDisable && len(c.FileHash) == 32 && len(c.BlobID) == 40 && (old.BlobID != c.BlobID || old.FileHash == c.FileHash) {
				c.Kind = types.GitUpdated
				if c.BindingVersion == 0 {
					c.Kind = types.GitAdded
				}
				c.RecoveryTaskID = old.TaskID
			} else if reason == "manual_name" && choices[c.Path] {
				delete(choices, c.Path)
				c.CreateSeparate = true
			} else if reason != "" {
				c.Kind, c.Reason = types.GitConflict, reason
			}
		}
		preview.Counts[c.Kind]++
	}
	if len(choices) != 0 {
		return nil, datasource.ErrInvalidConfig
	}
	preview.ZeroMatches = len(m.Entries) == preview.Counts[types.GitSkipped]
	preview.Confirmable = !preview.ZeroMatches
	if disableReady && preview.Counts[types.GitPendingDisable] > 0 {
		preview.DisableVersion = 1
	}
	if err := planGitVisibility(ds, preview, byPath, docs, automatic); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return preview, nil
}

func (s *DataSourceService) PreviewGit(ctx context.Context, id string, include, exclude []string, separate ...string) (*types.GitPreview, error) {
	p, err := s.computeGitPreview(ctx, id, include, exclude, separate...)
	if err != nil {
		return nil, err
	}
	return s.saveGitPreview(ctx, p)
}

func (s *DataSourceService) saveGitPreview(ctx context.Context, p *types.GitPreview) (*types.GitPreview, error) {
	p.ID = uuid.NewString()
	p.ExpiresAt = time.Now().UTC().Add(15 * time.Minute).Truncate(time.Microsecond)
	store, ok := s.dsRepo.(interfaces.GitPreviewRepository)
	if !ok {
		return nil, errGitBindings
	}
	if err := store.SaveGitPreview(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *DataSourceService) loadPreview(ctx context.Context, id, previewID string) (*types.GitPreview, *types.GitPreviewTask, error) {
	ds, err := s.readGitSource(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if ds.Type != types.ConnectorTypeGitRepo || ds.ID != id || previewID == "" {
		return nil, nil, datasource.ErrDataSourceNotFound
	}
	store, ok := s.dsRepo.(interfaces.GitPreviewRepository)
	if !ok {
		return nil, nil, errGitBindings
	}
	return store.LoadGitPreview(ctx, &types.GitPreview{
		ID: previewID, UserID: types.CallerFromContext(ctx).UserID,
		TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: id,
	})
}

func (s *DataSourceService) GetGitPreview(ctx context.Context, id, previewID string) (*types.GitPreview, error) {
	p, task, err := s.loadPreview(ctx, id, previewID)
	if err != nil {
		return nil, err
	}
	if task != nil {
		p.Confirmable = false
		p.DisableVersion = 0
	} else if !time.Now().Before(p.ExpiresAt) {
		return nil, types.ErrGitPreviewInvalid
	}
	return p, nil
}

func (s *DataSourceService) ConfirmGit(ctx context.Context, id, previewID string, confirmRemoval bool) (*types.GitPreviewTask, error) {
	return s.confirmGit(ctx, id, previewID, confirmRemoval, false)
}

func (s *DataSourceService) PublishGit(ctx context.Context, id, previewID string, confirmRemoval bool) (*types.GitPreviewTask, error) {
	return s.confirmGit(ctx, id, previewID, confirmRemoval, true)
}

func (s *DataSourceService) confirmGit(ctx context.Context, id, previewID string, confirmRemoval, publish bool) (*types.GitPreviewTask, error) {
	p, task, err := s.loadPreview(ctx, id, previewID)
	if task != nil && task.PublicationVersion == types.GitDisableTaskVersion {
		return nil, types.ErrGitPreviewInvalid
	}
	if err != nil || task != nil {
		return task, err
	}
	if p.Automatic && ctx.Value(gitCheckKey{}) == nil {
		return nil, types.ErrGitPreviewInvalid
	}
	if !time.Now().Before(p.ExpiresAt) || !p.Confirmable || p.ZeroMatches && !p.Automatic {
		return nil, types.ErrGitPreviewInvalid
	}
	if p.Counts[types.GitPendingDisable] > 0 && !confirmRemoval && !p.Automatic {
		return nil, types.ErrGitRemovalRequired
	}
	task, created, err := s.withGitConfirmation(ctx, id, p, func(validate gitPreviewValidator) (*types.GitPreviewTask, error) {
		return s.dsRepo.(interfaces.GitPreviewRepository).ConsumeGitPreview(ctx, p, confirmRemoval, validate, publish)
	})
	if err != nil {
		return nil, err
	}
	if task.PublicationVersion == types.GitDisableTaskVersion {
		return nil, types.ErrGitPreviewInvalid
	}
	if created && publish && (task.Status == "queued" || task.Status == types.GitTaskWaiting) {
		s.dispatchGit(task, false)
	}
	return task, nil
}

type gitPreviewValidator = func(*types.DataSource, []types.GitBinding, types.GitDocuments) error

func (s *DataSourceService) withGitConfirmation(ctx context.Context, id string, p *types.GitPreview, consume func(gitPreviewValidator) (*types.GitPreviewTask, error)) (*types.GitPreviewTask, bool, error) {
	return s.verifyGitSnapshot(ctx, id, p, nil, consume)
}

func (s *DataSourceService) verifyGitSnapshot(ctx context.Context, id string, p *types.GitPreview, execution *types.GitPreviewTask, consume func(gitPreviewValidator) (*types.GitPreviewTask, error)) (*types.GitPreviewTask, bool, error) {
	in, out, rules, err := previewRules(p.Include, p.Exclude)
	if err != nil || gitDigest([][]string{in, out}) != p.RulesDigest {
		return nil, false, types.ErrGitPreviewInvalid
	}
	source, err := s.gitSource(ctx, id)
	if err != nil {
		return nil, false, err
	}
	limit := utils.GetMaxFileSize()
	store, ok := s.dsRepo.(interfaces.GitPreviewRepository)
	if !ok {
		return nil, false, errGitBindings
	}
	var task *types.GitPreviewTask
	created := false
	// 等待缓存锁期间另一进程可能已确认，同一操作者重试无需再次访问仓库。
	load := func(ctx context.Context) (*types.DataSourceConfig, error) {
		cfg, err := source.load(ctx)
		if err != nil {
			return nil, err
		}
		if source.current.KnowledgeBaseID != p.KnowledgeBaseID || source.current.TenantID != p.TenantID {
			return nil, datasource.ErrDataSourceNotFound
		}
		_, existing, err := store.LoadGitPreview(ctx, p)
		if err != nil {
			return nil, err
		}
		if execution != nil {
			if existing == nil || existing.ID != execution.ID || existing.Generation != execution.Generation || existing.Status != "queued" {
				return nil, types.ErrGitPreviewInvalid
			}
		} else if existing != nil {
			task = existing
			return nil, errGitAlreadyConfirmed
		}
		if execution == nil && !time.Now().Before(p.ExpiresAt) || gitrepo.ConfigVersion(source.current, limit) != p.ConfigVersion {
			return nil, types.ErrGitPreviewInvalid
		}
		previous, err := loadGitManifestBindings(ctx, store, source.current, rules)
		if err != nil {
			return nil, err
		}
		if gitDigest(previous) != p.BindingVersion {
			return nil, types.ErrGitPreviewInvalid
		}
		return cfg, nil
	}
	err = s.gitCache.WithManifest(ctx, source.tenant, id, load, rules, limit, func(ctx context.Context, m gitrepo.ManifestResult) error {
		if source.current == nil || !validGitManifest(m) {
			return types.ErrGitPreviewInvalid
		}
		if err := s.authorizeGitSource(ctx, source.current); err != nil {
			return err
		}
		validate := func(ds *types.DataSource, rows []types.GitBinding, docs types.GitDocuments) error {
			if validateGitCheck(ctx, ds) != nil || checkGitManual(ds) != nil || !ds.UpdatedAt.Equal(source.current.UpdatedAt) || !slices.Equal(ds.Config, source.current.Config) || limit != utils.GetMaxFileSize() {
				return types.ErrGitPreviewInvalid
			}
			previous, err := validateGitBindings(rows)
			if err != nil {
				return err
			}
			current, err := buildGitPreview(ctx, ds, in, out, limit, m, previous, docs, p.CreateSeparate, p.Automatic)
			if err != nil {
				return err
			}
			current.ID, current.ExpiresAt = p.ID, p.ExpiresAt
			current.PublicationCount = p.PublicationCount
			current.Automatic = p.Automatic
			if len(p.History) > 0 && reflect.DeepEqual(current.History[0], p.History[0]) {
				current.History = p.History
				current.RewrittenFrom = p.RewrittenFrom
			}
			if p.BranchScope == "" && len(p.History) == 0 {
				current.BranchScope = ""
				current.History = nil
			}
			if !reflect.DeepEqual(current, p) {
				return types.ErrGitPreviewInvalid
			}
			created = true
			return nil
		}
		var consumeErr error
		task, consumeErr = consume(validate)
		return consumeErr
	})
	if err != nil && !errors.Is(err, errGitAlreadyConfirmed) {
		return nil, false, s.gitSnapshotFailure(ctx, source.current, err)
	}
	if task == nil {
		return nil, false, types.ErrGitPreviewInvalid
	}
	return task, created, nil
}

package git_repo

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

type CacheOptions struct {
	Root                               string
	MaxBytes, MaxTransfer, MaxExpanded int64
	MaxEntries                         int
	Timeout, Idle                      time.Duration
}

type SnapshotCache struct {
	opts   CacheOptions
	client *gitClient
}

type cacheKey struct {
	tenant               uint64
	source, repo, branch string
}

func (k cacheKey) name() string {
	return fmt.Sprintf("%x.pack", sha256.Sum256([]byte(fmt.Sprintf("%d/%q/%q/%q", k.tenant, k.source, k.repo, k.branch))))
}

func NewSnapshotCache(o CacheOptions) (*SnapshotCache, error) {
	if !filepath.IsAbs(o.Root) || o.MaxBytes <= 0 || o.MaxTransfer <= 0 || o.MaxExpanded <= 0 || o.MaxEntries <= 0 || o.Timeout <= 0 || o.Idle <= 0 {
		return nil, errors.New("invalid git cache options")
	}
	if err := checkRoot(o.Root); err != nil {
		return nil, err
	}
	return &SnapshotCache{opts: o, client: newGitClient(o.Timeout)}, nil
}

func (c *SnapshotCache) Close() { c.client.close() }

type snapshot struct {
	free int64
	*SnapshotCache
	session transport.UploadPackSession
	head    plumbing.Hash
}

func (c *SnapshotCache) WithSnapshot(ctx context.Context, tenant uint64, source string,
	load func(context.Context) (*types.DataSourceConfig, error), use func(ctx context.Context, dir, sha string) error,
) error {
	if use == nil {
		return errors.New("missing git snapshot callback")
	}
	return c.withPack(ctx, tenant, source, load, plumbing.ZeroHash, func(ctx context.Context, s snapshot, objects *objectMap, dir string) error {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		return objects.checkout(ctx, s.head, dir, s.free)
	}, use)
}

type ManifestResult struct {
	Parents    []string
	RootCommit bool
	SHA        string
	Entries    []Entry
	Unmatched  UnmatchedRules
}

type targetCommitKey struct{}

func WithTargetCommit(ctx context.Context, sha string) context.Context {
	return context.WithValue(ctx, targetCommitKey{}, sha)
}

func (c *SnapshotCache) ResolveHead(ctx context.Context, cfg *types.DataSourceConfig) (string, error) {
	if cfg == nil || cfg.Settings["snapshot_authorized"] != true {
		return "", datasource.ErrInvalidConfig
	}
	t, err := parseTarget(cfg)
	if err != nil {
		return "", err
	}
	token, _ := cfg.Credentials["access_token"].(string)
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	return c.client.resolveHead(ctx, t, token)
}

func (c *SnapshotCache) ReadManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *Rules, limit int64) (ManifestResult, error) {
	var result ManifestResult
	err := c.WithManifest(ctx, tenant, source, load, rules, limit, func(_ context.Context, m ManifestResult) error { result = m; return nil })
	if err != nil {
		return ManifestResult{}, err
	}
	return result, nil
}

func (c *SnapshotCache) WithManifest(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), rules *Rules, limit int64, use func(context.Context, ManifestResult) error) error {
	if use == nil {
		return errors.New("missing git manifest callback")
	}
	var result ManifestResult
	target := plumbing.ZeroHash
	if sha, ok := ctx.Value(targetCommitKey{}).(string); ok {
		target = plumbing.NewHash(sha)
		if target.IsZero() || target.String() != sha {
			return types.ErrGitPreviewInvalid
		}
	}
	return c.withPack(ctx, tenant, source, load, target, func(ctx context.Context, s snapshot, objects *objectMap, _ string) error {
		entries, missing, err := objects.ManifestWithUnmatched(ctx, s.head, rules, limit)
		if err != nil {
			return err
		}
		result = ManifestResult{SHA: s.head.String(), Entries: entries, Unmatched: missing}
		result.Parents, result.RootCommit = commitParents(objects.objects[s.head].data)
		return nil
	}, func(ctx context.Context, _, _ string) error { return use(ctx, result) })
}

func (c *SnapshotCache) ReadConfirmed(ctx context.Context, tenant uint64, source string,
	load func(context.Context) (*types.DataSourceConfig, error), sha string, selected map[string]string, limit int64,
) (map[string][]byte, error) {
	if !validObjectID(sha) || limit <= 0 || len(selected) == 0 {
		return nil, datasource.ErrGitPreviewRequired
	}
	if len(selected) > c.opts.MaxEntries {
		return nil, errQuota
	}
	for name, blob := range selected {
		if !ValidPreviewPath(name) || !validObjectID(blob) {
			return nil, datasource.ErrGitPreviewRequired
		}
	}
	var files map[string][]byte
	err := c.withPack(ctx, tenant, source, load, plumbing.NewHash(sha), func(ctx context.Context, s snapshot, objects *objectMap, _ string) error {
		var err error
		files, err = objects.readSelected(ctx, s.head, selected, limit)
		return err
	}, nil)
	if errors.Is(err, errPack) {
		return nil, datasource.ErrGitPreviewRequired
	}
	if err != nil {
		return nil, err
	}
	return files, nil
}

func validObjectID(id string) bool {
	return plumbing.IsHash(id) && !plumbing.NewHash(id).IsZero() && id == strings.ToLower(id)
}

type inspectPack func(context.Context, snapshot, *objectMap, string) error

func (c *SnapshotCache) withPack(ctx context.Context, tenant uint64, source string, load func(context.Context) (*types.DataSourceConfig, error), confirmed plumbing.Hash, inspect inspectPack, use func(context.Context, string, string) error) error {
	if tenant == 0 || strings.TrimSpace(source) == "" || load == nil {
		return errors.New("missing git snapshot identity or loader")
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	lock, err := lockRoot(ctx, c.opts.Root)
	if err != nil {
		return err
	}
	defer lock.Close()
	// A queued request must observe revocation and credential rotation before any I/O.
	cfg, err := load(ctx)
	if err != nil {
		return err
	}
	if cfg == nil || cfg.Settings["snapshot_authorized"] != true || len(cfg.Settings) != 4 {
		return errors.New("missing git snapshot authorization or identity")
	}
	token, _ := cfg.Credentials["access_token"].(string)
	invalidToken := len(cfg.Credentials) > 0 && (strings.TrimSpace(token) == "" || strings.HasPrefix(token, utils.EncPrefix))
	if invalidToken || len(cfg.ResourceIDs) != 0 || cfg.Type != "" && cfg.Type != types.ConnectorTypeGitRepo {
		return errors.New("invalid git snapshot configuration")
	}
	t, err := parseTarget(cfg)
	if err != nil {
		return err
	}
	key, err := snapshotKey(tenant, source, t.repoURL, t.branch)
	if err != nil {
		return err
	}
	free, err := c.sweep(ctx, key.name())
	if err != nil {
		return err
	}
	session, err := c.client.newUploadPackSession(t, token)
	if err != nil {
		return err
	}
	defer session.Close()
	transferCtx := context.WithValue(ctx, transferKey{}, &transferBudget{remaining: c.opts.MaxTransfer})
	refs, err := session.AdvertisedReferencesContext(transferCtx)
	if err != nil {
		return snapshotError(ctx, err)
	}
	head := refs.References[plumbing.NewBranchReferenceName(t.branch).String()]
	if head.IsZero() || !refs.Capabilities.Supports(capability.Shallow) {
		if !confirmed.IsZero() {
			return datasource.ErrGitPreviewRequired
		}
		return errors.New("git branch or shallow fetch unavailable")
	}
	if !confirmed.IsZero() {
		head = confirmed
	}
	s := snapshot{free, c, session, head}
	return s.withSnapshot(transferCtx, key, inspect, use, !confirmed.IsZero())
}

func snapshotKey(tenant uint64, source, repo, branch string) (cacheKey, error) {
	u, err := url.Parse(repo)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || tenant == 0 || strings.TrimSpace(source) == "" || branch == "" {
		return cacheKey{}, errors.New("invalid git snapshot identity")
	}
	u.Host = strings.ToLower(strings.TrimSuffix(u.Host, ":443"))
	u.RawPath = ""
	return cacheKey{tenant, source, u.String(), branch}, nil
}

// Keep the lock through soft deletion so queued readers recheck a revoked binding.
func (c *SnapshotCache) Unlink(ctx context.Context, tenant uint64, source string, cfg *types.DataSourceConfig, remove func(context.Context, func() error) error) error {
	if cfg == nil || remove == nil {
		return errors.New("missing git unlink configuration or callback")
	}
	repo, _ := cfg.Settings["repo_url"].(string)
	branch, _ := cfg.Settings["branch"].(string)
	key, err := snapshotKey(tenant, source, repo, branch)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	lock, err := lockRoot(ctx, c.opts.Root)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := c.sweepWork(ctx, nil); err != nil {
		return err
	}
	path := filepath.Join(c.opts.Root, key.name())
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return errors.New("invalid git snapshot file")
	}
	// 持有缓存锁直到仓储完成事务。权限和占用检查通过后、提交前才删除快照。
	return remove(ctx, func() error {
		if info == nil {
			return nil
		}
		return os.Remove(path)
	})
}

func checkRoot(root string) error {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root || filepath.Dir(root) == root {
		return errors.New("git cache requires canonical dedicated directory")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("git cache directory must be private")
	}
	return nil
}

var packName = regexp.MustCompile(`^[a-f0-9]{64}\.pack$`)
var workName = regexp.MustCompile(`^work-[0-9]+$`)

func (c *SnapshotCache) Cleanup(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	lock, err := lockRoot(ctx, c.opts.Root)
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = c.sweep(ctx, "")
	return err
}

func (c *SnapshotCache) sweepWork(ctx context.Context, visitOther func(string, os.FileInfo) error) error {
	dir, err := os.Open(c.opts.Root)
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		files, err := dir.ReadDir(64)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, file := range files {
			info, err := file.Info()
			if err != nil {
				return err
			}
			name := file.Name()
			path := filepath.Join(c.opts.Root, name)
			if info.IsDir() && workName.MatchString(name) {
				if err := os.RemoveAll(path); err != nil {
					return err
				}
				continue
			}
			if visitOther != nil {
				if err := visitOther(path, info); err != nil {
					return err
				}
			}
		}
	}
}

func (c *SnapshotCache) sweep(ctx context.Context, want string) (int64, error) {
	free := c.opts.MaxBytes
	slots := c.opts.MaxEntries
	cutoff := time.Now().Add(-c.opts.Idle)
	err := c.sweepWork(ctx, func(path string, info os.FileInfo) error {
		name := info.Name()
		if !info.Mode().IsRegular() || !packName.MatchString(name) {
			return errors.New("unexpected git cache entry")
		}
		if info.ModTime().Before(cutoff) {
			return os.Remove(path)
		}
		if name != want {
			slots--
		}
		if info.Size() > free || name == want && info.Size() > c.opts.MaxTransfer {
			free = -1
		} else {
			free -= info.Size()
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if free < 0 || slots < 0 || want != "" && slots == 0 {
		return 0, errQuota
	}
	return free, nil
}

func (s snapshot) readCachedPack(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	limit := min(s.opts.MaxTransfer, s.opts.MaxBytes)
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) == limit {
		var extra [1]byte
		if n, err := f.Read(extra[:]); n != 0 {
			return nil, errQuota
		} else if err != io.EOF {
			return nil, err
		}
	}
	return data, nil
}

func (s snapshot) withSnapshot(ctx context.Context, key cacheKey, inspect inspectPack, use func(context.Context, string, string) error, pinned bool) (result error) {
	path := filepath.Join(s.opts.Root, key.name())
	data, err := s.readCachedPack(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	fresh := os.IsNotExist(err)
	work, err := os.MkdirTemp(s.opts.Root, "work-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			result = errors.Join(result, err)
		}
	}()
	dir := filepath.Join(work, "tree")

	if !fresh {
		err = s.inspect(ctx, data, dir, inspect)
		if err != nil && !errors.Is(err, errPack) {
			return err
		}
		fresh = err != nil
		// 仅释放校验和损坏的缓存；分支切换时仍保留可用于已确认提交的旧包。
		if errors.Is(err, errPackChecksum) {
			if err = os.Remove(path); err != nil {
				return err
			}
			s.free += int64(len(data))
		}
	}
	if fresh {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = os.RemoveAll(dir); err != nil {
			return err
		}
		data, err = fetchShallow(ctx, s.session, s.head)
		if pinned && errors.Is(err, errUnadvertisedCommit) {
			return datasource.ErrGitPreviewRequired
		}
		if err != nil {
			return err
		}
		s.free -= int64(len(data))
		if s.free < 0 {
			return errQuota
		}
		if err = s.inspect(ctx, data, dir, inspect); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if fresh {
		temp := filepath.Join(work, "snapshot.pack")
		if err = os.WriteFile(temp, data, 0600); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = os.Rename(temp, path); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if use != nil {
		if err = use(ctx, dir, s.head.String()); err != nil {
			return err
		}
	}
	now := time.Now()
	if err = os.Chtimes(path, now, now); err != nil {
		return err
	}
	return ctx.Err()
}

func (s snapshot) inspect(ctx context.Context, data []byte, dir string, inspect inspectPack) error {
	objects, err := s.unpack(ctx, data)
	if err != nil {
		return err
	}
	return inspect(ctx, s, objects, dir)
}

var (
	errPack         = errors.New("invalid git snapshot")
	errPackChecksum = fmt.Errorf("%w: invalid checksum", errPack)
	errQuota        = errors.New("git snapshot quota exceeded")
	errCacheWrite   = errors.New("cannot write git snapshot tree")
)

type gitObject struct {
	base plumbing.Hash
	kind plumbing.ObjectType
	data []byte
}

type objectMap struct {
	objects     map[plumbing.Hash]gitObject
	maxEntries  int
	maxExpanded int64
}

type objectWriter struct {
	ctx context.Context
	buf bytes.Buffer
}

func (w *objectWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.buf.Write(p)
}

func validPackChecksum(data []byte) bool {
	end := len(data) - sha1.Size
	if end < 12 {
		return false
	}
	sum := sha1.Sum(data[:end])
	return bytes.Equal(sum[:], data[end:])
}

func (s snapshot) unpack(ctx context.Context, data []byte) (*objectMap, error) {
	if !validPackChecksum(data) {
		return nil, errPackChecksum
	}
	scan := packfile.NewScanner(bytes.NewReader(data))
	_, n, err := scan.Header()
	if err != nil {
		return nil, errPack
	}
	if int64(n) > int64(s.opts.MaxEntries) {
		return nil, errQuota
	}
	if n == 0 {
		return nil, errPack
	}
	objects := make(map[plumbing.Hash]gitObject)
	offsets := make(map[int64]plumbing.Hash)
	remaining := s.opts.MaxExpanded
	for range n {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := scan.NextObjectHeader()
		if err != nil || h.Length < 0 {
			return nil, errPack
		}
		if h.Length > remaining {
			return nil, errQuota
		}
		remaining -= h.Length
		w := objectWriter{ctx: ctx}
		size, _, err := scan.NextObject(&w)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || size != h.Length {
			return nil, errPack
		}
		obj := gitObject{kind: h.Type, data: w.buf.Bytes()}
		switch h.Type {
		case plumbing.OFSDeltaObject, plumbing.REFDeltaObject:
			ref := h.Reference
			if h.Type == plumbing.OFSDeltaObject {
				ref = offsets[h.OffsetReference]
			}
			base, ok := objects[ref]
			if !ok {
				return nil, errPack
			}
			_, prefix := binary.Uvarint(obj.data)
			if prefix <= 0 {
				return nil, errPack
			}
			expanded, n := binary.Uvarint(obj.data[prefix:])
			if n <= 0 {
				return nil, errPack
			}
			if expanded > uint64(remaining) {
				return nil, errQuota
			}
			remaining -= int64(expanded)
			obj.base = ref
			obj.kind = base.kind
			obj.data, err = packfile.PatchDelta(base.data, obj.data)
			if err != nil || uint64(len(obj.data)) != expanded {
				return nil, errPack
			}
		case plumbing.BlobObject, plumbing.TreeObject, plumbing.CommitObject:
		default:
			return nil, errPack
		}
		id := plumbing.ComputeHash(obj.kind, obj.data)
		if obj.kind == plumbing.CommitObject && id != s.head {
			return nil, errPack
		}
		if _, duplicate := objects[id]; duplicate {
			return nil, errPack
		}
		objects[id] = obj
		offsets[h.Offset] = id
	}
	if _, err = scan.Checksum(); err != nil || objects[s.head].kind != plumbing.CommitObject {
		return nil, errPack
	}
	if consumed, err := scan.SeekFromStart(0); err != nil || consumed != int64(len(data)) {
		return nil, errPack
	}
	return &objectMap{objects: objects, maxEntries: s.opts.MaxEntries, maxExpanded: s.opts.MaxExpanded}, nil
}

func (m objectMap) checkout(ctx context.Context, head plumbing.Hash, root string, free int64) error {
	return m.walk(ctx, head, min(free, m.maxExpanded), func(name, mode string, id plumbing.Hash) error {
		path := filepath.Join(root, filepath.FromSlash(name))
		switch mode {
		case "40000":
			if err := os.Mkdir(path, 0700); err != nil {
				return errCacheWrite
			}
		case "100644", "100755":
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return errCacheWrite
			}
			_, err = f.Write(m.objects[id].data)
			if f.Close() != nil || err != nil {
				return errCacheWrite
			}
		default:
			return errPack
		}
		return nil
	})
}

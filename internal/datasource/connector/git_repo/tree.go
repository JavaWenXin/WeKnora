package git_repo

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-git/go-git/v5/plumbing"
)

func (m objectMap) walk(ctx context.Context, head plumbing.Hash, remaining int64, emit func(string, string, plumbing.Hash) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.objects[head].kind != plumbing.CommitObject {
		return errPack
	}
	entries := m.maxEntries
	first, _, _ := bytes.Cut(m.objects[head].data, []byte("\n"))
	if len(first) != 45 || !bytes.HasPrefix(first, []byte("tree ")) || !plumbing.IsHash(string(first[5:])) {
		return errPack
	}
	// Delta bases are required for reconstruction even when absent from the tree.
	reached := make(map[plumbing.Hash]bool)
	mark := func(id plumbing.Hash) {
		for !id.IsZero() && !reached[id] {
			reached[id] = true
			id = m.objects[id].base
		}
	}
	mark(head)
	var visit func(plumbing.Hash, string, int) error
	visit = func(id plumbing.Hash, dir string, depth int) error {
		tree := m.objects[id]
		if depth > 128 || tree.kind != plumbing.TreeObject {
			return errPack
		}
		mark(id)
		names := make(map[string]bool)
		for data := tree.data; len(data) > 0; {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries--
			if entries < 0 {
				return errQuota
			}
			entry, rest, ok := bytes.Cut(data, []byte{0})
			if !ok || len(rest) < 20 || len(entry) > 262 {
				return errPack
			}
			mode, name, ok := strings.Cut(string(entry), " ")
			if !ok || !filepath.IsLocal(name) || name == "." || strings.ContainsAny(name, "/\\") || strings.EqualFold(name, ".git") {
				return errPack
			}
			child := plumbing.Hash(rest[:20])
			data = rest[20:]
			if names[name] || child.IsZero() {
				return errPack
			}
			names[name] = true
			full := path.Join(dir, name)
			if hasDrivePrefix(full) {
				return errPack
			}
			switch mode {
			case "40000":
				if err := emit(full, mode, child); err != nil {
					return err
				}
				if err := visit(child, full, depth+1); err != nil {
					return err
				}
				continue
			case "100644", "100755", "120000":
				obj := m.objects[child]
				if obj.kind != plumbing.BlobObject {
					return errPack
				}
				remaining -= int64(len(obj.data))
				if remaining < 0 {
					return errQuota
				}
				mark(child)
			case "160000":
			// 子模块提交属于外部仓库，不计入本仓库的可达对象。
			default:
				return errPack
			}
			if err := emit(full, mode, child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(plumbing.NewHash(string(first[5:])), "", 0); err != nil {
		return err
	}
	if len(reached) != len(m.objects) {
		return errPack
	}
	return nil
}

func ValidPreviewPath(name string) bool {
	return len(name) <= 4096 && name != "." && fs.ValidPath(name) && !hasDrivePrefix(name) && !strings.ContainsAny(name, "\\\x00")
}

type Entry struct {
	Path, BlobID, Reason, FileHash string
	Size                           int64
}

type UnmatchedRules struct{ Include, Exclude []string }

func (m objectMap) Manifest(ctx context.Context, head plumbing.Hash, rules *Rules, maxFileBytes int64) ([]Entry, error) {
	entries, _, err := m.ManifestWithUnmatched(ctx, head, rules, maxFileBytes)
	return entries, err
}

func (m objectMap) ManifestWithUnmatched(ctx context.Context, head plumbing.Hash, rules *Rules, maxFileBytes int64) ([]Entry, UnmatchedRules, error) {
	if rules == nil || len(rules.include) == 0 || maxFileBytes <= 0 {
		return nil, UnmatchedRules{}, errors.New("invalid git manifest options")
	}
	limit := min(maxFileBytes, utils.GetMaxFileSize(), m.maxExpanded)
	inHits := make([]bool, len(rules.include))
	outHits := make([]bool, len(rules.exclude))
	var entries []Entry
	err := m.walk(ctx, head, m.maxExpanded, func(name, mode string, id plumbing.Hash) error {
		if !ValidPreviewPath(name) {
			return errors.New("invalid git preview path")
		}
		if (mode == "40000" && !rules.PublishedPaths[name]) || !rules.match(name, inHits, outHits) {
			return nil
		}
		e := Entry{Path: name}
		if mode == "40000" {
			e.Reason = "directory"
		} else if mode == "160000" {
			e.Reason = "submodule"
		} else {
			data := m.objects[id].data
			e.BlobID = id.String()
			e.Size = int64(len(data))
			e.Reason = fileSkipReason(name, mode, e.Size, limit)
			if e.Reason == "" {
				e.FileHash, e.Reason = rules.checkContent(name, e.BlobID, data)
			}
		}
		entries = append(entries, e)
		return nil
	})
	if err != nil {
		return nil, UnmatchedRules{}, err
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	if err := ctx.Err(); err != nil {
		return nil, UnmatchedRules{}, err
	}
	return entries, UnmatchedRules{Include: unmatched(rules.include, inHits), Exclude: unmatched(rules.exclude, outHits)}, nil
}

func (r *Rules) checkContent(name, blob string, data []byte) (string, string) {
	if previous, ok := r.published[name]; ok && previous.id == blob {
		return previous.hash, ""
	}
	if reason := contentSkipReason(data); reason != "" {
		return "", reason
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:]), ""
}

func fileSkipReason(name, mode string, size, limit int64) string {
	switch {
	case mode == "120000":
		return "symlink"
	case path.Ext(name) != ".md" && path.Ext(name) != ".markdown":
		return "unsupported_extension"
	case size > limit:
		return "too_large"
	}
	return ""
}

func contentSkipReason(data []byte) string {
	switch {
	case bytes.IndexByte(data, 0) >= 0:
		return "binary"
	case !utf8.Valid(data):
		return "invalid_utf8"
	case len(bytes.TrimSpace(data)) == 0:
		return "empty"
	}
	if isLFSPointer(data) {
		return "lfs_pointer"
	}
	return ""
}

var lfsExtension = regexp.MustCompile(`^ext-([0-9])-[a-zA-Z0-9_][a-zA-Z0-9_.-]* sha256:[0-9a-f]{64}$`)

func isLFSPointer(data []byte) bool {
	const version = "version https://git-lfs.github.com/spec/v1"
	if !bytes.HasPrefix(data, []byte(version)) {
		return false
	}
	line, rest, _ := bytes.Cut(data, []byte("\n"))
	if string(bytes.TrimSuffix(line, []byte("\r"))) != version {
		return false
	}
	var priorities [10]bool
	for bytes.HasPrefix(rest, []byte("ext-")) {
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		fields := lfsExtension.FindSubmatch(bytes.TrimSuffix(line, []byte("\r")))
		if fields == nil {
			return false
		}
		priority := fields[1][0] - '0'
		if priorities[priority] {
			return false
		}
		priorities[priority] = true
	}
	oid, rest, _ := bytes.Cut(rest, []byte("\n"))
	digest, ok := bytes.CutPrefix(bytes.TrimSuffix(oid, []byte("\r")), []byte("oid sha256:"))
	if !ok || len(digest) != 64 {
		return false
	}
	if _, err := hex.DecodeString(string(digest)); err != nil {
		return false
	}
	size, ok := bytes.CutPrefix(rest, []byte("size "))
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(string(bytes.TrimRight(size, "\r\n")), 10, 63)
	return err == nil
}

func (m objectMap) readSelected(ctx context.Context, head plumbing.Hash, selected map[string]string, limit int64) (map[string][]byte, error) {
	limit = min(limit, utils.GetMaxFileSize(), m.maxExpanded)
	files := make(map[string][]byte, len(selected))
	used := make(map[plumbing.Hash]bool)
	err := m.walk(ctx, head, m.maxExpanded, func(name, mode string, id plumbing.Hash) error {
		blob, ok := selected[name]
		if !ok {
			return nil
		}
		if (mode != "100644" && mode != "100755") || blob != id.String() {
			return datasource.ErrGitPreviewRequired
		}
		data := m.objects[id].data
		if fileSkipReason(name, mode, int64(len(data)), limit) != "" || contentSkipReason(data) != "" {
			return datasource.ErrGitPreviewRequired
		}
		// 同一 blob 可对应多个路径，只有重复引用需要复制正文。
		if used[id] {
			data = bytes.Clone(data)
		}
		used[id] = true
		files[name] = data[:len(data):len(data)]
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) != len(selected) {
		return nil, datasource.ErrGitPreviewRequired
	}
	return files, nil
}

func commitParents(commit []byte) ([]string, bool) {
	header, _, ok := bytes.Cut(commit, []byte("\n\n"))
	if !ok {
		return nil, false
	}
	var parents []string
	var author, committer bool
	for line := range bytes.SplitSeq(header, []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte("parent")):
			id, ok := bytes.CutPrefix(line, []byte("parent "))
			if !ok || !validObjectID(string(id)) || len(parents) >= 64 {
				return nil, false
			}
			parents = append(parents, string(id))
		case bytes.HasPrefix(line, []byte("author ")):
			author = true
		case bytes.HasPrefix(line, []byte("committer ")):
			committer = true
		}
	}
	if !author || !committer {
		return nil, false
	}
	return parents, len(parents) == 0
}

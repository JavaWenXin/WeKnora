package git_repo

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/require"
)

func (m objectMap) addTestObject(kind plumbing.ObjectType, body string) plumbing.Hash {
	id := plumbing.ComputeHash(kind, []byte(body))
	m.objects[id] = gitObject{kind: kind, data: []byte(body)}
	return id
}

func TestManifest(t *testing.T) {
	m := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 32, maxExpanded: 4096}
	entry := func(mode, name string, id plumbing.Hash) string { return mode + " " + name + "\x00" + string(id[:]) }
	blob := func(body string) plumbing.Hash { return m.addTestObject(plumbing.BlobObject, body) }
	text := blob("中文")
	link := blob("../../outside")
	sub := m.addTestObject(plumbing.TreeObject, entry("100755", "x.markdown", text))
	root := m.addTestObject(plumbing.TreeObject,
		entry("100644", "a.md", text)+
			entry("100644", "bad.md", blob("\xff"))+
			entry("100644", "bin.md", blob("a\x00b"))+
			entry("40000", "docs", sub)+
			entry("100644", "ignore.md", text)+
			entry("100644", "large.md", blob(strings.Repeat("x", 161)))+
			entry("100644", "lfs.md", blob("version https://git-lfs.github.com/spec/v1\noid sha256:"+strings.Repeat("a", 64)+"\nsize 31\n"))+
			entry("120000", "link.md", link)+
			entry("160000", "module", plumbing.NewHash(strings.Repeat("1", 40)))+
			entry("100644", "other.txt", text)+
			entry("100644", "sample.md", blob("version https://git-lfs.github.com/spec/v1\n# Example")))
	head := m.addTestObject(plumbing.CommitObject, "tree "+root.String()+"\n")
	rules, err := CompileRules([]string{"**", "a.md", "docs/", "missing.md", "Gone/", "ignore.md"}, []string{"ignore.md", "none/"})
	require.NoError(t, err)
	got, missing, err := m.ManifestWithUnmatched(t.Context(), head, rules, 160)
	require.NoError(t, err)
	require.Equal(t, []string{"missing.md", "Gone/"}, missing.Include)
	require.Equal(t, []string{"none/"}, missing.Exclude)
	require.Len(t, got, 10)
	require.Equal(t, Entry{Path: "a.md", BlobID: text.String(), Size: 6, FileHash: "a7bac2239fcdcb3a067903d8077c4a07"}, got[0])
	require.Equal(t, Entry{Path: "docs/x.markdown", BlobID: text.String(), Size: 6, FileHash: "a7bac2239fcdcb3a067903d8077c4a07"}, got[3])
	require.Equal(t, Entry{Path: "link.md", BlobID: link.String(), Size: 13, Reason: "symlink"}, got[6])
	require.Equal(t, Entry{Path: "module", Reason: "submodule"}, got[7])
	for i, want := range []string{"a.md:", "bad.md:invalid_utf8", "bin.md:binary", "docs/x.markdown:", "large.md:too_large", "lfs.md:lfs_pointer", "link.md:symlink", "module:submodule", "other.txt:unsupported_extension", "sample.md:"} {
		require.Equal(t, want, got[i].Path+":"+got[i].Reason)
	}
	again, err := m.Manifest(t.Context(), head, rules, 160)
	require.NoError(t, err)
	require.Equal(t, got, again)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = m.Manifest(ctx, head, rules, 160)
	require.ErrorIs(t, err, context.Canceled)
	only, err := CompileRules([]string{"a.md"}, nil)
	require.NoError(t, err)
	check := func(want error) {
		t.Helper()
		result, err := m.Manifest(t.Context(), head, only, 6)
		require.ErrorIs(t, err, want)
		require.Nil(t, result)
	}
	m.maxEntries = 11
	check(errQuota)
	m.maxEntries = 32
	m.maxExpanded = 360
	check(errQuota)
	m.maxExpanded = 4096
	extra := blob("unused")
	check(errPack)
	delete(m.objects, extra)
	delete(m.objects, link)
	check(errPack)
}

func TestManifestUnpacked(t *testing.T) {
	sha, pack := encodeSample("100644", "a.md", "hello", true, "")
	s := snapshot{head: plumbing.NewHash(sha), SnapshotCache: &SnapshotCache{opts: CacheOptions{MaxEntries: 4, MaxExpanded: 1024}}}
	m, err := s.unpack(t.Context(), pack)
	require.NoError(t, err)
	rules, err := CompileRules([]string{"*.md"}, nil)
	require.NoError(t, err)
	for limit, want := range map[int64]string{4: "too_large", 5: ""} {
		got, err := m.Manifest(t.Context(), s.head, rules, limit)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, want, got[0].Reason)
	}
}

func TestManifestDepth(t *testing.T) {
	rules, err := CompileRules([]string{"**"}, nil)
	require.NoError(t, err)
	for _, depth := range []int{128, 129} {
		m := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 200, maxExpanded: 8192}
		tree := m.addTestObject(plumbing.TreeObject, "")
		for range depth {
			tree = m.addTestObject(plumbing.TreeObject, "40000 d\x00"+string(tree[:]))
		}
		head := m.addTestObject(plumbing.CommitObject, "tree "+tree.String()+"\n")
		entries, missing, err := m.ManifestWithUnmatched(t.Context(), head, rules, 16)
		require.Empty(t, entries)
		if depth == 128 {
			require.NoError(t, err)
			require.Equal(t, []string{"**"}, missing.Include)
		} else {
			require.ErrorIs(t, err, errPack)
			require.Empty(t, missing.Include)
		}
	}
}

func TestManifestRejectsDriveAbsolutePath(t *testing.T) {
	m := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 8, maxExpanded: 1024}
	blob := m.addTestObject(plumbing.BlobObject, "hello")
	dir := m.addTestObject(plumbing.TreeObject, "100644 a.md\x00"+string(blob[:]))
	root := m.addTestObject(plumbing.TreeObject, "100644 A.md\x00"+string(blob[:])+"40000 C:\x00"+string(dir[:]))
	head := m.addTestObject(plumbing.CommitObject, "tree "+root.String()+"\n")
	rules, err := CompileRules([]string{"**/*.md"}, nil)
	require.NoError(t, err)
	entries, err := m.Manifest(t.Context(), head, rules, 1024)
	require.ErrorIs(t, err, errPack)
	require.Nil(t, entries)
	require.False(t, rules.Match("C:/a.md"))
	require.False(t, rules.Match("c:/a.md"))
	require.True(t, rules.Match("docs/C:/a.md"))
}

func TestManifestDrivePrefixes(t *testing.T) {
	rules, err := CompileRules([]string{"**/*.md"}, nil)
	require.NoError(t, err)
	for _, prefix := range []string{"1:", "C:", "c:"} {
		t.Run(prefix, func(t *testing.T) {
			m := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 8, maxExpanded: 1024}
			blob := m.addTestObject(plumbing.BlobObject, "hello")
			dir := m.addTestObject(plumbing.TreeObject, "100644 a.md\x00"+string(blob[:]))
			root := m.addTestObject(plumbing.TreeObject, "40000 "+prefix+"\x00"+string(dir[:]))
			head := m.addTestObject(plumbing.CommitObject, "tree "+root.String()+"\n")
			entries, err := m.Manifest(t.Context(), head, rules, 1024)
			if prefix == "1:" {
				require.NoError(t, err)
				require.Equal(t, []Entry{{Path: "1:/a.md", BlobID: blob.String(), Size: 5, FileHash: "5d41402abc4b2a76b9719d911017c592"}}, entries)
				return
			}
			require.ErrorIs(t, err, errPack)
			require.Nil(t, entries)
		})
	}
}

func TestManifestLFSExtensions(t *testing.T) {
	digest := strings.Repeat("a", 64)
	hash := "sha256:" + digest
	for ext, valid := range map[string]bool{
		"ext-0-test " + hash: true, "ext-0-foo " + hash + "\r\next-2-bar " + hash: true,
		"ext-example": false, "ext-x-test " + hash: false, "ext-0- " + hash: false, "ext-0-test sha256:bad": false, "ext-1-test sha1:" + digest: false, "ext-0-test " + hash + " extra": false, "ext-0-test " + hash + "\next-0-other " + hash: false,
	} {
		body := "version https://git-lfs.github.com/spec/v1\n" + ext + "\noid " + hash + "\nsize 42\n"
		require.Equal(t, valid, isLFSPointer([]byte(body)), ext)
	}
}

func TestManifestPublishedDirectory(t *testing.T) {
	m := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 32, maxExpanded: 4096}
	empty := m.addTestObject(plumbing.TreeObject, "")
	blob := m.addTestObject(plumbing.BlobObject, "text")
	sub := m.addTestObject(plumbing.TreeObject, "100644 child.md\x00"+string(blob[:]))
	root := m.addTestObject(plumbing.TreeObject, "40000 a.md\x00"+string(empty[:])+"40000 b.md\x00"+string(sub[:])+"40000 ordinary.md\x00"+string(empty[:])+"40000 excluded.md\x00"+string(empty[:]))
	head := m.addTestObject(plumbing.CommitObject, "tree "+root.String()+"\n")
	rules, err := CompileRules([]string{"**/*.md", "a.md", "ordinary.md"}, []string{"excluded.md"})
	require.NoError(t, err)
	rules.PublishedPaths = map[string]bool{"a.md": true, "b.md": true, "excluded.md": true}
	entries, missing, err := m.ManifestWithUnmatched(t.Context(), head, rules, 1024)
	require.NoError(t, err)
	require.Equal(t, []Entry{{Path: "a.md", Reason: "directory"}, {Path: "b.md", Reason: "directory"}, {Path: "b.md/child.md", BlobID: blob.String(), Size: 4, FileHash: "1cb251ec0d568de6a929b520c4aed8d1"}}, entries)
	require.Equal(t, []string{"ordinary.md"}, missing.Include)
	require.Empty(t, missing.Exclude)
}

func TestManifestExcludedDirectory(t *testing.T) {
	m := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 32, maxExpanded: 4096}
	empty := m.addTestObject(plumbing.TreeObject, "")
	blob := m.addTestObject(plumbing.BlobObject, "text")
	root := m.addTestObject(plumbing.TreeObject, "40000 a.md\x00"+string(empty[:])+"100644 b.md\x00"+string(blob[:]))
	head := m.addTestObject(plumbing.CommitObject, "tree "+root.String()+"\n")
	rules, err := CompileRules([]string{"**"}, []string{"a.md"})
	require.NoError(t, err)
	for _, published := range []bool{true, false} {
		rules.PublishedPaths = map[string]bool{"a.md": published}
		entries, missing, err := m.ManifestWithUnmatched(t.Context(), head, rules, 1024)
		require.NoError(t, err)
		require.Equal(t, []Entry{{Path: "b.md", BlobID: blob.String(), Size: 4, FileHash: "1cb251ec0d568de6a929b520c4aed8d1"}}, entries)
		require.Empty(t, missing.Include)
		if published {
			require.Empty(t, missing.Exclude)
		} else {
			require.Equal(t, []string{"a.md"}, missing.Exclude)
		}
	}
}

func TestManifestPublishedBlobReuse(t *testing.T) {
	sha, pack := encodeSample("100644", "a.md", "hello", false, "")
	snap := snapshot{head: plumbing.NewHash(sha), SnapshotCache: &SnapshotCache{opts: CacheOptions{MaxEntries: 8, MaxExpanded: 4096}}}
	m, err := snap.unpack(t.Context(), pack)
	require.NoError(t, err)
	rules, err := CompileRules([]string{"**"}, nil)
	require.NoError(t, err)
	blob := plumbing.ComputeHash(plumbing.BlobObject, []byte("hello"))
	id, err := DocumentIdentity("gitea", "https://example.org/team/repo", "main", "a.md", sha)
	require.NoError(t, err)
	b := types.GitBinding{
		FingerprintVerified: true, Owned: true, Version: 1, DataSourceID: "source", KnowledgeID: "doc", Path: "a.md", BlobID: blob.String(),
		ProcessingVersion: types.GitProcessingVersion, FileHash: "5d41402abc4b2a76b9719d911017c592",
		PublishedSHA: sha, SourceURL: id.SourceURL, ExternalID: id.ExternalID, TargetVersion: "2026-01-01T00:00:00Z",
	}
	// 在 pack 校验后替换内存中的正文，检测是否重新扫描内容或计算散列。
	m.objects[blob].data[0] = 0
	scan := func(t *testing.T, binding types.GitBinding, limit int64) Entry {
		t.Helper()
		rules.SetPublishedBindings("source", []types.GitBinding{binding})
		got, err := m.Manifest(t.Context(), snap.head, rules, limit)
		require.NoError(t, err)
		require.Len(t, got, 1)
		return got[0]
	}
	require.Equal(t, Entry{Path: "a.md", BlobID: b.BlobID, FileHash: b.FileHash, Size: 5}, scan(t, b, 5))
	require.Equal(t, "too_large", scan(t, b, 4).Reason)
	for name, mutate := range map[string]func(*types.GitBinding){
		"unverified":  func(b *types.GitBinding) { b.FingerprintVerified = false },
		"renamed":     func(v *types.GitBinding) { v.Path = "other.md" },
		"changed":     func(v *types.GitBinding) { v.BlobID = sha },
		"processing":  func(v *types.GitBinding) { v.ProcessingVersion = "old" },
		"source":      func(v *types.GitBinding) { v.DataSourceID = "other" },
		"pending":     func(v *types.GitBinding) { v.IntentID = "pending" },
		"manual":      func(v *types.GitBinding) { v.ManuallyModified = true },
		"missing":     func(v *types.GitBinding) { v.KnowledgeID = "" },
		"target":      func(v *types.GitBinding) { v.TargetVersion = "" },
		"unpublished": func(v *types.GitBinding) { v.PublishedSHA = "" },
		"hash":        func(v *types.GitBinding) { v.FileHash = strings.Repeat("z", 32) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := b
			mutate(&changed)
			require.Equal(t, "binary", scan(t, changed, 5).Reason)
		})
	}
	for _, tc := range []struct{ mode, name, reason string }{{"120000", "a.md", "symlink"}, {"100644", "a.txt", "unsupported_extension"}} {
		tree := objectMap{objects: make(map[plumbing.Hash]gitObject), maxEntries: 8, maxExpanded: 4096}
		tree.objects[blob] = m.objects[blob]
		root := tree.addTestObject(plumbing.TreeObject, tc.mode+" "+tc.name+"\x00"+string(blob[:]))
		head := tree.addTestObject(plumbing.CommitObject, "tree "+root.String()+"\n")
		binding := b
		binding.Path = tc.name
		rules.SetPublishedBindings("source", []types.GitBinding{binding})
		got, err := tree.Manifest(t.Context(), head, rules, 5)
		require.NoError(t, err)
		require.Equal(t, tc.reason, got[0].Reason)
		require.Empty(t, got[0].FileHash)
	}
	rules.SetPublishedBindings("source", []types.GitBinding{b})
	delete(m.objects, blob)
	_, err = m.Manifest(t.Context(), snap.head, rules, 5)
	require.ErrorIs(t, err, errPack)
}

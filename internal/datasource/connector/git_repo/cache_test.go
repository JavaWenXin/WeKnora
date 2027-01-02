package git_repo

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/require"
)

func samplePack(mode, name, body string) (string, []byte) {
	return encodeSample(mode, name, body, false, "")
}

func encodeSample(mode, name, body string, delta bool, variant string) (string, []byte) {
	var b bytes.Buffer
	b.WriteString("PACK")
	binary.Write(&b, binary.BigEndian, uint32(2))
	count := uint32(3)
	if delta {
		count++
	}
	switch variant {
	case "extra-blob", "extra-tree", "duplicate":
		count++
	case "missing-blob":
		count--
	}
	binary.Write(&b, binary.BigEndian, count)
	var base plumbing.Hash
	add := func(kind plumbing.ObjectType, data string) plumbing.Hash {
		n := len(data)
		v := byte(kind)<<4 | byte(n&15)
		n >>= 4
		for n > 0 {
			b.WriteByte(v | 128)
			v = byte(n & 127)
			n >>= 7
		}
		b.WriteByte(v)
		if kind == plumbing.REFDeltaObject {
			b.Write(base[:])
		}
		w := zlib.NewWriter(&b)
		io.WriteString(w, data)
		w.Close()
		return plumbing.ComputeHash(kind, []byte(data))
	}
	blob := plumbing.ComputeHash(plumbing.BlobObject, []byte(body))
	if delta {
		base = add(plumbing.BlobObject, "x")
		instructions := binary.AppendUvarint([]byte{1}, uint64(len(body)))
		for rest := body; len(rest) > 0; {
			n := min(len(rest), 127)
			instructions = append(instructions, byte(n))
			instructions = append(instructions, rest[:n]...)
			rest = rest[n:]
		}
		add(plumbing.REFDeltaObject, string(instructions))
	} else if variant != "missing-blob" {
		add(plumbing.BlobObject, body)
	}
	entries := mode + " " + name + "\x00" + string(blob[:])
	if variant == "batch" {
		entries += "100644 second.markdown\x00" + string(blob[:])
	}
	tree := add(plumbing.TreeObject, entries)
	head := add(plumbing.CommitObject, "tree "+tree.String()+"\nauthor A <a@example.invalid> 1 +0000\ncommitter A <a@example.invalid> 1 +0000\n\ntest\n")
	switch variant {
	case "extra-blob":
		add(plumbing.BlobObject, "unrelated")
	case "extra-tree":
		add(plumbing.TreeObject, "")
	case "duplicate":
		add(plumbing.BlobObject, body)
	}
	sum := sha1.Sum(b.Bytes())
	b.Write(sum[:])
	return head.String(), b.Bytes()
}

type sampleRemote struct {
	offline     atomic.Bool
	postStatus  int
	rejection   string
	head, want  string
	pack        []byte
	posts, gets atomic.Int32
	stall       atomic.Bool
}

func fixture(t *testing.T) (*SnapshotCache, *types.DataSourceConfig, *sampleRemote) {
	allowLocal(t)
	remote := new(sampleRemote)
	remote.head, remote.pack = samplePack("100755", "readme", "content")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			remote.gets.Add(1)
			if remote.offline.Load() {
				panic(http.ErrAbortHandler)
			}
			fmt.Fprint(w, "001e# service=git-upload-pack\n0000")
			for _, suffix := range []string{"main\x00shallow", "docs/main"} {
				line := remote.head + " refs/heads/" + suffix + "\n"
				fmt.Fprintf(w, "%04x%s", len(line)+4, line)
			}
			fmt.Fprint(w, "0000")
			return
		}
		remote.posts.Add(1)
		data, _ := io.ReadAll(r.Body)
		want := remote.want
		if want == "" {
			want = remote.head
		}
		if !bytes.Contains(data, []byte("deepen 1")) || !bytes.Contains(data, []byte("want "+want)) {
			t.Error("unexpected shallow request")
		}
		if remote.postStatus != 0 {
			http.Error(w, "secret", remote.postStatus)
			return
		}
		if remote.rejection != "" {
			line := "ERR " + remote.rejection + "\n"
			fmt.Fprintf(w, "%04x%s", len(line)+4, line)
			return
		}
		fmt.Fprintf(w, "0035shallow %s\n00000008NAK\n", want)
		if remote.stall.Load() {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Write(remote.pack)
	}))
	t.Cleanup(srv.Close)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(root, 0700))
	c, err := NewSnapshotCache(CacheOptions{Root: root, MaxBytes: 1 << 20, MaxTransfer: 4096, MaxExpanded: 8192, MaxEntries: 32, Timeout: 5 * time.Second, Idle: time.Hour})
	require.NoError(t, err)
	c.client.base.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	t.Cleanup(c.Close)
	return c, &types.DataSourceConfig{Settings: map[string]any{"provider": "gitea", "repo_url": srv.URL + "/r.git", "branch": "main", "snapshot_authorized": true}}, remote
}

func fixedConfig(cfg *types.DataSourceConfig) func(context.Context) (*types.DataSourceConfig, error) {
	return func(context.Context) (*types.DataSourceConfig, error) { return cfg, nil }
}

func TestCacheIsolation(t *testing.T) {
	c, cfg, r := fixture(t)
	use := func(ctx context.Context, dir, sha string) error {
		require.Equal(t, r.head, sha)
		data, err := os.ReadFile(filepath.Join(dir, "readme"))
		require.NoError(t, err)
		require.Equal(t, "content", string(data))
		info, err := os.Stat(filepath.Join(dir, "readme"))
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0111)
		return nil
	}
	for _, auth := range []any{false, "true", nil} {
		cfg.Settings["snapshot_authorized"] = auth
		require.Error(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
	}
	cfg.Settings["snapshot_authorized"] = true
	require.Error(t, c.WithSnapshot(t.Context(), 0, "ds", fixedConfig(cfg), use))
	require.Error(t, c.WithSnapshot(t.Context(), 1, "", fixedConfig(cfg), use))
	for _, token := range []string{"", "enc:v1:invalid"} {
		cfg.Credentials = map[string]any{"access_token": token}
		require.Error(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
	}
	cfg.Credentials = nil
	require.Zero(t, r.gets.Load())
	for _, tc := range []struct {
		tenant     uint64
		id, branch string
	}{{1, "ds", "main"}, {2, "ds", "main"}, {1, "other", "main"}, {1, "ds", "docs/main"}, {1, "ds", "main"}} {
		cfg.Settings["branch"] = tc.branch
		require.NoError(t, c.WithSnapshot(t.Context(), tc.tenant, tc.id, fixedConfig(cfg), use))
	}
	repo := cfg.Settings["repo_url"].(string)
	cfg.Settings["repo_url"] = strings.Replace(repo, "/r.git", "/%72.git", 1)
	require.NoError(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
	cfg.Settings["repo_url"] = repo + "/other"
	require.NoError(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
	require.EqualValues(t, 5, r.posts.Load())
	require.EqualValues(t, 7, r.gets.Load())
}

func TestCacheUnlink(t *testing.T) {
	c, cfg, remote := fixture(t)
	ctx := t.Context()
	use := func(context.Context, string, string) error { return nil }
	for _, id := range []string{"other", "ds"} {
		require.NoError(t, c.WithSnapshot(ctx, 1, id, fixedConfig(cfg), use))
	}
	calls := 0
	unlink := func(_ context.Context, cleanup func() error) error { calls++; return cleanup() }
	require.NoError(t, c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), func(ctx context.Context, dir, sha string) error {
		wait, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, c.Unlink(wait, 1, "ds", cfg, unlink), context.DeadlineExceeded)
		require.FileExists(t, filepath.Join(dir, "readme"))
		return nil
	}))
	require.Zero(t, calls)
	require.NoError(t, c.Unlink(ctx, 1, "ds", cfg, unlink))
	require.Equal(t, 1, calls)
	require.NoError(t, c.WithSnapshot(ctx, 1, "other", fixedConfig(cfg), use))
	require.EqualValues(t, 2, remote.posts.Load())
	require.NoError(t, c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), use))
	require.EqualValues(t, 3, remote.posts.Load())
}

func TestCacheUnlinkAfterInterruption(t *testing.T) {
	c, cfg, remote := fixture(t)
	root := c.opts.Root
	repo := cfg.Settings["repo_url"].(string)
	target := filepath.Join(root, cacheKey{1, "ds", repo, "main"}.name())
	other := filepath.Join(root, cacheKey{1, "other", repo, "main"}.name())
	for _, path := range []string{target, other} {
		require.NoError(t, os.WriteFile(path, remote.pack, 0600))
	}
	work, err := os.MkdirTemp(root, "work-")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(work, "snapshot.pack"), remote.pack, 0600))
	unrelated := filepath.Join(root, "work-keep")
	require.NoError(t, os.Mkdir(unrelated, 0700))
	c.opts.MaxBytes = 1
	called := false
	require.NoError(t, c.Unlink(t.Context(), 1, "ds", cfg, func(_ context.Context, cleanup func() error) error {
		called = true
		require.NoDirExists(t, work)
		require.FileExists(t, target)
		return cleanup()
	}))
	require.NoFileExists(t, target)
	require.True(t, called)
	require.DirExists(t, unrelated)
	data, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, remote.pack, data)
}

func TestCacheLifecycle(t *testing.T) {
	c, cfg, r := fixture(t)
	ctx := t.Context()
	root := c.opts.Root
	use := func(context.Context, string, string) error { return nil }
	run := func() error { return c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), use) }
	require.NoError(t, run())
	files, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, files, 1)
	path := filepath.Join(root, files[0].Name())
	require.NoError(t, os.WriteFile(path, []byte("broken"), 0600))
	require.NoError(t, run())
	require.EqualValues(t, 2, r.posts.Load())
	old := bytes.Clone(r.pack)
	r.head, r.pack = samplePack("100644", "new", "second")
	r.pack = r.pack[:len(r.pack)-1]
	require.Error(t, run())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, old, got)
	r.head, r.pack = samplePack("100644", "new", "second")
	require.NoError(t, run())
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, r.pack, got)
	interrupted, err := os.MkdirTemp(root, "work-")
	require.NoError(t, err)
	started, release, done := make(chan string), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), func(_ context.Context, dir, _ string) error { started <- dir; <-release; return context.Canceled })
	}()
	var dir string
	select {
	case dir = <-started:
	case err := <-done:
		t.Fatalf("snapshot failed %v", err)
	}
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	require.NoDirExists(t, interrupted)
	for _, wait := range []func(context.Context) error{c.Cleanup, func(ctx context.Context) error {
		return c.WithSnapshot(ctx, 1, "ds", func(context.Context) (*types.DataSourceConfig, error) {
			t.Error("loaded config before lock")
			return cfg, nil
		}, use)
	}} {
		short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		require.ErrorIs(t, wait(short), context.DeadlineExceeded)
		cancel()
		require.DirExists(t, dir)
	}
	close(release)
	callbackErr := <-done
	release = nil
	require.ErrorIs(t, callbackErr, context.Canceled)
	require.NoDirExists(t, dir)
	past := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, past, past))
	require.NoError(t, c.Cleanup(ctx))
	require.NoFileExists(t, path)
	require.NoError(t, run())
}

func TestCacheLimits(t *testing.T) {
	for _, kind := range []string{"post", "combined", "trailing", "expanded", "disk", "count", "link", "escape", "gitdir", "submodule", "root", "cache-link", "total", "timeout"} {
		t.Run(kind, func(t *testing.T) {
			c, cfg, r := fixture(t)
			root := c.opts.Root
			o := c.opts
			use := func(context.Context, string, string) error { return nil }
			outside := filepath.Join(t.TempDir(), "other")
			require.NoError(t, os.WriteFile(outside, []byte("safe"), 0600))
			switch kind {
			case "post":
				o.MaxTransfer = int64(len(r.pack))
			case "combined":
				o.MaxTransfer = int64(len(r.pack)) + 100
			case "trailing":
				r.pack = append(r.pack, 0)
			case "expanded":
				r.head, r.pack = samplePack("100644", "file", strings.Repeat("x", 10000))
			case "disk":
				o.MaxBytes = int64(len(r.pack)) + 2
			case "count":
				o.MaxEntries = 2
			case "link":
				r.head, r.pack = samplePack("120000", "link", outside)
			case "escape":
				r.head, r.pack = samplePack("100644", "../escape", "bad")
			case "gitdir":
				r.head, r.pack = samplePack("100644", ".Git", "bad")
			case "submodule":
				r.head, r.pack = samplePack("160000", "module", "bad")
			case "root":
				o.Root = filepath.Join(t.TempDir(), "link")
				require.NoError(t, os.Symlink(root, o.Root))
			case "cache-link":
				require.NoError(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
				files, _ := os.ReadDir(root)
				path := filepath.Join(root, files[0].Name())
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Symlink(outside, path))
			case "total":
				require.NoError(t, c.WithSnapshot(t.Context(), 2, "ds", fixedConfig(cfg), use))
				o.MaxBytes = int64(len(r.pack)) * 2
			case "timeout":
				o.Timeout = time.Nanosecond
			}
			other, err := NewSnapshotCache(o)
			if err == nil {
				defer other.Close()
				other.client.base.TLSClientConfig = c.client.base.TLSClientConfig.Clone()
				err = other.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), func(context.Context, string, string) error { t.Error("unexpected snapshot"); return nil })
			}
			require.Error(t, err)
			got, err := os.ReadFile(outside)
			require.NoError(t, err)
			require.Equal(t, "safe", string(got))
			files, err := os.ReadDir(root)
			require.NoError(t, err)
			if kind != "cache-link" && kind != "total" {
				require.Empty(t, files)
			}
		})
	}
}

func TestCacheDelta(t *testing.T) {
	c, cfg, r := fixture(t)
	for _, size := range []int{7, 4100} {
		body := strings.Repeat("z", size)
		r.head, r.pack = encodeSample("100644", "readme", body, true, "")
		err := c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), func(_ context.Context, dir, _ string) error {
			got, err := os.ReadFile(filepath.Join(dir, "readme"))
			require.NoError(t, err)
			require.Equal(t, body, string(got))
			return nil
		})
		if size == 7 {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
}

func TestCacheUploadPack(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires local git for synthetic upload-pack")
	}
	repo := t.TempDir()
	ctx := t.Context()
	run := func(input io.Reader, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, git, args...)
		cmd.Dir = repo
		cmd.Env = []string{"HOME=" + repo, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
		cmd.Stdin = input
		return cmd.Output()
	}
	_, err = run(nil, "init", "--bare", "--template=", "--initial-branch=main")
	require.NoError(t, err)
	head, pack := samplePack("100644", "readme", "hello")
	_, err = run(bytes.NewReader(pack), "index-pack", "--stdin")
	require.NoError(t, err)
	_, err = run(nil, "update-ref", "refs/heads/main", head)
	require.NoError(t, err)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, token, ok := r.BasicAuth()
		if !ok || user != "oauth2" || token != "synthetic-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		args := []string{"upload-pack", "--stateless-rpc"}
		if r.Method == http.MethodGet {
			args = append(args, "--advertise-refs")
			fmt.Fprint(w, "001e# service=git-upload-pack\n0000")
		}
		out, err := run(r.Body, append(args, ".")...)
		if err != nil {
			t.Error(err)
			return
		}
		w.Write(out)
	}))
	defer srv.Close()
	c, cfg, _ := fixture(t)
	c.client.base.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.Settings["repo_url"] = srv.URL + "/synthetic.git"
	cfg.Credentials = map[string]any{"access_token": "synthetic-token"}
	use := func(_ context.Context, dir, sha string) error {
		require.Equal(t, head, sha)
		got, err := os.ReadFile(filepath.Join(dir, "readme"))
		require.NoError(t, err)
		require.Equal(t, "hello", string(got))
		return nil
	}
	require.NoError(t, c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), use))
	files, err := os.ReadDir(c.opts.Root)
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(filepath.Join(c.opts.Root, files[0].Name()))
	require.NoError(t, err)
	require.NotContains(t, string(data), "synthetic-token")
	cfg.Credentials = nil
	require.Error(t, c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), use))
}

func TestCacheInterruptedTransfer(t *testing.T) {
	c, cfg, r := fixture(t)
	r.stall.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	use := func(context.Context, string, string) error { return nil }
	require.ErrorIs(t, c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), use), context.DeadlineExceeded)
	require.EqualValues(t, 1, r.posts.Load())
	files, err := os.ReadDir(c.opts.Root)
	require.NoError(t, err)
	require.Empty(t, files)
	r.stall.Store(false)
	require.NoError(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
}

func TestCacheReachability(t *testing.T) {
	for _, variant := range []string{"extra-blob", "extra-tree", "duplicate"} {
		t.Run(variant, func(t *testing.T) {
			c, cfg, r := fixture(t)
			r.head, r.pack = encodeSample("100644", "file", "hello", true, variant)
			err := c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), func(context.Context, string, string) error { t.Error("unexpected unreachable object"); return nil })
			require.Error(t, err)
			files, err := os.ReadDir(c.opts.Root)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestCacheIncompleteTree(t *testing.T) {
	c, cfg, r := fixture(t)
	ctx := t.Context()
	uses := 0
	run := func() error {
		return c.WithSnapshot(ctx, 1, "ds", fixedConfig(cfg), func(_ context.Context, dir, _ string) error {
			uses++
			got, err := os.ReadFile(filepath.Join(dir, "readme"))
			require.NoError(t, err)
			require.Equal(t, "content", string(got))
			return nil
		})
	}
	require.NoError(t, run())
	files, err := os.ReadDir(c.opts.Root)
	require.NoError(t, err)
	path := filepath.Join(c.opts.Root, files[0].Name())
	sha, broken := encodeSample("100755", "readme", "content", false, "missing-blob")
	require.Equal(t, r.head, sha)
	require.NoError(t, os.WriteFile(path, broken, 0600))
	require.NoError(t, run())
	require.NoError(t, run())
	require.EqualValues(t, 2, r.posts.Load())
	require.Equal(t, 3, uses)
	require.NoError(t, os.WriteFile(path, broken, 0600))
	r.pack = broken
	require.Error(t, run())
	require.EqualValues(t, 3, r.posts.Load())
	require.Equal(t, 3, uses)
	files, err = os.ReadDir(c.opts.Root)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestCacheCorruptHeaderRefetch(t *testing.T) {
	for _, field := range []string{"count", "length"} {
		t.Run(field, func(t *testing.T) {
			c, cfg, r := fixture(t)
			run := func() error {
				return c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), func(context.Context, string, string) error { return nil })
			}
			require.NoError(t, run())
			files, err := os.ReadDir(c.opts.Root)
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(c.opts.Root, files[0].Name())
			bad := bytes.Clone(r.pack)
			if field == "count" {
				binary.BigEndian.PutUint32(bad[8:12], uint32(c.opts.MaxEntries+1))
			} else {
				// Blob length 8193 exceeds the fixture's 8192-byte expansion limit.
				copy(bad[12:], []byte{0xb1, 0x80, 0x04})
			}
			require.NoError(t, os.WriteFile(path, bad, 0600))
			require.EqualValues(t, 1, r.posts.Load())
			require.NoError(t, run())
			require.EqualValues(t, 2, r.posts.Load())
			require.NoError(t, run())
			require.EqualValues(t, 2, r.posts.Load())
		})
	}
}

func TestCacheLocalLimitDoesNotRefetch(t *testing.T) {
	c, cfg, r := fixture(t)
	use := func(context.Context, string, string) error { return nil }
	require.NoError(t, c.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use))
	for _, kind := range []string{"disk", "expanded", "objects"} {
		t.Run(kind, func(t *testing.T) {
			opts := c.opts
			switch kind {
			case "disk":
				opts.MaxBytes = int64(len(r.pack)) + 1
			case "expanded":
				opts.MaxExpanded = 2
			case "objects":
				opts.MaxEntries = 2
			}
			other, err := NewSnapshotCache(opts)
			require.NoError(t, err)
			defer other.Close()
			other.client.base.TLSClientConfig = c.client.base.TLSClientConfig.Clone()
			before := r.posts.Load()
			require.ErrorIs(t, other.WithSnapshot(t.Context(), 1, "ds", fixedConfig(cfg), use), errQuota)
			require.Equal(t, before, r.posts.Load())
		})
	}
}

func TestCacheCleanupAfterQuotaReduction(t *testing.T) {
	for _, kind := range []string{"bytes", "slots"} {
		t.Run(kind, func(t *testing.T) {
			c, _, _ := fixture(t)
			opts := c.opts
			for i := range 100 {
				path := filepath.Join(opts.Root, fmt.Sprintf("%064x.pack", i))
				require.NoError(t, os.WriteFile(path, []byte("pack"), 0600))
			}
			interrupted, err := os.MkdirTemp(opts.Root, "work-")
			require.NoError(t, err)
			dir, err := os.Open(opts.Root)
			require.NoError(t, err)
			names, err := dir.Readdirnames(-1)
			require.NoError(t, err)
			require.NoError(t, dir.Close())
			var expired []string
			past := time.Now().Add(-2 * time.Hour)
			for _, name := range names[64:] {
				if strings.HasSuffix(name, ".pack") {
					path := filepath.Join(opts.Root, name)
					require.NoError(t, os.Chtimes(path, past, past))
					expired = append(expired, path)
				}
			}
			opts.MaxEntries = 200
			if kind == "bytes" {
				opts.MaxBytes = 8
			} else {
				opts.MaxEntries = 2
			}
			other, err := NewSnapshotCache(opts)
			require.NoError(t, err)
			defer other.Close()
			require.Error(t, other.Cleanup(t.Context()))
			for _, path := range expired {
				require.NoFileExists(t, path)
			}
			require.NoDirExists(t, interrupted)
			files, err := os.ReadDir(opts.Root)
			require.NoError(t, err)
			require.Len(t, files, 100-len(expired))
		})
	}
}

func TestCacheManifest(t *testing.T) {
	c, cfg, r := fixture(t)
	rules, err := CompileRules([]string{"**", "absent.md"}, []string{"missing/"})
	require.NoError(t, err)
	read := func() (ManifestResult, error) {
		return c.ReadManifest(t.Context(), 1, "ds", fixedConfig(cfg), rules, 3)
	}
	r.head, r.pack = samplePack("120000", "link.md", "target")
	m, err := read()
	require.NoError(t, err)
	require.Equal(t, r.head, m.SHA)
	require.True(t, m.RootCommit)
	require.Equal(t, "symlink", m.Entries[0].Reason)
	require.Equal(t, []string{"absent.md"}, m.Unmatched.Include)
	require.Equal(t, []string{"missing/"}, m.Unmatched.Exclude)
	_, err = read()
	require.NoError(t, err)
	require.EqualValues(t, 1, r.posts.Load())
	r.head, r.pack = samplePack("100644", "a.md", "hello")
	m, err = read()
	require.NoError(t, err)
	require.Equal(t, "too_large", m.Entries[0].Reason)
	r.head, r.pack = samplePack("100644", "bad\xff.md", "x")
	m, err = read()
	require.Error(t, err)
	require.Empty(t, m)
}

func TestReadConfirmed(t *testing.T) {
	c, cfg, r := fixture(t)
	r.want, r.pack = encodeSample("100755", "first.md", "old", false, "batch")
	blob := plumbing.ComputeHash(plumbing.BlobObject, []byte("old")).String()
	selected := map[string]string{"second.markdown": blob, "first.md": blob}
	read := func() (map[string][]byte, error) {
		return c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), r.want, selected, 3)
	}
	for range 2 {
		files, err := read()
		require.NoError(t, err)
		require.Equal(t, map[string][]byte{"first.md": []byte("old"), "second.markdown": []byte("old")}, files)
		files["first.md"][0] = 'x'
		require.Equal(t, "old", string(files["second.markdown"]))
		require.NoError(t, c.Cleanup(t.Context()))
	}
	selected["first.md"] = strings.Repeat("a", 40)
	files, err := read()
	require.ErrorIs(t, err, datasource.ErrGitPreviewRequired)
	require.Nil(t, files)
	require.EqualValues(t, 1, r.posts.Load())
	require.EqualValues(t, 3, r.gets.Load())
}

func TestReadConfirmedWrongCommit(t *testing.T) {
	c, cfg, r := fixture(t)
	r.want = strings.Repeat("a", 40)
	r.head, r.pack = samplePack("100644", "first.md", "new")
	files, err := c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), r.want, map[string]string{"first.md": plumbing.ComputeHash(plumbing.BlobObject, []byte("new")).String()}, 10)
	require.ErrorIs(t, err, datasource.ErrGitPreviewRequired)
	require.Nil(t, files)
	require.EqualValues(t, 1, r.posts.Load())
}

func TestReadConfirmedRejectsInvalidContent(t *testing.T) {
	for _, tc := range []struct{ mode, name, body string }{
		{"100644", "a.md", ""},
		{"100644", "a.md", " \n\t"},
		{"120000", "link.md", "a.md"},
		{"100644", "a.txt", "test"},
		{"100644", "a.md", "\x00"},
		{"100644", "a.md", "\xff"},
		{"100644", "a.md", "large"},
	} {
		t.Run(tc.mode+tc.name, func(t *testing.T) {
			c, cfg, r := fixture(t)
			r.head, r.pack = samplePack(tc.mode, tc.name, tc.body)
			blob := plumbing.ComputeHash(plumbing.BlobObject, []byte(tc.body)).String()
			files, err := c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), r.head, map[string]string{tc.name: blob}, 4)
			require.Error(t, err)
			require.Nil(t, files)
		})
	}
}

func TestReadConfirmedBranchMissing(t *testing.T) {
	c, cfg, r := fixture(t)
	cfg.Settings["branch"] = "deleted"
	files, err := c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), r.head, map[string]string{"a.md": r.head}, 10)
	require.ErrorIs(t, err, datasource.ErrGitPreviewRequired)
	require.Nil(t, files)
	require.Zero(t, r.posts.Load())
}

func TestReadConfirmedReplacesWrongCache(t *testing.T) {
	c, cfg, r := fixture(t)
	r.want, r.pack = samplePack("100644", "a.md", "old")
	key, err := snapshotKey(1, "s", cfg.Settings["repo_url"].(string), "main")
	require.NoError(t, err)
	_, wrong := samplePack("100644", "a.md", "new")
	require.NoError(t, os.WriteFile(filepath.Join(c.opts.Root, key.name()), wrong, 0600))
	selected := map[string]string{"a.md": plumbing.ComputeHash(plumbing.BlobObject, []byte("old")).String()}
	files, err := c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), r.want, selected, 10)
	require.NoError(t, err)
	require.Equal(t, "old", string(files["a.md"]))
	require.EqualValues(t, 1, r.posts.Load())
	cfg.Settings["snapshot_authorized"] = false
	files, err = c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), r.want, selected, 10)
	require.Error(t, err)
	require.Nil(t, files)
	require.EqualValues(t, 1, r.gets.Load())
}

func TestReadConfirmedUploadFailure(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name      string
		status    int
		rejection string
		limit     int64
		want      error
	}{
		{"missing", 0, "upload-pack: not our ref " + sha, 0, datasource.ErrGitPreviewRequired},
		{"other", 0, "secret", 0, nil},
		{"temporary", 503, "", 0, nil},
		{"authentication", 401, "", 0, transport.ErrAuthenticationRequired},
		{"authorization", 403, "", 0, transport.ErrAuthorizationFailed},
		{"quota", 0, "", 300, errQuota},
		{"header quota", 0, "", 180, errQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, cfg, r := fixture(t)
			r.want, r.postStatus, r.rejection = sha, tc.status, tc.rejection
			if tc.limit > 0 {
				c.opts.MaxTransfer = tc.limit
			}
			files, err := c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), sha, map[string]string{"a.md": sha}, 10)
			require.EqualValues(t, 1, r.posts.Load())
			require.Nil(t, files)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
			if tc.want != datasource.ErrGitPreviewRequired {
				require.NotErrorIs(t, err, datasource.ErrGitPreviewRequired)
			}
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.EqualError(t, err, "git transport failed")
				if tc.name == "other" {
					require.NotErrorIs(t, err, ErrTransport)
				}
				if tc.name == "temporary" {
					require.ErrorIs(t, err, ErrTransport)
				}
			}
		})
	}
}

func TestCacheUnlinkRejected(t *testing.T) {
	c, cfg, remote := fixture(t)
	target := filepath.Join(c.opts.Root, cacheKey{1, "ds", cfg.Settings["repo_url"].(string), "main"}.name())
	require.NoError(t, os.WriteFile(target, remote.pack, 0600))
	require.ErrorIs(t, c.Unlink(t.Context(), 1, "ds", cfg, func(context.Context, func() error) error { return types.ErrGitSourceOccupied }), types.ErrGitSourceOccupied)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, remote.pack, data)
}

func TestCacheUnlinkCleanupFailure(t *testing.T) {
	c, cfg, remote := fixture(t)
	target := filepath.Join(c.opts.Root, cacheKey{1, "ds", cfg.Settings["repo_url"].(string), "main"}.name())
	require.NoError(t, os.WriteFile(target, remote.pack, 0600))
	committed := false
	err := c.Unlink(t.Context(), 1, "ds", cfg, func(_ context.Context, cleanup func() error) error {
		require.NoError(t, os.Rename(target, target+".original"))
		require.NoError(t, os.Mkdir(target, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), remote.pack, 0600))
		if err := cleanup(); err != nil {
			return err
		}
		committed = true
		return nil
	})
	require.Error(t, err)
	require.False(t, committed)
}

func TestCacheManifestRecovery(t *testing.T) {
	c, cfg, r := fixture(t)
	r.head, r.pack = samplePack("100644", "a.md", "hello")
	c.opts.MaxBytes = int64(len(r.pack))
	rules, err := CompileRules([]string{"**"}, nil)
	require.NoError(t, err)
	read := func() (ManifestResult, error) {
		return c.ReadManifest(t.Context(), 1, "ds", fixedConfig(cfg), rules, 16)
	}
	before, err := read()
	require.NoError(t, err)
	require.Len(t, before.Entries, 1)
	r.offline.Store(true)
	m, err := read()
	require.Error(t, err)
	require.Empty(t, m)
	r.offline.Store(false)
	files, err := os.ReadDir(c.opts.Root)
	require.NoError(t, err)
	require.Len(t, files, 1)
	bad := bytes.Clone(r.pack)
	bad[len(bad)-1] ^= 1
	require.NoError(t, os.WriteFile(filepath.Join(c.opts.Root, files[0].Name()), bad, 0600))
	r.postStatus = http.StatusServiceUnavailable
	m, err = read()
	require.Error(t, err)
	require.Empty(t, m)
	r.postStatus = 0
	m, err = read()
	require.NoError(t, err)
	require.Equal(t, before, m)
	_, err = read()
	require.NoError(t, err)
	require.EqualValues(t, 3, r.posts.Load())
}

func TestGitCheckPinsHeadWithoutFetchingPack(t *testing.T) {
	c, cfg, r := fixture(t)
	sha, err := c.ResolveHead(t.Context(), cfg)
	require.NoError(t, err)
	require.Equal(t, r.head, sha)
	require.Zero(t, r.posts.Load())
	r.want = sha
	r.head = strings.Repeat("b", 40)
	rules, err := CompileRules([]string{"**"}, nil)
	require.NoError(t, err)
	m, err := c.ReadManifest(WithTargetCommit(t.Context(), sha), 1, "source", fixedConfig(cfg), rules, 1024)
	require.NoError(t, err)
	require.Equal(t, sha, m.SHA)
	require.EqualValues(t, 1, r.posts.Load())
}

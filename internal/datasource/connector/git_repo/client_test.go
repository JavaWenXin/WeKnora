package git_repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

func allowLocal(t *testing.T) {
	t.Setenv("SSRF_WHITELIST", "127.0.0.1")
	t.Setenv("SSRF_WHITELIST_EXTRA", "")
	utils.ResetSSRFWhitelistForTest()
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
}

func TestParseTarget(t *testing.T) {
	allowLocal(t)
	const repo = "https://127.0.0.1/team/docs.git"
	for _, provider := range []string{"gitea", "gitlab"} {
		cfg := &types.DataSourceConfig{Settings: map[string]any{"provider": provider, "repo_url": repo, "branch": "docs/main"}, Credentials: map[string]any{"access_token": "dummy"}}
		got, err := parseTarget(cfg)
		if err != nil || got.provider != provider || got.repoURL != repo || got.branch != "docs/main" {
			t.Fatalf("target = %+v, err = %v", got, err)
		}
	}
	for _, tc := range []struct{ key, value string }{
		{"provider", "other"},
		{"repo_url", "https://u:p@127.0.0.1/r"},
		{"repo_url", repo + "?x"},
		{"repo_url", repo + "?"},
		{"repo_url", repo + "#x"},
		{"repo_url", repo + "#"},
		{"repo_url", "http://127.0.0.1/r"},
		{"repo_url", "ssh://127.0.0.1/r"},
		{"repo_url", "https://127.0.0.1"},
		{"repo_url", repo + "%3Fx"},
		{"repo_url", repo + "%23x"},
		{"repo_url", "https://127.0.0.2/r"},
		{"branch", ""},
		{"branch", "HEAD"},
		{"branch", "refs/heads/main"},
		{"branch", "bad..ref"},
		{"branch", "a.lock"},
		{"branch", "main "},
		{"branch", "-x"},
		{"access_token", "dummy"},
	} {
		cfg := &types.DataSourceConfig{Settings: map[string]any{"provider": "gitea", "repo_url": repo, "branch": "main"}}
		cfg.Settings[tc.key] = tc.value
		if _, err := parseTarget(cfg); err == nil {
			t.Errorf("accepted %s=%q", tc.key, tc.value)
		}
	}
}

func TestResolveHead(t *testing.T) {
	allowLocal(t)
	const sha = "1234567890123456789012345678901234567890"
	const token = "dummy-secret"
	for _, tc := range []struct {
		name, auth, branch string
		status             int
		want               string
	}{
		{"anonymous", "", "main", 200, sha},
		{"oauth2", token, "main", 200, sha},
		{"tag only", token, "other", 200, ""},
		{"unauthorized", token, "main", 401, ""},
		{"reflected error", token, "main", 500, ""},
		{"redirect", token, "main", 302, ""},
		{"certificate", token, "main", 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 {
					t.Error("redirect followed")
					return
				}
				if r.Method != "GET" || r.URL.RequestURI() != "/repo.git/info/refs?service=git-upload-pack" {
					t.Error("unexpected Git request")
				}
				user, pass, ok := r.BasicAuth()
				if tc.auth == "" && r.Header.Get("Authorization") != "" || tc.auth != "" && (!ok || user != "oauth2" || pass != tc.auth) {
					t.Error("unexpected authorization")
				}
				if tc.status == 302 {
					http.Redirect(w, r, "/next?secret="+token, 302)
					return
				}
				if tc.status != 200 {
					http.Error(w, token, tc.status)
					return
				}
				w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
				fmt.Fprint(w, "001e# service=git-upload-pack\n0000")
				for _, line := range []string{strings.Repeat("c", 40) + " HEAD\x00multi_ack\n", strings.Repeat("a", 40) + " refs/tags/main\n", strings.Repeat("b", 40) + " refs/tags/other\n", sha + " refs/heads/main\n"} {
					fmt.Fprintf(w, "%04x%s", len(line)+4, line)
				}
				fmt.Fprint(w, "0000")
			}))
			defer srv.Close()
			target := target{provider: "gitea", repoURL: srv.URL + "/repo.git", branch: tc.branch}
			var got string
			var err error
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.name == "certificate" {
				got, err = resolveHead(ctx, target, tc.auth)
				if calls.Load() != 0 || err == nil || !strings.Contains(err.Error(), "certificate") {
					t.Fatalf("certificate rejection: %v", err)
				}
			} else {
				c := newGitClient(5 * time.Second)
				defer c.close()
				c.base.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				got, err = c.resolveHead(ctx, target, tc.auth)
				if calls.Load() != 1 {
					t.Fatalf("requests = %d", calls.Load())
				}
			}
			if tc.status == 401 && !errors.Is(err, transport.ErrAuthenticationRequired) {
				t.Error("missing authentication error")
			}
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, err = %v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Error("token disclosed")
			}
		})
	}
}

func TestParseTargetTokenPath(t *testing.T) {
	allowLocal(t)
	const token = "dummy-secret"
	for _, segment := range []string{token, "dummy%2Dsecret", "dummy%252Dsecret"} {
		repo := "https://127.0.0.1/team/" + segment + ".git"
		cfg := &types.DataSourceConfig{Settings: map[string]any{"provider": "gitlab", "repo_url": repo, "branch": "main"}, Credentials: map[string]any{"access_token": token}}
		if _, err := parseTarget(cfg); err == nil || strings.Contains(err.Error(), token) {
			t.Error("credential in path must be rejected safely")
		}
		c := newGitClient(time.Second)
		if _, err := c.newUploadPackSession(target{repoURL: repo}, token); err == nil || strings.Contains(err.Error(), token) {
			t.Error("session must reject credential in path")
		}
		c.close()
	}
}

func TestGitHTTPTruncation(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
		truncated          bool
	}{
		{"refs", "GET", "0035secret", true},
		{"shallow", "POST", "0035secret", true},
		{"pack", "POST", "00000008NAK\nPACKsecret", true},
		{"invalid refs", "GET", "0035secret", false},
		{"invalid shallow", "POST", "0035secret", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, cfg, remote := fixture(t)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method {
					line := remote.head + " refs/heads/main\x00shallow\n"
					fmt.Fprintf(w, "001e# service=git-upload-pack\n0000%04x%s0000", len(line)+4, line)
					return
				}
				if tc.truncated {
					w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+1))
				}
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			cfg.Settings["repo_url"] = srv.URL + "/r.git"
			c.client.base.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			check := func(err error) {
				t.Helper()
				if err == nil || errors.Is(err, ErrTransport) != tc.truncated || strings.Contains(err.Error(), "secret") {
					t.Errorf("err=%v, retryable=%v, want %v", err, errors.Is(err, ErrTransport), tc.truncated)
				}
			}
			if tc.method == "GET" {
				_, err := c.client.resolveHead(t.Context(), target{repoURL: srv.URL + "/r.git", branch: "main"}, "")
				check(err)
			}
			_, err := c.ReadConfirmed(t.Context(), 1, "s", fixedConfig(cfg), remote.head, map[string]string{"a.md": remote.head}, 10)
			check(err)
		})
	}
}

func TestResolveHeadResponseLimits(t *testing.T) {
	allowLocal(t)
	const sha = "1234567890123456789012345678901234567890"
	for _, mode := range []string{"refs", "error", "pack"} {
		t.Run(mode, func(t *testing.T) {
			var completed atomic.Bool
			const blocks = 1024
			chunk := strings.Repeat("x", 16384)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "refs":
					fmt.Fprint(w, "001e# service=git-upload-pack\n0000")
					line := sha + " refs/heads/main\x00multi_ack\n"
					fmt.Fprintf(w, "%04x%s", len(line)+4, line)
					ref := sha + " refs/heads/another\n"
					block := strings.Repeat(fmt.Sprintf("%04x%s", len(ref)+4, ref), 256)
					for range blocks {
						if _, err := io.WriteString(w, block); err != nil {
							return
						}
					}
					fmt.Fprint(w, "0000")
					return
				case "error":
					w.WriteHeader(401)
				case "pack":
					fmt.Fprint(w, "0008NAK\n")
				}
				w.(http.Flusher).Flush()
				for range blocks {
					if _, err := io.WriteString(w, chunk); err != nil {
						return
					}
				}
				completed.Store(true)
			}))
			defer srv.Close()
			c := newGitClient(10 * time.Second)
			defer c.close()
			c.base.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			target := target{repoURL: srv.URL + "/r.git", branch: "main"}
			if mode != "pack" {
				_, err := c.resolveHead(t.Context(), target, "")
				srv.Close()
				if err == nil {
					t.Fatal("accepted oversized refs")
				}
				if mode == "error" && (!errors.Is(err, transport.ErrAuthenticationRequired) || completed.Load()) {
					t.Fatal("expected early rejection of oversized 401")
				}
				return
			}
			session, err := c.newUploadPackSession(target, "")
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			req := packp.NewUploadPackRequest()
			req.Wants = []plumbing.Hash{plumbing.NewHash(sha)}
			res, err := session.UploadPack(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			n, err := io.Copy(io.Discard, res)
			if err != nil || n != int64(blocks*len(chunk)) {
				t.Fatalf("pack bytes=%d err=%v", n, err)
			}
		})
	}
}

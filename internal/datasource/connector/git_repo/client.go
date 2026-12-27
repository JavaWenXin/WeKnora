package git_repo

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

type gitClient struct {
	base *http.Transport
	git  transport.Transport
}

const maxRefBytes = 8 << 20

type gitTransport struct{ base http.RoundTripper }
type transferKey struct{}
type transferBudget struct {
	remaining int64
	readErr   error
}

// go-git 会将响应解码错误转为字符串，需在读取时记录传输错误。
type limitedPackBody struct {
	io.ReadCloser
	budget *transferBudget
}

func (b limitedPackBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		b.budget.readErr = errQuota
	} else if errors.Is(err, io.ErrUnexpectedEOF) {
		b.budget.readErr = ErrTransport
	}
	return n, err
}

func (g gitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := g.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	budget, _ := req.Context().Value(transferKey{}).(*transferBudget)
	switch {
	case res.StatusCode < 200 || res.StatusCode >= 300:
		// go-git buffers error bodies and includes their contents in errors.
		res.Body.Close()
		res.Body = http.NoBody
		res.ContentLength = 0
	case req.Method == http.MethodPost && budget != nil:
		res.Body = limitedPackBody{http.MaxBytesReader(nil, res.Body, budget.remaining), budget}
	case req.Method == http.MethodGet:
		defer res.Body.Close()
		limit := int64(maxRefBytes)
		if budget != nil {
			limit = min(limit, budget.remaining)
		}
		refs, err := io.ReadAll(http.MaxBytesReader(nil, res.Body, limit))
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrTransport
		}
		if err != nil {
			return nil, err
		}
		if budget != nil {
			budget.remaining -= int64(len(refs))
		}
		res.Body = io.NopCloser(bytes.NewReader(refs))
	}
	return res, nil
}

func newGitClient(timeout time.Duration) *gitClient {
	cfg := utils.DefaultSSRFSafeHTTPClientConfig()
	cfg.Timeout = timeout
	cfg.DisableCompression = true
	base := utils.NewSSRFSafeTransport(cfg)
	c := utils.NewSSRFSafeHTTPClientWithTransport(cfg, gitTransport{base: base})
	git := githttp.NewClientWithOptions(c, &githttp.ClientOptions{RedirectPolicy: githttp.NoFollowRedirects})
	return &gitClient{base: base, git: git}
}

func (c *gitClient) close() { c.base.CloseIdleConnections() }

func resolveHead(ctx context.Context, t target, token string) (string, error) {
	c := newGitClient(30 * time.Second)
	defer c.close()
	return c.resolveHead(ctx, t, token)
}

func (c *gitClient) resolveHead(ctx context.Context, t target, token string) (string, error) {
	session, err := c.newUploadPackSession(t, token)
	if err != nil {
		return "", err
	}
	defer session.Close()
	refs, err := session.AdvertisedReferencesContext(ctx)
	if err != nil {
		return "", gitError(err)
	}
	hash := refs.References[plumbing.NewBranchReferenceName(t.branch).String()]
	if hash.IsZero() {
		return "", errors.New("git branch not found")
	}
	return hash.String(), nil
}

func (c *gitClient) newUploadPackSession(t target, token string) (transport.UploadPackSession, error) {
	if err := validateRepoURL(t.repoURL, token); err != nil {
		return nil, err
	}
	ep, err := transport.NewEndpoint(t.repoURL)
	if err != nil || ep.Protocol != "https" {
		return nil, errors.New("invalid git endpoint")
	}
	var auth transport.AuthMethod
	if token != "" {
		auth = &githttp.BasicAuth{Username: "oauth2", Password: token}
	}
	session, err := c.git.NewUploadPackSession(ep, auth)
	if err != nil {
		return nil, gitError(err)
	}
	return session, nil
}

// Remote errors may include arbitrary response bodies or redirect URLs.
var ErrTransport = errors.New("git transport failed")

func gitError(err error) error {
	var unexpected *plumbing.UnexpectedError
	if errors.As(err, &unexpected) {
		err = unexpected.Err
	}
	for _, kind := range []error{context.Canceled, context.DeadlineExceeded, ErrTransport, transport.ErrAuthenticationRequired, transport.ErrAuthorizationFailed, transport.ErrRepositoryNotFound} {
		if errors.Is(err, kind) {
			return kind
		}
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return errors.New("git TLS certificate verification failed")
	}
	var op *net.OpError
	var dns *net.DNSError
	var response *githttp.Err
	if errors.As(err, &op) || errors.As(err, &dns) {
		return ErrTransport
	}
	if errors.As(err, &response) && response.Response != nil {
		code := response.StatusCode()
		if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500 {
			return ErrTransport
		}
	}
	return errors.New("git transport failed")
}

func snapshotError(ctx context.Context, err error) error {
	// go-git can lose the cancellation cause when decoding an upload-pack response.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if budget, _ := ctx.Value(transferKey{}).(*transferBudget); budget != nil && budget.readErr != nil {
		return budget.readErr
	}
	return gitError(err)
}

var errUnadvertisedCommit = errors.New("git commit unavailable")

func fetchShallow(ctx context.Context, session transport.UploadPackSession, head plumbing.Hash) ([]byte, error) {
	req := packp.NewUploadPackRequest()
	req.Depth = packp.DepthCommits(1)
	req.Wants = []plumbing.Hash{head}
	if err := req.Capabilities.Set(capability.Shallow); err != nil {
		return nil, err
	}
	res, err := session.UploadPack(ctx, req)
	if err != nil {
		// go-git v5 将 pktline.ErrorLine 格式化为文本，仅识别请求的对象。
		if ctx.Err() == nil && err.Error() == "error decoding upload-pack response: upload-pack: not our ref "+head.String() {
			return nil, errUnadvertisedCommit
		}
		return nil, snapshotError(ctx, err)
	}
	defer res.Close()
	data, err := io.ReadAll(res)
	if err != nil {
		return nil, snapshotError(ctx, err)
	}
	return data, nil
}

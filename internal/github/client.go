// Package github is the worker's small GitHub REST client: installation
// tokens, issue threads, and comments.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jbrisbin/pairwithme/internal/secrets"
)

// Config selects GitHub App credentials.
type Config struct {
	AppID            int64  `config:"app-id" usage:"GitHub App id"`
	PrivateKeyFile   string `config:"private-key-file" usage:"GitHub App private key PEM file"`
	PrivateKeySecret string `config:"private-key-secret" usage:"Secret Manager version holding the GitHub App private key"`
	BaseURL          string `config:"base-url" default:"https://api.github.com" usage:"GitHub REST API base URL"`
}

// Error is a GitHub API failure. It never carries response bodies.
type Error struct {
	Kind   string
	Status int
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("GitHub request failed: %s (HTTP %d)", e.Kind, e.Status)
	}
	return "GitHub request failed: " + e.Kind
}

// Client calls the GitHub API as an App or one of its installations.
type Client struct {
	base string
	http *http.Client
	apps *appTokens

	readMu               sync.Mutex
	readTokens           map[readScope]*appTokens
	publicationTokens    *appTokens
	reviewReactionTokens *appTokens
	reactionLogin        atomic.Pointer[string]
}

// Open resolves credentials and builds a client.
func Open(ctx context.Context, cfg Config, credentialsFile string, repositoryID int64) (*Client, error) {
	if cfg.AppID <= 0 {
		return nil, fmt.Errorf("--github.app-id must be positive")
	}
	c := &Client{
		base: strings.TrimRight(cfg.BaseURL, "/"),
		http: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if c.base == "" {
		c.base = "https://api.github.com"
	}
	u, err := url.Parse(c.base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(c.base, "#") {
		return nil, fmt.Errorf("--github.base-url must use HTTPS without credentials, query or fragment")
	}
	if repositoryID <= 0 {
		return nil, fmt.Errorf("repository ID must be positive")
	}
	var pem []byte
	switch {
	case cfg.PrivateKeyFile != "" && cfg.PrivateKeySecret != "":
		return nil, fmt.Errorf("choose exactly one of --github.private-key-file and --github.private-key-secret")
	case cfg.PrivateKeyFile != "":
		pem, err = readFile(cfg.PrivateKeyFile)
	case cfg.PrivateKeySecret != "":
		pem, err = secrets.LoadSecret(ctx, cfg.PrivateKeySecret, credentialsFile)
	default:
		return nil, fmt.Errorf("choose exactly one of --github.private-key-file and --github.private-key-secret")
	}
	if err != nil {
		return nil, err
	}
	if c.apps, err = newAppTokens(cfg.AppID, repositoryID, pem); err != nil {
		return nil, err
	}
	c.apps.base = c.base
	return c, nil
}

func readFile(path string) ([]byte, error) {
	const limit = 1 << 20
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(b) > limit {
		return nil, fmt.Errorf("read %s: file exceeds %d bytes", path, limit)
	}
	return b, nil
}

// DropInstallationToken forgets a locally cached App token. It does not revoke
// issued tokens or stop an in-flight mint.
func (c *Client) DropInstallationToken(installationID int64) {
	c.apps.Drop(installationID)
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for _, tokens := range c.readTokens {
		tokens.Drop(installationID)
	}
	if c.publicationTokens != nil {
		c.publicationTokens.Drop(installationID)
	}
	if c.reviewReactionTokens != nil {
		c.reviewReactionTokens.Drop(installationID)
	}
}

// request sends an API call using the installation's token.
func (c *Client) request(ctx context.Context, inst int64, method, path, accept string, in, out any) (*http.Response, []byte, error) {
	tok, err := c.apps.Token(ctx, inst)
	if err != nil {
		return nil, nil, err
	}
	return c.requestWithBearer(ctx, tok, method, path, accept, in, out)
}

// requestWithBearer JSON-encodes in and decodes a 2xx response into out
// when those arguments are non-nil.
func (c *Client) requestWithBearer(ctx context.Context, tok, method, path, accept string, in, out any) (*http.Response, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, nil, &Error{Kind: "request"}
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "pairwithme")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := chargeReferenceRequest(ctx); err != nil {
		return nil, nil, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, &Error{Kind: "transport"}
	}
	defer res.Body.Close()
	if referenceBudgetFrom(ctx) != nil && (res.StatusCode < 200 || res.StatusCode >= 300) {
		return res, nil, &Error{Kind: strings.ToLower(method) + " " + routeKind(path), Status: res.StatusCode}
	}
	data, err := readResponse(ctx, res.Body, 16<<20)
	if err != nil {
		if referenceBudgetFrom(ctx) != nil {
			return res, nil, err
		}
		return res, nil, &Error{Kind: "response", Status: res.StatusCode}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return res, data, &Error{Kind: strings.ToLower(method) + " " + routeKind(path), Status: res.StatusCode}
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return res, data, &Error{Kind: "decode " + routeKind(path), Status: res.StatusCode}
	}
	return res, data, nil
}

// routeKind is a coarse, data-free label for an API path.
func routeKind(path string) string {
	parts := strings.Split(strings.SplitN(path, "?", 2)[0], "/")
	if len(parts) > 4 {
		return parts[4]
	}
	return "api"
}

func repoPath(fullName string) (string, error) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("invalid repository %q", fullName)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

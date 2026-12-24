package github

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var ErrImplementationConflict = errors.New("implementation branch or draft conflicts with this delivery")
var implementationBranch = regexp.MustCompile(`^pairwithme/issue-[1-9][0-9]*-[a-f0-9]{32}$`)

// FileChange is an already authorized regular-file path to publish.
type FileChange struct {
	Path    string
	Content []byte
	Mode    string
	Delete  bool
}

type ImplementationPR struct {
	Number  int64
	HTMLURL string `json:"html_url"`
	Body    string
	User    struct{ ID int64 }
	Head    struct {
		Ref, SHA string
		Repo     struct{ ID int64 }
	}
}

func ProtectImplementationPath(p string) bool {
	p = strings.ToLower(p)
	return !ImplementationPath(p) || p == ".github/workflows" || strings.HasPrefix(p, ".github/workflows/")
}

func (c *Client) implementationWrite(ctx context.Context, inst int64, method, path string, in, out any) (*http.Response, []byte, error) {
	c.readMu.Lock()
	if c.publicationTokens == nil {
		a := c.apps
		c.publicationTokens = &appTokens{
			appID: a.appID, repositoryID: a.repositoryID, publication: true,
			key: a.key, http: a.http, base: a.base, now: a.now,
			cache: make(map[int64]cachedInstallationToken), inflight: make(map[int64]chan struct{}),
		}
	}
	tokens := c.publicationTokens
	c.readMu.Unlock()
	token, err := tokens.Token(ctx, inst)
	if err != nil {
		return nil, nil, err
	}
	return c.requestWithBearer(ctx, token, method, path, "", in, out)
}

// StageImplementation creates Git objects, but doesn't create or update refs.
// Its returned commit must be checkpointed in an authenticated App comment
// before it becomes reachable from a branch.
func (c *Client) StageImplementation(ctx context.Context, inst int64, repo string, base ImplementationBase, message string, changes []FileChange) (string, error) {
	if !commitID.MatchString(base.SHA) || !commitID.MatchString(base.Tree) || len(changes) == 0 {
		return "", ErrImplementationSource
	}
	seen := make(map[string]bool, len(changes))
	for _, f := range changes {
		if ProtectImplementationPath(f.Path) || seen[f.Path] || (f.Mode != "100644" && f.Mode != "100755") {
			return "", ErrImplementationSource
		}
		seen[f.Path] = true
	}
	p, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	entries := make([]map[string]any, 0, len(changes))
	for _, f := range changes {
		entry := map[string]any{"path": f.Path, "mode": f.Mode, "type": "blob", "sha": nil}
		if !f.Delete {
			var blob struct{ SHA string }
			in := map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(f.Content)}
			if _, _, err := c.implementationWrite(ctx, inst, http.MethodPost, p+"/git/blobs", in, &blob); err != nil {
				return "", err
			}
			if !commitID.MatchString(blob.SHA) {
				return "", ErrImplementationSource
			}
			entry["sha"] = blob.SHA
		}
		entries = append(entries, entry)
	}
	var tree, commit struct{ SHA string }
	if _, _, err := c.implementationWrite(ctx, inst, http.MethodPost, p+"/git/trees", map[string]any{"base_tree": base.Tree, "tree": entries}, &tree); err != nil {
		return "", err
	}
	if !commitID.MatchString(tree.SHA) || tree.SHA == base.Tree {
		return "", ErrImplementationSource
	}
	if _, _, err := c.implementationWrite(ctx, inst, http.MethodPost, p+"/git/commits", map[string]any{"message": message, "tree": tree.SHA, "parents": []string{base.SHA}}, &commit); err != nil {
		return "", err
	}
	if !commitID.MatchString(commit.SHA) {
		return "", ErrImplementationSource
	}
	return commit.SHA, nil
}

func (c *Client) ImplementationRef(ctx context.Context, inst int64, repo, branch string) (string, error) {
	if !implementationBranch.MatchString(branch) {
		return "", ErrImplementationConflict
	}
	p, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	var out struct {
		Ref    string
		Object struct{ SHA, Type string }
	}
	res, _, err := c.implementationWrite(ctx, inst, http.MethodGet, p+"/git/ref/heads/"+branch, nil, &out)
	if res != nil && res.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if out.Ref != "refs/heads/"+branch || out.Object.Type != "commit" || !commitID.MatchString(out.Object.SHA) {
		return "", ErrImplementationConflict
	}
	return out.Object.SHA, nil
}

// CreateImplementationRef is create-only; it never moves another attempt's or
// a maintainer's ref. On a concurrent create, reconcile the winning checkpoint.
func (c *Client) CreateImplementationRef(ctx context.Context, inst int64, repo, branch, sha string) error {
	if !implementationBranch.MatchString(branch) || !commitID.MatchString(sha) {
		return ErrImplementationConflict
	}
	p, err := repoPath(repo)
	if err != nil {
		return err
	}
	res, _, err := c.implementationWrite(ctx, inst, http.MethodPost, p+"/git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": sha}, nil)
	if res != nil && (res.StatusCode == http.StatusUnprocessableEntity || res.StatusCode == http.StatusConflict) {
		return ErrImplementationConflict
	}
	return err
}

// ImplementationPRs searches all states: a maintainer closing a draft must
// not cause the worker to replace it on redelivery.
func (c *Client) ImplementationPRs(ctx context.Context, inst int64, repo, branch string) ([]ImplementationPR, error) {
	if !implementationBranch.MatchString(branch) {
		return nil, ErrImplementationConflict
	}
	p, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	owner, _, _ := strings.Cut(repo, "/")
	var out []ImplementationPR
	_, _, err = c.implementationWrite(ctx, inst, http.MethodGet, p+"/pulls?state=all&per_page=2&head="+url.QueryEscape(owner+":"+branch), nil, &out)
	if err == nil && out == nil {
		return nil, &Error{Kind: "invalid draft lookup"}
	}
	return out, err
}

func (c *Client) CreateImplementationPR(ctx context.Context, inst int64, repo, branch, base, title, body string) (ImplementationPR, error) {
	var out ImplementationPR
	if !implementationBranch.MatchString(branch) || base == "" || len(body) > MaxCommentBytes {
		return out, ErrImplementationConflict
	}
	p, err := repoPath(repo)
	if err != nil {
		return out, err
	}
	in := map[string]any{"head": branch, "base": base, "title": title, "body": body, "draft": true}
	res, _, err := c.implementationWrite(ctx, inst, http.MethodPost, p+"/pulls", in, &out)
	if res != nil && (res.StatusCode == http.StatusUnprocessableEntity || res.StatusCode == http.StatusConflict) {
		return out, ErrImplementationConflict
	}
	return out, err
}

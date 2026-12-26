package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

var ErrImplementationSource = errors.New("unsupported or oversized repository source")
var userLogin = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

// ImplementationBase is the exact parent of the commit the worker will publish.
type ImplementationBase struct {
	Branch string `json:"branch"`
	SHA    string `json:"sha"`
	Tree   string `json:"tree"`
}

type TreeFile struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

type ImplementationArchive struct {
	Data    []byte
	Files   map[string]TreeFile // only paths included in intake, with original Git blob IDs
	Omitted int
}

func (c *Client) sourceRequest(ctx context.Context, inst int64, method, path string, in, out any) (*http.Response, []byte, error) {
	token, err := c.referenceTokens(readScope{c.apps.repositoryID, "contents"}).Token(ctx, inst)
	if err != nil {
		return nil, nil, err
	}
	return c.requestWithBearer(ctx, token, method, path, "", in, out)
}

func (c *Client) implementationRepository(ctx context.Context, inst, id int64, repo string) (path, branch string, err error) {
	if id != c.apps.repositoryID || !ValidReferenceRepository(repo) {
		return "", "", ErrReferenceDenied
	}
	path, _ = repoPath(repo)
	var out struct {
		ID            int64
		DefaultBranch string `json:"default_branch"`
	}
	if _, _, err = c.sourceRequest(ctx, inst, http.MethodGet, path, nil, &out); err != nil {
		return "", "", err
	}
	if out.ID != id {
		return "", "", ErrReferenceDenied
	}
	return path, out.DefaultBranch, nil
}

// CanImplement authorizes the actual GitHub sender, not a login asserted in a
// comment. The canonical permission includes maintain and custom write roles.
func (c *Client) CanImplement(ctx context.Context, inst, id int64, repo, login string, senderID int64) (bool, error) {
	if !userLogin.MatchString(login) || senderID <= 0 {
		return false, nil
	}
	p, _, err := c.implementationRepository(ctx, inst, id, repo)
	if err != nil {
		return false, err
	}
	var out struct {
		Permission string
		User       struct{ ID int64 }
	}
	res, _, err := c.sourceRequest(ctx, inst, http.MethodGet, p+"/collaborators/"+url.PathEscape(login)+"/permission", nil, &out)
	if res != nil && res.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return out.User.ID == senderID && (out.Permission == "admin" || out.Permission == "maintain" || out.Permission == "write"), err
}

func (c *Client) ImplementationBase(ctx context.Context, inst, id int64, repo string) (ImplementationBase, error) {
	var base ImplementationBase
	p, branch, err := c.implementationRepository(ctx, inst, id, repo)
	if err != nil {
		return base, err
	}
	if !ImplementationPath(branch) {
		return base, ErrImplementationSource
	}
	var ref struct {
		Ref    string
		Object struct{ SHA, Type string }
	}
	escapedBranch := strings.Split(branch, "/")
	for i := range escapedBranch {
		escapedBranch[i] = url.PathEscape(escapedBranch[i])
	}
	if _, _, err := c.sourceRequest(ctx, inst, http.MethodGet, p+"/git/ref/heads/"+strings.Join(escapedBranch, "/"), nil, &ref); err != nil {
		return base, err
	}
	if ref.Ref != "refs/heads/"+branch || ref.Object.Type != "commit" || !commitID.MatchString(ref.Object.SHA) {
		return base, ErrImplementationSource
	}
	var commit struct {
		SHA  string
		Tree struct{ SHA string }
	}
	if _, _, err := c.sourceRequest(ctx, inst, http.MethodGet, p+"/git/commits/"+ref.Object.SHA, nil, &commit); err != nil {
		return base, err
	}
	if commit.SHA != ref.Object.SHA || !commitID.MatchString(commit.Tree.SHA) {
		return base, ErrImplementationSource
	}
	return ImplementationBase{branch, commit.SHA, commit.Tree.SHA}, nil
}

func (c *Client) ImplementationTree(ctx context.Context, inst int64, repo, sha string) ([]TreeFile, error) {
	if !commitID.MatchString(sha) {
		return nil, ErrImplementationSource
	}
	p, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	return c.implementationTree(ctx, inst, p, sha)
}

func (c *Client) implementationTree(ctx context.Context, inst int64, p, sha string) ([]TreeFile, error) {
	var out struct {
		SHA       string
		Tree      []TreeFile
		Truncated bool
	}
	if _, _, err := c.sourceRequest(ctx, inst, http.MethodGet, p+"/git/trees/"+sha+"?recursive=1", nil, &out); err != nil {
		return nil, err
	}
	if out.Truncated || out.SHA != sha || out.Tree == nil || len(out.Tree) > 100000 {
		return nil, ErrImplementationSource
	}
	return out.Tree, nil
}

func (c *Client) ImplementationArchive(ctx context.Context, inst int64, repo, sha string) (ImplementationArchive, error) {
	if !commitID.MatchString(sha) {
		return ImplementationArchive{}, ErrImplementationSource
	}
	p, err := repoPath(repo)
	if err != nil {
		return ImplementationArchive{}, err
	}
	return c.implementationArchive(ctx, inst, p, sha)
}

func (c *Client) implementationArchive(ctx context.Context, inst int64, p, sha string) (ImplementationArchive, error) {
	res, _, err := c.sourceRequest(ctx, inst, http.MethodGet, p+"/tarball/"+sha, nil, nil)
	if res == nil || res.StatusCode != http.StatusFound {
		if err != nil {
			return ImplementationArchive{}, err
		}
		return ImplementationArchive{}, ErrImplementationSource
	}
	loc, err := url.Parse(res.Header.Get("Location"))
	api, _ := url.Parse(c.base)
	if err != nil || !archiveHostAllowed(api, loc) {
		return ImplementationArchive{}, ErrImplementationSource
	}
	// The redirect is signed by GitHub. Never forward the installation token
	// or accept a second redirect, even to another HTTPS host.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
	if err != nil {
		return ImplementationArchive{}, ErrImplementationSource
	}
	req.Header.Set("User-Agent", "pairwithme")
	req.Header.Set("Accept-Encoding", "identity")
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err = client.Do(req)
	if err != nil {
		return ImplementationArchive{}, &Error{Kind: "archive download"}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ImplementationArchive{}, &Error{Kind: "archive download", Status: res.StatusCode}
	}
	return repackImplementationArchive(res.Body)
}

func archiveHostAllowed(api, loc *url.URL) bool {
	return loc != nil && loc.Scheme == "https" && loc.User == nil && loc.Fragment == "" &&
		(strings.EqualFold(loc.Host, api.Host) || (strings.EqualFold(api.Host, "api.github.com") && strings.EqualFold(loc.Host, "codeload.github.com")))
}

// ImplementationPath is used at both intake and publication boundaries.
func ImplementationPath(p string) bool {
	if p == "" || len(p) > 4096 || strings.ContainsAny(p, "\\:") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\uFFFD' {
			return false
		}
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

const (
	implementationSourceBytes = 128 << 20
	implementationFileBytes   = 4 << 20
	implementationFiles       = 20000
)

func repackImplementationArchive(r io.Reader) (ImplementationArchive, error) {
	bad := func() (ImplementationArchive, error) { return ImplementationArchive{}, ErrImplementationSource }
	compressed := &io.LimitedReader{R: r, N: sandbox.MaxArchiveBytes + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return bad()
	}
	defer gz.Close()
	expanded := &io.LimitedReader{R: gz, N: sandbox.MaxArchiveBytes + 1}
	tr := tar.NewReader(expanded)
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	tw := tar.NewWriter(zw)
	out := ImplementationArchive{Files: make(map[string]TreeFile)}
	var root string
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return bad()
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		prefix, p, slash := strings.Cut(h.Name, "/")
		if !ImplementationPath(prefix) || (root != "" && root != prefix) {
			return bad()
		}
		root = prefix
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if !slash || !ImplementationPath(p) || h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > implementationFileBytes || len(out.Files) >= implementationFiles || total+h.Size > implementationSourceBytes {
			out.Omitted++
			continue
		}
		if _, exists := out.Files[p]; exists {
			return bad()
		}
		mode, tarMode := "100644", int64(0o644)
		if h.Mode&0o111 != 0 {
			mode, tarMode = "100755", 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeReg, Mode: tarMode, Size: h.Size, Format: tar.FormatPAX}); err != nil {
			return bad()
		}
		hash := sha1.New() // Git object ID, not an integrity or authorization check.
		fmt.Fprintf(hash, "blob %d\x00", h.Size)
		if _, err := io.CopyN(io.MultiWriter(tw, hash), tr, h.Size); err != nil {
			return bad()
		}
		out.Files[p] = TreeFile{Path: p, Mode: mode, Type: "blob", SHA: fmt.Sprintf("%x", hash.Sum(nil))}
		total += h.Size
	}
	if _, err := io.Copy(io.Discard, expanded); err != nil || expanded.N == 0 || compressed.N == 0 || root == "" || (len(out.Files) == 0 && out.Omitted > 0) {
		return bad()
	}
	if tw.Close() != nil || zw.Close() != nil || buf.Len() > sandbox.MaxArchiveBytes {
		return bad()
	}
	out.Data = buf.Bytes()
	return out, nil
}

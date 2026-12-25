package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

var (
	ErrReferenceBudget = errors.New("reference request or byte budget exhausted")
	ErrReferenceSize   = errors.New("reference response exceeds the size limit")
	ErrReferenceDenied = errors.New("reference repository does not match its authorized ID")
	ErrReferenceFile   = errors.New("unsupported or unavailable reference file")
)

// ReferenceBudget is shared by sequential reads in one resolution run. The
// byte budget measures response bodies as read by the worker, after HTTP
// decompression, and includes successful installation-token responses.
type ReferenceBudget struct {
	requests, bytes, perResponse int
}

type referenceBudgetKey struct{}

func WithReferenceBudget(ctx context.Context, requests, bytes, perResponse int) context.Context {
	return context.WithValue(ctx, referenceBudgetKey{}, &ReferenceBudget{requests, bytes, perResponse})
}

func referenceBudgetFrom(ctx context.Context) *ReferenceBudget {
	b, _ := ctx.Value(referenceBudgetKey{}).(*ReferenceBudget)
	return b
}

func chargeReferenceRequest(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b := referenceBudgetFrom(ctx); b != nil {
		if b.requests <= 0 || b.bytes <= 0 {
			return ErrReferenceBudget
		}
		b.requests--
	}
	return nil
}

func readResponse(ctx context.Context, r io.Reader, defaultLimit int) ([]byte, error) {
	b := referenceBudgetFrom(ctx)
	if b == nil {
		return io.ReadAll(io.LimitReader(r, int64(defaultLimit)))
	}
	limit := min(defaultLimit, b.perResponse, b.bytes)
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)))
	b.bytes -= len(data)
	if err != nil {
		return nil, err
	}
	// Conservatively reject a response that exactly fills the limit: proving
	// EOF would require reading beyond it.
	if len(data) == limit {
		if b.bytes == 0 {
			return nil, ErrReferenceBudget
		}
		return nil, ErrReferenceSize
	}
	return data, nil
}

var (
	ownerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repoName  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	commitID  = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)
)

func ValidReferenceRepository(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && ownerName.MatchString(owner) && repoName.MatchString(name) && name != "." && name != ".."
}

type readScope struct {
	repositoryID int64
	permission   string
}

func (c *Client) referenceTokens(scope readScope) *appTokens {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.readTokens == nil {
		c.readTokens = make(map[readScope]*appTokens)
	}
	if c.readTokens[scope] == nil {
		a := c.apps
		c.readTokens[scope] = &appTokens{
			appID: a.appID, repositoryID: scope.repositoryID, readPermission: scope.permission,
			key: a.key, http: a.http, base: a.base, now: a.now,
			cache: make(map[int64]cachedInstallationToken), inflight: make(map[int64]chan struct{}),
		}
	}
	return c.readTokens[scope]
}

// ReferenceReader is a per-run, read-only API view. Its caller supplies a
// repository ID from the authorized event or operator policy, never a URL.
type ReferenceReader struct {
	client    *Client
	inst      int64
	id        int64
	path      string
	crossRepo bool
	// Verify the name against the authorized ID before reading data. Do not
	// rely on a token-scoped read failing: GitHub also exposes public data.
	verified bool
}

func (c *Client) ReferenceReader(inst, repositoryID int64, repo string, crossRepo bool) (*ReferenceReader, error) {
	if !ValidReferenceRepository(repo) || repositoryID <= 0 || inst <= 0 || (!crossRepo && repositoryID != c.apps.repositoryID) {
		return nil, ErrReferenceDenied
	}
	p, _ := repoPath(repo)
	return &ReferenceReader{client: c, inst: inst, id: repositoryID, path: p, crossRepo: crossRepo}, nil
}

func (r *ReferenceReader) get(ctx context.Context, permission, suffix string, out any) error {
	if referenceBudgetFrom(ctx) == nil {
		return ErrReferenceBudget
	}
	token, err := r.verifiedToken(ctx, permission)
	if err != nil {
		return err
	}
	_, _, err = r.client.requestWithBearer(ctx, token, http.MethodGet, r.path+suffix, "", nil, out)
	return err
}

func (r *ReferenceReader) verifiedToken(ctx context.Context, permission string) (string, error) {
	token, err := r.client.referenceTokens(readScope{r.id, permission}).Token(ctx, r.inst)
	if err != nil {
		return "", err
	}
	if !r.verified {
		var metadata struct{ ID int64 }
		if _, _, err := r.client.requestWithBearer(ctx, token, http.MethodGet, r.path, "", nil, &metadata); err != nil {
			return "", err
		}
		if metadata.ID != r.id {
			return "", ErrReferenceDenied
		}
		r.verified = true
	}
	return token, nil
}

func (r *ReferenceReader) Conversation(ctx context.Context, number int64, pull bool) (Issue, error) {
	var out Issue
	prefix, permission := "/issues/", "issues"
	if pull {
		prefix, permission = "/pulls/", "pull_requests"
	}
	err := r.get(ctx, permission, prefix+strconv.FormatInt(number, 10), &out)
	return out, err
}

func (r *ReferenceReader) Discussion(ctx context.Context, number int64, pull bool, count, limit int) ([]Comment, error) {
	if count <= 0 || limit <= 0 {
		return nil, nil
	}
	permission := "issues"
	if pull {
		permission = "pull_requests"
	}
	page := 1 + (count-1)/limit
	readPage := func(page int) ([]Comment, error) {
		var out []Comment
		err := r.get(ctx, permission, fmt.Sprintf("/issues/%d/comments?per_page=%d&page=%d", number, limit, page), &out)
		return out, err
	}
	out, err := readPage(page)
	if err != nil {
		return nil, err
	}
	if len(out) < limit && page > 1 {
		previous, err := readPage(page - 1)
		if err != nil {
			return out, err
		}
		out = append(previous, out...)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

type PullFile struct {
	Filename string `json:"filename"`
	Status   string `json:"status"`
	Patch    string `json:"patch"`
}

func (r *ReferenceReader) PullFiles(ctx context.Context, number int64, limit int) ([]PullFile, bool, error) {
	var out []PullFile
	err := r.get(ctx, "pull_requests", fmt.Sprintf("/pulls/%d/files?per_page=%d&page=1", number, limit+1), &out)
	if err != nil {
		return nil, false, err
	}
	return out[:min(len(out), limit)], len(out) > limit, nil
}

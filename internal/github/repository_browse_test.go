package github

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jbrisbin/pairwithme/internal/repository"
)

func TestRepositoryBrowsePinsDefaultAndReadsOnlyItsHistory(t *testing.T) {
	head, old, root, dir, blob := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("e", 40)
	const path = "docs/a & b.md"
	const text = "first line\nsecond line\n"
	var headLookups, blobReads, requests atomic.Int32
	var apiNotFound atomic.Bool
	var repoID atomic.Int64
	repoID.Store(23)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer contents-read" {
			t.Error("expected a Contents: Read GET")
		}
		encode := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		switch r.URL.Path {
		case "/repos/acme/app":
			encode(map[string]int64{"id": repoID.Load()})
		case "/repos/acme/app/commits":
			q := r.URL.Query()
			if q.Get("sha") == "" {
				headLookups.Add(1)
				if q.Get("per_page") != "1" || len(q) != 1 {
					t.Errorf("wrong default branch request: %s", r.URL)
				}
				encode([]map[string]string{{"sha": head}})
				return
			}
			if q.Get("sha") != head || q.Get("path") != path || q.Get("page") != "2" || q.Get("per_page") != "10" {
				t.Errorf("wrong history request: %s", r.URL)
			}
			commits := make([]map[string]any, 10)
			for i := range commits {
				commits[i] = map[string]any{"sha": old, "commit": map[string]string{"message": "Publish the guide"}}
			}
			encode(commits)
		case "/repos/acme/app/git/commits/" + head, "/repos/acme/app/git/commits/" + old:
			encode(map[string]any{"sha": r.URL.Path[len(r.URL.Path)-40:], "tree": map[string]string{"sha": root}})
		case "/repos/acme/app/git/trees/" + root:
			if r.URL.RawQuery == "recursive=1" {
				tree := []referenceTreeEntry{
					{Path: path, Type: "blob", Mode: "100644", SHA: blob},
					{Path: "0-symlink.md", Type: "blob", Mode: "120000", SHA: blob},
					{Path: "../bad.md", Type: "blob", Mode: "100644", SHA: blob},
				}
				for i := range 20 {
					tree = append(tree, referenceTreeEntry{Path: fmt.Sprintf("docs/md/%02d.go", i), Type: "blob", Mode: "100644", SHA: blob})
				}
				encode(map[string]any{"tree": tree, "truncated": true})
				return
			}
			encode(map[string]any{"tree": []referenceTreeEntry{{Path: "docs", Type: "tree", Mode: "040000", SHA: dir}, {Path: "link", Type: "blob", Mode: "120000", SHA: blob}, {Path: "vendor", Type: "commit", Mode: "160000", SHA: old}}})
		case "/repos/acme/app/git/trees/" + dir:
			if apiNotFound.Load() {
				http.NotFound(w, r)
				return
			}
			encode(map[string]any{"tree": []referenceTreeEntry{{Path: "a & b.md", Type: "blob", Mode: "100644", SHA: blob, Size: int64(len(text))}}})
		case "/repos/acme/app/git/blobs/" + blob:
			blobReads.Add(1)
			encode(map[string]any{"encoding": "base64", "size": len(text), "content": base64.StdEncoding.EncodeToString([]byte(text))})
		default:
			t.Errorf("unexpected GitHub route: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewWithToken(srv.URL, 7, "write-token")
	c.apps.repositoryID = 23
	c.readTokens = map[readScope]*appTokens{{23, "contents"}: {
		now: time.Now, cache: map[int64]cachedInstallationToken{7: {token: "contents-read", expiry: time.Now().Add(time.Hour)}},
	}}
	if _, err := c.RepositoryBrowser(7, 42, "acme/other"); !errors.Is(err, ErrReferenceDenied) {
		t.Fatalf("cross-repository bind: %v", err)
	}
	b, err := c.RepositoryBrowser(7, 23, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(req repository.Request) *repository.Snapshot {
		t.Helper()
		got, err := b.Lookup(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, err := b.Lookup(t.Context(), repository.Request{Action: "read", Path: path, Commit: old}); !errors.Is(err, ErrBrowseCommit) || requests.Load() != 0 {
		t.Fatalf("arbitrary SHA reached API: %v", err)
	}
	rootList := lookup(repository.Request{Action: "list"})
	if rootList.Revision != head || len(rootList.Entries) != 1 || rootList.Entries[0].Name != "docs" || !rootList.Partial {
		t.Fatalf("wrong root listing: %+v", rootList)
	}
	found := lookup(repository.Request{Action: "find", Keyword: "MD"})
	if found.Revision != head || len(found.Paths) != 20 || found.Paths[0] != path || found.Paths[1] != "docs/md/00.go" || found.NextPage != 2 || !found.Partial || blobReads.Load() != 0 {
		t.Fatalf("wrong first path search page: %+v", found)
	}
	if got := lookup(repository.Request{Action: "find", Keyword: "md", Page: 2}); len(got.Paths) != 1 || got.Paths[0] != "docs/md/19.go" || !got.Partial || got.NextPage != 0 {
		t.Fatalf("wrong second path search page: %+v", got)
	}
	if got := lookup(repository.Request{Action: "find", Keyword: "skills"}); len(got.Paths) != 0 || !got.Partial || got.Revision != head {
		t.Fatalf("wrong empty truncated search: %+v", got)
	}
	if got := lookup(repository.Request{Action: "read", Path: found.Paths[0], StartLine: 2}); got.Text != "second line\n" || got.Revision != head || got.StartLine != 2 {
		t.Fatalf("wrong current file: %+v", got)
	}
	if got := lookup(repository.Request{Action: "history", Path: path, Page: 2}); len(got.Commits) != 10 || !got.Partial || got.NextPage != 3 || got.Commits[0].SHA != old {
		t.Fatalf("wrong history: %+v", got)
	}
	if got := lookup(repository.Request{Action: "read", Path: path, Commit: old}); got.Revision != old || got.Text != text || headLookups.Load() != 1 {
		t.Fatalf("wrong historical file or pin: %+v", got)
	}
	for _, tt := range []struct {
		action, path, outcome, directory, entry string
	}{
		{"read", "docs/guessed.md", repository.PathNotFound, "docs", "a & b.md"},
		{"read", "docs/guessed/deep.md", repository.PathNotFound, "docs", "a & b.md"},
		{"list", "guessed/deep", repository.PathNotFound, "", "docs"},
		{"read", "link", repository.NotAFile, "", "docs"},
		{"read", "vendor", repository.NotAFile, "", "docs"},
		{"read", "vendor/file", repository.NotADirectory, "", "docs"},
	} {
		got := lookup(repository.Request{Action: tt.action, Path: tt.path})
		if got.Outcome != tt.outcome || got.Path != tt.path || got.Directory == nil || *got.Directory != tt.directory || got.Revision != head || len(got.Entries) != 1 || got.Entries[0].Name != tt.entry {
			t.Fatalf("bad navigation result for %s: %+v", tt.path, got)
		}
	}
	if blobReads.Load() != 2 {
		t.Fatal("missing or unsupported entry caused a blob request")
	}
	apiNotFound.Store(true)
	got, err := b.Lookup(t.Context(), repository.Request{Action: "read", Path: path})
	var apiErr *Error
	if got != nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("GitHub 404 should remain an API error: %+v %v", got, err)
	}
	b.budget.requests = 0
	if _, err := b.Lookup(t.Context(), repository.Request{Action: "list"}); !errors.Is(err, ErrReferenceBudget) {
		t.Fatalf("budget not enforced: %v", err)
	}
	repoID.Store(42)
	wrong, err := c.RepositoryBrowser(7, 23, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Lookup(t.Context(), repository.Request{Action: "list"}); !errors.Is(err, ErrReferenceDenied) || headLookups.Load() != 1 {
		t.Fatalf("mismatched repository was browsed: %v", err)
	}
}

func TestBrowseExcerptLimits(t *testing.T) {
	got, next, partial := browseExcerpt(strings.Repeat("line\n", 121), 1)
	if strings.Count(got, "\n") != 120 || next != 121 || !partial {
		t.Fatalf("line limit: next=%d partial=%v", next, partial)
	}
	got, next, partial = browseExcerpt(strings.Repeat("é", 8000)+"\ntail", 1)
	if len(got) > 12<<10 || !utf8.ValidString(got) || next != 2 || !partial {
		t.Fatalf("byte limit: size=%d next=%d partial=%v", len(got), next, partial)
	}
}

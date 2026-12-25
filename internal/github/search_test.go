package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSearchRepository(t *testing.T) {
	var searched, metadataID atomic.Int64
	metadataID.Store(23)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer read-only" || r.Method != http.MethodGet {
			t.Errorf("unexpected authorization or method")
		}
		switch r.URL.Path {
		case "/repos/acme/app":
			_ = json.NewEncoder(w).Encode(map[string]int64{"id": metadataID.Load()})
		case "/search/issues":
			searched.Add(1)
			base := "http://" + r.Host
			if q := r.URL.Query(); q.Get("q") != "repo:acme/app in:title,body,comments webhook retry" || q.Get("per_page") != "6" || r.Header.Get("Accept") != "application/vnd.github.text-match+json" {
				t.Errorf("unexpected search request: %s", r.URL)
			}
			repo := base + "/repos/acme/app"
			issue := func(number int, repository string) map[string]any {
				return map[string]any{"number": number, "repository_url": repository, "title": "Webhook retry", "body": strings.Repeat("é", 800), "state": "closed", "html_url": "https://github.com/acme/app/issues/1"}
			}
			pr := issue(2, repo)
			pr["pull_request"] = map[string]string{"merged_at": "2026-02-01T00:00:00Z"}
			pr["text_matches"] = []map[string]string{{"fragment": "retry deadline"}}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 4, "incomplete_results": true, "items": []any{issue(99, repo), issue(3, base+"/repos/other/app"), issue(1, repo), pr}})
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewWithToken(srv.URL, 7, "write-token")
	c.apps.repositoryID = 23
	c.readTokens = map[readScope]*appTokens{{23, readRepositorySearch}: {
		now: time.Now, cache: map[int64]cachedInstallationToken{7: {token: "read-only", expiry: time.Now().Add(time.Hour)}},
	}}
	for _, query := range []string{"repo:other/app", `\"webhook\"`, "--", strings.Repeat("a", 201)} {
		if _, _, err := c.SearchRepository(t.Context(), 7, 23, "acme/app", 99, query); !errors.Is(err, ErrSearchQuery) {
			t.Fatalf("invalid query %q: %v", query, err)
		}
	}
	hits, partial, err := c.SearchRepository(t.Context(), 7, 23, "acme/app", 99, "Webhook-retry")
	if err != nil || !partial || len(hits) != 2 || searched.Load() != 1 {
		t.Fatalf("search returned %d hits, partial=%v, calls=%d, err=%v", len(hits), partial, searched.Load(), err)
	}
	if hits[0].Number != 1 || hits[0].Kind != "issue" || len(hits[0].Excerpt) > 1200 || hits[0].URL == "" ||
		hits[1].Number != 2 || hits[1].Kind != "pull_request" || hits[1].State != "merged" || len(hits[1].Matches) != 1 {
		t.Fatal("incorrect or unbounded search hits")
	}
	metadataID.Store(88)
	if _, _, err := c.SearchRepository(t.Context(), 7, 23, "acme/app", 99, "Webhook retry"); !errors.Is(err, ErrReferenceDenied) || searched.Load() != 1 {
		t.Fatalf("mismatched repository was searched: calls=%d, err=%v", searched.Load(), err)
	}
}

func TestSearchPullFilesStaysInAuthorizedRepository(t *testing.T) {
	var readFiles, metadataID atomic.Int64
	metadataID.Store(23)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pulls-read" || r.Method != http.MethodGet {
			t.Error("unexpected authorization or method")
		}
		switch r.URL.Path {
		case "/repos/acme/app":
			_ = json.NewEncoder(w).Encode(map[string]int64{"id": metadataID.Load()})
		case "/repos/acme/app/pulls/12/files":
			readFiles.Add(1)
			if r.URL.Query().Get("per_page") != "17" || r.URL.Query().Get("page") != "1" {
				t.Errorf("unexpected pagination: %s", r.URL)
			}
			files := []PullFile{{Filename: "reactions.go", Patch: "+react(ReactionRocket)"}, {Filename: "binary.png"}}
			for len(files) <= searchPullFileLimit {
				files = append(files, PullFile{Filename: "large.go", Patch: strings.Repeat("é", 3000)})
			}
			_ = json.NewEncoder(w).Encode(files)
		default:
			t.Errorf("unexpected API path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewWithToken(srv.URL, 7, "write-token")
	c.apps.repositoryID = 23
	c.readTokens = map[readScope]*appTokens{{23, "pull_requests"}: {
		now: time.Now, cache: map[int64]cachedInstallationToken{7: {token: "pulls-read", expiry: time.Now().Add(time.Hour)}},
	}}
	files, partial, err := c.SearchPullFiles(t.Context(), 7, 23, "acme/app", 12)
	if err != nil || !partial || len(files) != searchPullFileLimit || files[0].Patch != "+react(ReactionRocket)" || files[1].Patch != "" {
		t.Fatalf("unexpected PR diff: files=%d partial=%v err=%v", len(files), partial, err)
	}
	total := 0
	for _, f := range files {
		total += len(f.Patch)
		if !utf8.ValidString(f.Patch) {
			t.Fatal("patch clipping broke UTF-8")
		}
	}
	if total > searchPullPatchBytes {
		t.Fatalf("patch budget exceeded: %d", total)
	}
	metadataID.Store(99)
	if _, _, err := c.SearchPullFiles(t.Context(), 7, 23, "acme/app", 12); !errors.Is(err, ErrReferenceDenied) || readFiles.Load() != 1 {
		t.Fatalf("read PR from a mismatched repository: %v", err)
	}
}

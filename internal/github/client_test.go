package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDropInstallationToken(t *testing.T) {
	other := cachedInstallationToken{token: "other", expiry: time.Now().Add(time.Hour)}
	c := &Client{apps: &appTokens{cache: map[int64]cachedInstallationToken{
		1: {token: "selected", expiry: other.expiry},
		2: other,
	}}}
	for range 2 {
		c.DropInstallationToken(1)
		if got, ok := c.apps.cache[2]; len(c.apps.cache) != 1 || !ok || got != other {
			t.Fatal("eviction did not leave exactly the other installation's token")
		}
	}
}

// NewWithToken seeds the normal installation token cache for HTTP tests.
func NewWithToken(base string, installationID int64, token string) *Client {
	return &Client{
		base: strings.TrimRight(base, "/"),
		http: &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		apps: &appTokens{now: time.Now, cache: map[int64]cachedInstallationToken{
			installationID: {token: token, expiry: time.Now().Add(time.Hour)},
		}},
	}
}

func TestOpenRequiresAppCredentials(t *testing.T) {
	for _, id := range []int64{0, -1} {
		if _, err := Open(context.Background(), Config{AppID: id, PrivateKeyFile: "nonexistent.pem"}, "", 123); err == nil || !strings.Contains(err.Error(), "--github.app-id") {
			t.Fatalf("App ID %d: %v", id, err)
		}
	}
	if _, err := Open(context.Background(), Config{AppID: 123}, "", 123); err == nil || !strings.Contains(err.Error(), "--github.private-key-file") || !strings.Contains(err.Error(), "--github.private-key-secret") {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := Open(context.Background(), Config{AppID: 123, PrivateKeyFile: "a.pem", PrivateKeySecret: "projects/p/secrets/s/versions/latest"}, "", 123); err == nil || !strings.Contains(err.Error(), "choose exactly one") {
		t.Fatalf("both keys: %v", err)
	}
}

func TestIssueCommentsAndCreateComment(t *testing.T) {
	var createdBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			t.Fatalf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42,
				"title":  "Bug report",
				"body":   "Steps to reproduce",
				"state":  "open",
				"user":   map[string]string{"login": "alice"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/42/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "body": "first", "user": map[string]string{"login": "bob", "type": "User"}, "performed_via_github_app": nil, "created_at": "2026-01-01T00:00:00Z"},
				{"id": 2, "body": "second", "user": map[string]string{"login": "spec[bot]", "type": "Bot"}, "performed_via_github_app": map[string]any{"id": 456, "slug": "spec"}, "created_at": "2026-01-01T00:01:00Z"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/issues/42/comments":
			var in map[string]string
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Fatal(err)
			}
			createdBody = in["body"]
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 99, "body": createdBody})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewWithToken(srv.URL, 7, "tok-1")
	issue, err := c.Issue(t.Context(), 7, "acme/app", 42)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if issue.Title != "Bug report" || issue.User.Login != "alice" {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	comments, err := c.Comments(t.Context(), 7, "acme/app", 42, 10)
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(comments) != 2 || comments[1].Body != "second" || comments[0].User.Type != "User" || comments[0].PerformedViaGitHubApp != nil ||
		comments[1].User.Type != "Bot" || comments[1].PerformedViaGitHubApp == nil || comments[1].PerformedViaGitHubApp.ID != 456 {
		t.Fatalf("unexpected comments: %+v", comments)
	}
	id, err := c.CreateComment(t.Context(), 7, "acme/app", 42, "hello")
	if err != nil {
		t.Fatalf("CreateComment: %v", err)
	}
	if id != 99 || createdBody != "hello" {
		t.Fatalf("id=%d body=%q", id, createdBody)
	}
}

func TestRecentCommentsPaginatesAtTail(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/app/issues/42/comments" || r.Header.Get("Authorization") != "Bearer tok" || r.URL.Query().Get("per_page") != "100" {
			t.Errorf("unexpected request: %s", r.URL)
		}
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		var comments []Comment
		switch page {
		case "4":
			comments = []Comment{{ID: 301, HTMLURL: "https://github.com/acme/app/issues/42#issuecomment-301"}, {ID: 302}}
		case "3":
			for id := int64(201); id <= 300; id++ {
				comments = append(comments, Comment{ID: id, HTMLURL: fmt.Sprintf("https://github.com/acme/app/issues/42#issuecomment-%d", id)})
			}
		default:
			t.Errorf("unexpected page %s", page)
		}
		_ = json.NewEncoder(w).Encode(comments)
	}))
	defer srv.Close()
	c := NewWithToken(srv.URL, 7, "tok")
	comments, err := c.RecentComments(t.Context(), 7, "acme/app", 42, 302, 4)
	if err != nil || len(comments) != 4 || comments[0].ID != 299 || comments[2].HTMLURL != "https://github.com/acme/app/issues/42#issuecomment-301" || comments[3].ID != 302 {
		t.Fatalf("unexpected tail: %+v, err=%v", comments, err)
	}
	if !reflect.DeepEqual(pages, []string{"4", "3"}) {
		t.Fatalf("unexpected pages: %v", pages)
	}
}

func TestTruncate(t *testing.T) {
	if got := Truncate("hello", 10); got != "hello" {
		t.Fatalf("unexpected truncate: %q", got)
	}
	long := strings.Repeat("a", 100)
	got := Truncate(long, 40)
	if len(got) > 40 || !strings.HasSuffix(got, "_(truncated)_") {
		t.Fatalf("bad truncation len=%d got=%q", len(got), got)
	}
}

func TestInstallationScope(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		want := map[string]any{"repository_ids": []any{float64(42)}, "permissions": map[string]any{"issues": "write"}}
		if !reflect.DeepEqual(body, want) || r.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect token scope")
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"token": "test", "expires_at": time.Now().Add(time.Hour)})
	}))
	defer srv.Close()
	app := &appTokens{appID: 1, repositoryID: 42, key: key, http: srv.Client(), base: srv.URL, now: time.Now}
	if _, _, err := app.mint(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"http://example.com", "https://user@example.com", "https://example.com?q=1"} {
		if _, err := Open(t.Context(), Config{AppID: 1, BaseURL: base}, "", 42); err == nil || !strings.Contains(err.Error(), "HTTPS") {
			t.Errorf("invalid GitHub URL accepted: %s", base)
		}
	}
}

package github

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/repository"
)

func TestCodeSearchArchiveReusesAuthorizedDefaultPin(t *testing.T) {
	head, advanced, tree := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	archive := archiveFixture(t, tar.Header{Name: "repo-sha/main.go", Mode: 0o644, Typeflag: tar.TypeReg, Size: 1})
	var pins, downloads atomic.Int32
	var mismatch atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/archive" {
			if r.Header.Get("Authorization") != "" {
				t.Error("installation token leaked to archive host")
			}
			downloads.Add(1)
			_, _ = w.Write(archive)
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer contents-read" {
			t.Error("expected a Contents: Read GET")
		}
		encode := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/repos/acme/app":
			encode(map[string]int64{"id": 23})
		case "/repos/acme/app/commits":
			sha := head
			if pins.Add(1) > 1 {
				sha = advanced
			}
			encode([]map[string]string{{"sha": sha}})
		case "/repos/acme/app/git/commits/" + head:
			encode(map[string]any{"sha": head, "tree": map[string]string{"sha": tree}})
		case "/repos/acme/app/git/trees/" + tree:
			blob := "c1b0730e0133447badcfd47fd144e254807b06e1" // Git object ID of "x"
			if mismatch.Load() {
				blob = advanced
			}
			encode(map[string]any{"sha": tree, "tree": []TreeFile{
				{Path: "main.go", Type: "blob", Mode: "100644", SHA: blob},
				{Path: "omitted.md", Type: "blob", Mode: "100644", SHA: advanced},
			}})
		case "/repos/acme/app/tarball/" + head:
			http.Redirect(w, r, "https://"+r.Host+"/archive", http.StatusFound)
		default:
			t.Errorf("unexpected route: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewWithToken(srv.URL, 7, "write-token")
	c.http.Transport = srv.Client().Transport
	c.apps.repositoryID = 23
	c.readTokens = map[readScope]*appTokens{{23, "contents"}: {
		now: time.Now, cache: map[int64]cachedInstallationToken{7: {token: "contents-read", expiry: time.Now().Add(time.Hour)}},
	}}
	b, err := c.RepositoryBrowser(7, 23, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := b.Lookup(t.Context(), repository.Request{Action: "find", Keyword: "skills"}); err != nil || out.Revision != head || len(out.Paths) != 0 || downloads.Load() != 0 {
		t.Fatalf("unexpected lightweight lookup: %+v %v", out, err)
	}
	got, rev, partial, err := b.CodeSearchArchive(t.Context())
	if err != nil || rev != head || pins.Load() != 1 || !partial || len(got.Files) != 1 || len(got.Data) == 0 || downloads.Load() != 1 {
		t.Fatalf("unexpected pinned archive: rev=%s pins=%d downloads=%d partial=%v files=%v err=%v", rev, pins.Load(), downloads.Load(), partial, got.Files, err)
	}
	mismatch.Store(true)
	if _, _, _, err := b.CodeSearchArchive(t.Context()); !errors.Is(err, ErrImplementationSource) {
		t.Fatalf("accepted archive contents that did not match the commit: %v", err)
	}
}

package worker

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
)

const (
	testCommit = "1111111111111111111111111111111111111111"
	testTree   = "2222222222222222222222222222222222222222"
	testBlob   = "3333333333333333333333333333333333333333"
)

func referenceInput(description string) SpecInput {
	return SpecInput{InstallationID: 37, Repository: events.RepositoryRef{ID: 3, FullName: "test/repo"},
		Target: events.TargetRef{Number: 19}, Description: SpecSource{Text: description, URL: "https://github.com/test/repo/issues/19"}}
}

func TestCollectReferences(t *testing.T) {
	in := referenceInput("See  https://github.com/test/repo/issues/2,\n\n" +
		"[named link](  <https://github.com/test/repo/blob/feature/slash/file%20name.go?plain=1#L2-L4>  \"title\")\n" +
		"<https://github.com/test/repo/pull/3#discussion_r4>\n" +
		"[ref link][src]\n\n[src]: https://github.com/test/repo/issues/6\n\n" +
		"![do not read](https://github.com/test/repo/blob/main/image.png)\n" +
		"[https://github.com/test/repo/issues/90](https://example.invalid)\n" +
		"`https://github.com/test/repo/issues/91`\n\n```\nhttps://github.com/test/repo/issues/92\n```\n" +
		"[invalid](https://github.com/test/repo/blob/main/a.go#L5-L4)\n" +
		"[traversal](https://github.com/test/repo/blob/main/%2E%2E/a.go)\n" +
		"[encoded slash](https://github.com/test/repo/blob/main/f%2Fz)\n" +
		"[malformed escape](https://github.com/test/repo/blob/main/f%2Z)\n" +
		"https://github.com.evil.invalid/test/repo/issues/4\n" +
		"https://example.invalid/?u=https://github.com/test/repo/issues/78\n" +
		"[userinfo](https://github.com@evil.invalid/test/repo/issues/7)\n" +
		"[port](https://github.com:443/test/repo/issues/7)\n" +
		"[attachment](https://github.com/user-attachments/files/123/a.zip)")
	in.Comments = []SpecSource{{Text: "https://github.com/TEST/REPO/issues/2#issuecomment-1   https://github.com/test/repo/issues/4"}}
	in.Request = SpecSource{Text: "(https://github.com/test/repo/pull/5)."}
	refs := collectReferences(t.Context(), in)
	var got []string
	for _, r := range refs {
		if len(r.source.Notes) > 0 {
			got = append(got, r.source.Notes[0])
		} else {
			got = append(got, r.source.Origin+":"+strings.TrimPrefix(r.link.target, "https://github.com/test/repo/"))
		}
	}
	want := []string{"description:issues/2", "description:blob/feature/slash/file%20name.go#L2-L4", "description:pull/3",
		"description:issues/6", "invalid_anchor", "invalid_path", "invalid_path", "invalid_url", "unsupported_url", "comment:1:issues/4", "request:pull/5"}
	if !slices.Equal(got, want) {
		t.Fatalf("references: got %q, want %q", got, want)
	}
}

type referenceTransport func(*http.Request) (*http.Response, error)

func (fn referenceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

// Exercise production redirect and token handling against a synthetic HTTPS API.
func fakeReferenceAPI(t *testing.T, api http.HandlerFunc) (*github.Client, *atomic.Int32) {
	t.Helper()
	server := httptest.NewTLSServer(api)
	t.Cleanup(server.Close)
	transport := http.DefaultTransport
	var outside atomic.Int32
	http.DefaultTransport = referenceTransport(func(req *http.Request) (*http.Response, error) {
		if server.URL != "https://"+req.URL.Host || req.URL.Scheme != "https" {
			outside.Add(1)
			return nil, fmt.Errorf("unexpected destination %s", req.URL.Host)
		}
		return server.Client().Transport.RoundTrip(req)
	})
	t.Cleanup(func() { http.DefaultTransport = transport })
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := t.TempDir() + "/app.pem"
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	gh, err := github.Open(t.Context(), github.Config{AppID: 42, PrivateKeyFile: keyFile, BaseURL: server.URL + "/api"}, "", 3)
	if err != nil {
		t.Fatal(err)
	}
	return gh, &outside
}

type tokenRequest struct {
	IDs         []int64           `json:"repository_ids"`
	Permissions map[string]string `json:"permissions"`
}

func serveReadToken(t *testing.T, w http.ResponseWriter, r *http.Request) (int64, string) {
	t.Helper()
	var scope tokenRequest
	if r.Method != "POST" || r.URL.Path != "/api/app/installations/37/access_tokens" || json.NewDecoder(r.Body).Decode(&scope) != nil || len(scope.IDs) != 1 || len(scope.Permissions) != 1 {
		t.Errorf("unexpected token mint: %s %s %+v", r.Method, r.URL.Path, scope)
		http.Error(w, "scope", 400)
		return 0, ""
	}
	for name, access := range scope.Permissions {
		if access != "read" || (name != "issues" && name != "pull_requests" && name != "contents") {
			t.Errorf("unexpected permissions: %v", scope.Permissions)
		}
		fmt.Fprintf(w, `{"token":%q,"expires_at":%q}`, fmt.Sprintf("%d-%s", scope.IDs[0], name), time.Now().Add(time.Hour).Format(time.RFC3339))
		return scope.IDs[0], name
	}
	return 0, ""
}

func TestResolveFileIssueAndPull(t *testing.T) {
	var blobs, mints, issues, pulls atomic.Int32
	gh, outside := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			mints.Add(1)
			id, _ := serveReadToken(t, w, req)
			if id != 3 {
				t.Errorf("wrong repository token: %d", id)
			}
			return
		}
		const prefix = "/api/repos/test/repo"
		path := strings.TrimPrefix(req.URL.Path, prefix)
		permission := "contents"
		switch {
		case strings.HasPrefix(path, "/pulls/"):
			permission = "pull_requests"
		case strings.HasPrefix(path, "/issues/8/"):
			permission = "pull_requests"
		case strings.HasPrefix(path, "/issues/"):
			permission = "issues"
		}
		if req.Method != "GET" || req.Header.Get("Authorization") != "Bearer 3-"+permission {
			t.Errorf("wrong GitHub API auth/method for %s: %s %q", path, req.Method, req.Header.Get("Authorization"))
		}
		switch path {
		case "":
			fmt.Fprint(w, `{"id":3}`)
		case "/git/ref/heads/feature/slash":
			fmt.Fprintf(w, `{"ref":"refs/heads/feature/slash","object":{"type":"commit","sha":%q}}`, testCommit)
		case "/git/commits/" + testCommit:
			fmt.Fprintf(w, `{"sha":%q,"tree":{"sha":%q}}`, testCommit, testTree)
		case "/git/trees/" + testTree:
			fmt.Fprintf(w, `{"tree":[{"path":"file name.go","mode":"100644","type":"blob","sha":%q,"size":16}]}`, testBlob)
		case "/git/blobs/" + testBlob:
			blobs.Add(1)
			body := "one\ntwo\nthree\n"
			fmt.Fprintf(w, `{"encoding":"base64","size":%d,"content":%q}`, len(body), base64.StdEncoding.EncodeToString([]byte(body)))
		case "/issues/7":
			issues.Add(1)
			fmt.Fprint(w, `{"number":7,"title":"Linked issue","comments":1,"body":"https://github.com/test/repo/issues/99","user":{"login":"alice"}}`)
		case "/issues/7/comments":
			if req.URL.RawQuery != "per_page=5&page=1" {
				t.Errorf("unbounded comments query: %q", req.URL.RawQuery)
			}
			w.Header().Set("Link", `<https://example.invalid/>; rel="next"`)
			fmt.Fprint(w, `[{"id":71,"body":"Related to https://github.com/test/repo/pull/8","user":{"login":"bob"}}]`)
		case "/pulls/8":
			pulls.Add(1)
			fmt.Fprint(w, `{"number":8,"title":"Linked PR","comments":1,"body":"Cycle: https://github.com/test/repo/issues/7"}`)
		case "/issues/8/comments":
			fmt.Fprint(w, `[{"id":81,"body":"looks good"}]`)
		case "/pulls/8/files":
			if req.URL.RawQuery != "per_page=6&page=1" {
				t.Errorf("unbounded files query: %q", req.URL.RawQuery)
			}
			fmt.Fprint(w, `[{"filename":"file name.go","status":"modified","patch":"-old\n+new"},{"filename":"binary.bin","status":"added"}]`)
		default:
			t.Errorf("unplanned request: %s", req.URL)
			w.WriteHeader(404)
		}
	})
	in := referenceInput("[file](https://github.com/test/repo/blob/feature/slash/file%20name.go#L2-L3) https://github.com/test/repo/issues/7")
	in.Comments = []SpecSource{{Text: "https://github.com/test/repo/blob/" + testCommit + "/file%20name.go#L1 https://github.com/test/repo/issues/19"}}
	in.Request = SpecSource{Text: "https://github.com/test/repo/pull/8  https://github.com/test/repo/issues/8 https://github.com/test/repo/issues/7#issuecomment-71"}
	out := (ReferenceResolver{GitHub: gh, Timeout: 8 * time.Second}).Resolve(t.Context(), in)
	if out == nil || len(out.Sources) != 5 || blobs.Load() != 1 || mints.Load() != 3 || issues.Load() != 1 || pulls.Load() != 1 || outside.Load() != 0 {
		t.Fatalf("unexpected resolution %+v (blobs %d, tokens %d, issues %d, pulls %d, outside %d)", out, blobs.Load(), mints.Load(), issues.Load(), pulls.Load(), outside.Load())
	}
	file, issue, pinned, current, pull := out.Sources[0], out.Sources[1], out.Sources[2], out.Sources[3], out.Sources[4]
	if file.Commit != testCommit || file.Status != "resolved" || len(file.Excerpts) != 1 || file.Excerpts[0].Text != "two\nthree" ||
		!strings.Contains(file.Excerpts[0].URL, "/blob/"+testCommit+"/file%20name.go#L2-L3") || pinned.Excerpts[0].Text != "one" {
		t.Fatalf("wrong anchored excerpts: %+v %+v", file, pinned)
	}
	if issue.Excerpts[0].Author != "alice" || issue.Excerpts[1].Author != "bob" || !strings.HasSuffix(issue.Excerpts[1].URL, "#issuecomment-71") || current.Status != "skipped" {
		t.Fatalf("wrong issue attribution: %+v %+v", issue, current)
	}
	if pull.Origin != "request" || pull.Status != "partial" || !slices.Contains(pull.Notes, "patch_unavailable") || len(pull.Excerpts) != 4 || pull.Excerpts[2].Text != "-old\n+new" {
		t.Fatalf("wrong PR context: %+v", pull)
	}
}

func TestReferencePolicyAndRedirects(t *testing.T) {
	var reads, grants atomic.Int32
	gh, outside := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			grants.Add(1)
			if id, _ := serveReadToken(t, w, req); id != 42 && id != 43 {
				t.Errorf("unexpected repository ID: %d", id)
			}
			return
		}
		reads.Add(1)
		switch req.URL.Path {
		case "/api/repos/other/shared":
			fmt.Fprint(w, `{"id":42}`)
		case "/api/repos/other/renamed":
			fmt.Fprint(w, `{"id":999}`)
		case "/api/repos/other/shared/issues/7":
			http.Redirect(w, req, "https://example.invalid/secret", http.StatusFound)
		default:
			t.Errorf("unexpected request: %s", req.URL)
			http.NotFound(w, req)
		}
	})
	r := ReferenceResolver{GitHub: gh, Timeout: time.Second}
	in := referenceInput("https://example.invalid/ https://github.com.example.invalid/test/repo/issues/4 " +
		"https://github.com/other/shared/issues/7 https://github.com/other/shared/blob/main/file.go")
	out := r.Resolve(t.Context(), in)
	if out == nil || len(out.Sources) != 2 || out.Sources[0].Status != "denied" || out.Sources[1].Status != "denied" || reads.Load()+grants.Load()+outside.Load() != 0 {
		t.Fatalf("policy allowed a request: %+v", out)
	}
	r.AllowedCrossRepo = map[string]int64{"other/shared": 42, "other/renamed": 43}
	in.Request = SpecSource{Text: "https://github.com/other/renamed/issues/6"}
	out = r.Resolve(t.Context(), in)
	if out == nil || len(out.Sources) != 3 || !slices.Contains(out.Sources[0].Notes, "redirect_refused") || out.Sources[1].Status != "denied" || out.Sources[2].Status != "denied" || reads.Load() != 3 || grants.Load() != 2 || outside.Load() != 0 {
		t.Fatalf("wrong cross-repo result: %+v, reads=%d grants=%d outside=%d", out, reads.Load(), grants.Load(), outside.Load())
	}
}

func TestCrossRepoGrantStillNeedsInstallationPermission(t *testing.T) {
	var requests atomic.Int32
	gh, outside := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		var scope tokenRequest
		if req.URL.Path != "/api/app/installations/37/access_tokens" || req.Method != "POST" ||
			json.NewDecoder(req.Body).Decode(&scope) != nil || !slices.Equal(scope.IDs, []int64{42}) || scope.Permissions["issues"] != "read" {
			t.Errorf("unexpected request: %s %s %+v", req.Method, req.URL.Path, scope)
		}
		// The repository is not installed on installation 37; no other token
		// or anonymous read should be attempted, even if the repo is public.
		w.WriteHeader(http.StatusUnprocessableEntity)
	})
	r := ReferenceResolver{GitHub: gh, Timeout: time.Second, AllowedCrossRepo: map[string]int64{"other/shared": 42}}
	out := r.Resolve(t.Context(), referenceInput("https://github.com/other/shared/issues/7"))
	if out == nil || len(out.Sources) != 1 || out.Sources[0].Status != "unavailable" || requests.Load() != 1 || outside.Load() != 0 {
		t.Fatalf("installation permissions were not respected: %+v, requests=%d", out, requests.Load())
	}
}

func TestReferenceLimits(t *testing.T) {
	var reads atomic.Int32
	gh, _ := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			serveReadToken(t, w, req)
			return
		}
		if req.URL.Path == "/api/repos/test/repo" {
			fmt.Fprint(w, `{"id":3}`)
			return
		}
		reads.Add(1)
		n := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		switch n {
		case "90":
			<-req.Context().Done()
		case "91":
			fmt.Fprint(w, strings.Repeat("x", maxReferenceResponse+1))
		default:
			// JSON expands this over the context budget before the ref cap.
			fmt.Fprintf(w, `{"body":%q}`, strings.Repeat("<", 4000))
		}
	})
	r := ReferenceResolver{GitHub: gh, Timeout: 8 * time.Second}
	var lines []string
	for i := 30; i < 42; i++ {
		lines = append(lines, fmt.Sprintf("https://github.com/test/repo/issues/%d", i))
	}
	out := r.Resolve(t.Context(), referenceInput(strings.Join(lines, "\n")))
	encoded, _ := json.Marshal(out)
	if out == nil || out.Limit != "context_bytes" || len(encoded) > maxReferenceContext || out.Omitted == 0 || out.Sources[0].Status != "partial" {
		t.Fatalf("context limit: %d bytes, %+v", len(encoded), out)
	}
	reads.Store(0)
	for i := range lines {
		lines[i] = strings.Replace(lines[i], "/test/repo/", "/other/repo/", 1)
	}
	out = r.Resolve(t.Context(), referenceInput(strings.Join(lines, "\n")))
	if out.Limit != "reference_count" || len(out.Sources) != 8 || out.Omitted != 4 || reads.Load() != 0 {
		t.Fatalf("count limit: %+v", out)
	}
	out = r.Resolve(t.Context(), referenceInput("https://github.com/test/repo/issues/91 https://github.com/test/repo/issues/32"))
	if len(out.Sources) != 2 || !slices.Contains(out.Sources[0].Notes, "response_size") || len(out.Sources[1].Excerpts) != 1 {
		t.Fatalf("per-response limit blocked remaining context: %+v", out)
	}
	reads.Store(0)
	r.Timeout = 100 * time.Millisecond
	out = r.Resolve(t.Context(), referenceInput("https://github.com/test/repo/issues/31 https://github.com/test/repo/issues/90 https://github.com/test/repo/issues/32"))
	if out.Limit != "deadline" || out.Omitted != 1 || reads.Load() != 2 || len(out.Sources[0].Excerpts) != 1 {
		t.Fatalf("deadline did not preserve existing excerpts: %+v", out)
	}
}

func TestReferenceHTTPBudget(t *testing.T) {
	var requests atomic.Int32
	gh, _ := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.Method == "POST" {
			serveReadToken(t, w, req)
			return
		}
		if req.URL.Path == "/api/repos/test/repo" {
			fmt.Fprint(w, `{"id":3}`)
			return
		}
		w.WriteHeader(404)
	})
	var links []string
	for i := 0; i < maxReferences; i++ {
		links = append(links, fmt.Sprintf("https://github.com/test/repo/blob/a/b/c/d/e/f/g/h/file%d", i))
	}
	out := (ReferenceResolver{GitHub: gh, Timeout: 8 * time.Second}).Resolve(t.Context(), referenceInput(strings.Join(links, "\n")))
	if out == nil || out.Limit != "fetch_budget" || out.Omitted == 0 || requests.Load() != maxReferenceRequests {
		t.Fatalf("request budget (including mint)=%d, got %+v", requests.Load(), out)
	}
}

func TestReferenceByteBudget(t *testing.T) {
	var reads atomic.Int32
	gh, _ := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			serveReadToken(t, w, req)
			return
		}
		if req.URL.Path == "/api/repos/test/repo" {
			fmt.Fprint(w, `{"id":3}`)
			return
		}
		reads.Add(1)
		fmt.Fprint(w, strings.Repeat("x", maxReferenceResponse+1))
	})
	var links []string
	for n := 30; n < 38; n++ {
		links = append(links, fmt.Sprintf("https://github.com/test/repo/issues/%d", n))
	}
	out := (ReferenceResolver{GitHub: gh, Timeout: 8 * time.Second}).Resolve(context.Background(), referenceInput(strings.Join(links, "\n")))
	if out == nil || out.Limit != "fetch_budget" || out.Omitted != 4 || reads.Load() != 4 {
		t.Fatalf("aggregate response budget (including mint), reads=%d, got %+v", reads.Load(), out)
	}
}

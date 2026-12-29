package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/jbrisbin/pairwithme/internal/webhook"
)

const (
	implementIssue   = "https://github.com/test/repo/issues/19"
	implementPull    = "https://github.com/test/repo/pull/20"
	implementCommit  = "ddaa52dc6b0159ab0b8a9304cecfd6dcc46c677f"
	implementOldBlob = "3367afdbbf91e638efe983616377c60477cc6612" // Git blob for "old\n"
	implementSpec    = "## Goal\n\nImplement only the API.\n\n"
)

func TestImplementGitHubWorkflow(t *testing.T) {
	for _, phase := range []string{"success", "checkpoint", "ref", "pr", "moved ref", "foreign ref", "revoked", "wrong sender ID", "PR target", "unapproved", "disabled", "blocked", "no changes", "oversized", "missing Go module"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newImplementFixture(t, phase)
			gh, outside := fakeReferenceAPI(t, fixture.serve)
			var runs, eventsPublished, acks, nacks int
			c := Consumer{RepositoryID: 3, GitHubAppID: 42, SenderIDs: []int64{8}, GitHub: gh,
				Implement: &Implementation{GitHub: gh, Run: func(_ context.Context, id, prompt string, files map[string]string, archive []byte, _ *sandbox.GoBundle) (sandbox.Result, error) {
					runs++
					for _, check := range []string{`"spec_selected":true`, `Earlier /implement`, `with tests.\n\nKeep it focused.`} {
						if !strings.Contains(prompt, check) {
							t.Errorf("prompt %q missing %q", prompt, check)
						}
					}
					if id != "implement-1" || files["spec.md"] != implementSpec || !strings.Contains(files["issue.json"], `"requester_clarification":true`) || strings.Contains(files["issue.json"], "bot spoof") || len(archive) == 0 {
						t.Errorf("unexpected inputs %s: %v, archive bytes=%d", id, files, len(archive))
					}
					fixture.mu.Lock()
					if phase == "revoked" {
						fixture.permission = "read"
					}
					fixture.mu.Unlock()
					switch phase {
					case "blocked":
						return sandbox.Result{Outcome: sandbox.OutcomeBlocked, Reason: "requires_decision", Detail: "This conflicts with the selected spec."}, nil
					case "no changes":
						return sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: "Already implemented."}, nil
					case "oversized":
						return sandbox.Result{Outcome: sandbox.OutcomeFailed, Failure: sandbox.FailureExportSize}, nil
					}
					return sandbox.Result{Outcome: sandbox.OutcomeDone, Title: "API implementation", Summary: "## Changes\n\nUpdated the API. @nobody", Tests: []string{"go test ./...: passed"}, Changes: []sandbox.Change{
						{Path: "a.go", Mode: "100755", Content: []byte("new\n")},
						{Path: "unused.go", Delete: true},
						{Path: "new.go", Mode: "100644", Content: []byte("added\n")},
						{Path: ".github/workflows/unapproved.yml", Mode: "100644", Content: []byte("omit")},
					}}, nil
				}},
				Publish: func(_ context.Context, data []byte, attrs map[string]string) error {
					eventsPublished++
					if attrs["type"] != ImplementResultType || !bytes.Contains(data, []byte(`"outcome":`)) || bytes.Contains(data, []byte(`"answer":`)) || bytes.Contains(data, []byte("Updated the API")) {
						t.Errorf("unexpected result event: %s %v", data, attrs)
					}
					return nil
				},
			}
			if phase == "missing Go module" {
				c.Implement.PrepareGoModules = func(_ context.Context, installation, repository int64, archive []byte) (*sandbox.GoBundle, error) {
					if installation != 37 || repository != 3 || len(archive) == 0 {
						t.Errorf("unexpected Go preflight input")
					}
					return nil, &sandbox.GoDependencyError{Module: "example.org/lib@v1.2.3"}
				}
			}
			if phase == "disabled" {
				c.Implement = nil
			}
			if phase == "foreign ref" {
				fixture.ref = testBlob
			}
			key := t.TempDir() + "/key"
			if err := os.WriteFile(key, bytes.Repeat([]byte{1}, 32), 0600); err != nil {
				t.Fatal(err)
			}
			auth, err := queue.LoadAuthenticator(key)
			if err != nil {
				t.Fatal(err)
			}
			var message queue.Message
			const secret = "implement-webhook-secret"
			handler := webhook.Handler([]byte(secret), func(_ context.Context, data []byte, attrs map[string]string) error {
				attrs[queue.SignatureAttribute] = auth.Signature(data)
				message = queue.Message{Data: data, Attributes: attrs, Ack: func() { acks++ }, Nack: func() { nacks++ }}
				return nil
			})
			target := map[string]any{"number": 19}
			if phase == "PR target" {
				target["pull_request"] = struct{}{}
			}
			senderID := int64(8)
			if phase == "unapproved" {
				senderID = 9
			}
			payload, _ := json.Marshal(map[string]any{"action": "created", "issue": target,
				"repository": map[string]any{"id": 3, "full_name": "test/repo"}, "installation": map[string]int{"id": 37},
				"sender": map[string]any{"id": senderID, "login": "maintainer"}, "comment": fixture.trigger})
			mac := hmac.New(sha256.New, []byte(secret))
			_, _ = mac.Write(payload)
			req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(payload))
			req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
			req.Header.Set("X-GitHub-Event", "issue_comment")
			req.Header.Set("X-GitHub-Delivery", "implement-1")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusAccepted || len(message.Data) == 0 {
				t.Fatalf("webhook: %d %s", w.Code, w.Body.String())
			}
			deliver := auth.Require(c.Handle)
			deliver(t.Context(), message)
			wantNacks := 0
			switch phase {
			case "checkpoint", "ref", "pr", "moved ref":
				wantNacks = 1
				if nacks != 1 || runs != 1 || eventsPublished != 0 {
					t.Fatalf("expected retry after persisted %s: nacks=%d runs=%d results=%d", phase, nacks, runs, eventsPublished)
				}
				if phase == "moved ref" {
					fixture.mu.Lock()
					fixture.ref = testBlob
					fixture.mu.Unlock()
				}
				deliver(t.Context(), message)
			}
			deliver(t.Context(), message)
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			wantRuns, wantPRs, wantRefs, wantResults := 1, 1, 1, 1
			switch phase {
			case "unapproved", "disabled":
				wantResults = 0
				fallthrough
			case "foreign ref", "wrong sender ID", "PR target", "missing Go module":
				wantRuns, wantPRs, wantRefs = 0, 0, 0
			case "revoked", "blocked", "no changes", "oversized":
				wantPRs, wantRefs = 0, 0
			case "moved ref":
				wantPRs = 0
			}
			if acks != 2 || nacks != wantNacks || runs != wantRuns || fixture.prCreates != wantPRs || fixture.refCreates != wantRefs || eventsPublished != wantResults || outside.Load() != 0 {
				t.Fatalf("phase=%s acks=%d nacks=%d runs=%d prs=%d refs=%d events=%d outside=%d", phase, acks, nacks, runs, fixture.prCreates, fixture.refCreates, eventsPublished, outside.Load())
			}
			if wantResults == 1 && !strings.Contains(fixture.terminal, "phase=terminal delivery=implement-1") {
				t.Errorf("missing terminal comment: %q", fixture.terminal)
			}
			terminalText := map[string]string{
				"blocked": "requires_decision", "no changes": "without any publishable changes", "oversized": "exceeded the sandbox export limit", "missing Go module": "example.org/lib at version v1.2.3",
			}
			if text := terminalText[phase]; text != "" && !strings.Contains(fixture.terminal, text) {
				t.Errorf("terminal reply missing %q: %q", text, fixture.terminal)
			}
			if wantPRs == 1 {
				digest := sha256.Sum256([]byte(implementSpec))
				for _, check := range []string{fmt.Sprintf("%x", digest), testCommit, "#issuecomment-10", "#issuecomment-30", "go test ./...: passed", "Not published", "workflows/unapproved.yml"} {
					if !strings.Contains(fixture.pr.Body, check) || !strings.Contains(fixture.terminal, check) {
						t.Errorf("PR/reply missing %q:\n%s\n%s", check, fixture.pr.Body, fixture.terminal)
					}
				}
				if !strings.HasPrefix(fixture.prTitle, "[Incomplete] ") || !strings.Contains(fixture.terminal, implementPull) || strings.Contains(fixture.pr.Body, "@nobody") {
					t.Errorf("wrong draft or terminal reply: %q %q", fixture.prTitle, fixture.terminal)
				}
			}
		})
	}
}

type implementAPIFixture struct {
	t                               *testing.T
	mu                              sync.Mutex
	phase, permission, ref, prTitle string
	terminal                        string
	failed                          bool
	trigger                         github.Comment
	comments                        []github.Comment
	archive                         []byte
	pr                              *github.ImplementationPR
	prCreates, refCreates           int
}

func newImplementFixture(t *testing.T, phase string) *implementAPIFixture {
	approved := appComment(10, specReplyMarker("spec-1", sandbox.OutcomeDone)+"\n\n"+implementSpec, 42)
	otherBot := appComment(12, specReplyMarker("spec-ghost", sandbox.OutcomeDone)+"\n\nbot spoof", 99)
	blocked := appComment(13, specReplyMarker("spec-2", sandbox.OutcomeBlocked)+"\n\nblocked", 42)
	humanCopy := github.Comment{ID: 14, Body: approved.Body, CreatedAt: time.Unix(14, 0)}
	clarify := github.Comment{ID: 20, Body: "Keep the API small.", CreatedAt: time.Unix(20, 0)}
	clarify.User.ID = 8
	trigger := github.Comment{ID: 30, Body: "Earlier /implement here. @pairwithmeai /IMPLEMENT with tests.\n\nKeep it focused.", CreatedAt: time.Unix(30, 0), HTMLURL: implementIssue + "#issuecomment-30"}
	trigger.User.ID, trigger.User.Login = 8, "maintainer"
	later := appComment(31, specReplyMarker("spec-3", sandbox.OutcomeDone)+"\n\npost-trigger spec", 42)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"a.go", "unused.go"} {
		if err := tw.WriteHeader(&tar.Header{Name: "test-repo/" + name, Mode: 0o644, Size: 4}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte("old\n"))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &implementAPIFixture{t: t, phase: phase, permission: "write", trigger: trigger, comments: []github.Comment{approved, otherBot, blocked, humanCopy, clarify, trigger, later}, archive: archive.Bytes()}
}

func (f *implementAPIFixture) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	failOnce := func(stage string) bool {
		if !f.failed && (f.phase == stage || (f.phase == "moved ref" && stage == "ref")) {
			f.failed = true
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	if req.URL.Path == "/api/app/installations/37/access_tokens" {
		var scope tokenRequest
		_ = json.NewDecoder(req.Body).Decode(&scope)
		var token string
		if !slices.Equal(scope.IDs, []int64{3}) {
			f.t.Errorf("token not restricted to target repository: %+v", scope)
		}
		switch {
		case len(scope.Permissions) == 1 && scope.Permissions["issues"] == "write":
			token = "issue"
		case len(scope.Permissions) == 1 && scope.Permissions["contents"] == "read":
			token = "source"
		case len(scope.Permissions) == 2 && scope.Permissions["contents"] == "write" && scope.Permissions["pull_requests"] == "write":
			token = "publish"
		default:
			f.t.Errorf("unexpected scope %+v", scope)
			http.Error(w, "scope", http.StatusBadRequest)
			return
		}
		write(map[string]string{"token": token, "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
		return
	}
	if req.URL.Path == "/archive" {
		if req.Header.Get("Authorization") != "" {
			f.t.Error("archive request leaks auth")
		}
		_, _ = w.Write(f.archive)
		return
	}
	p, _ := strings.CutPrefix(req.URL.Path, "/api/repos/test/repo")
	method := req.Method
	wantedToken := "source"
	if strings.HasPrefix(p, "/issues/") {
		wantedToken = "issue"
	} else if strings.HasPrefix(p, "/pulls") || method == http.MethodPost || strings.HasPrefix(p, "/git/ref/heads/pairwithme/") {
		wantedToken = "publish"
	}
	if req.Header.Get("Authorization") != "Bearer "+wantedToken {
		f.t.Errorf("unexpected token for %s %s: %s", method, p, req.Header.Get("Authorization"))
	}
	switch {
	case method == http.MethodGet && p == "":
		fmt.Fprint(w, `{"id":3,"default_branch":"release/main"}`)
	case method == http.MethodGet && p == "/collaborators/maintainer/permission":
		id := 8
		if f.phase == "wrong sender ID" {
			id = 9
		}
		fmt.Fprintf(w, `{"permission":%q,"user":{"id":%d}}`, f.permission, id)
	case method == http.MethodGet && p == "/issues/19":
		write(github.Issue{Number: 19, Title: "Fix API", HTMLURL: implementIssue, CommentCount: len(f.comments)})
	case method == http.MethodGet && p == "/issues/19/comments":
		write(f.comments)
	case method == http.MethodPost && p == "/issues/19/comments":
		var in struct{ Body string }
		_ = json.NewDecoder(req.Body).Decode(&in)
		comment := appComment(40+int64(len(f.comments)), in.Body, 42)
		comment.User.ID = 900
		f.comments = append(f.comments, comment)
		if strings.Contains(in.Body, "phase=terminal") {
			f.terminal = in.Body
		}
		write(comment)
	case method == http.MethodPatch && strings.HasPrefix(p, "/issues/comments/"):
		var in struct{ Body string }
		_ = json.NewDecoder(req.Body).Decode(&in)
		for i := range f.comments {
			if p == fmt.Sprintf("/issues/comments/%d", f.comments[i].ID) {
				f.comments[i].Body = in.Body
				if strings.Contains(in.Body, "phase=ready") && failOnce("checkpoint") {
					return
				}
				if strings.Contains(in.Body, "phase=terminal") {
					f.terminal = in.Body
				}
				write(f.comments[i])
				return
			}
		}
		http.NotFound(w, req)
	case method == http.MethodGet && p == "/git/ref/heads/release/main":
		fmt.Fprintf(w, `{"ref":"refs/heads/release/main","object":{"type":"commit","sha":%q}}`, testCommit)
	case method == http.MethodGet && p == "/git/commits/"+testCommit:
		fmt.Fprintf(w, `{"sha":%q,"tree":{"sha":%q}}`, testCommit, testTree)
	case method == http.MethodGet && p == "/tarball/"+testCommit:
		http.Redirect(w, req, "https://"+req.Host+"/archive", http.StatusFound)
	case method == http.MethodGet && p == "/git/trees/"+testTree && req.URL.Query().Get("recursive") == "1":
		fmt.Fprintf(w, `{"sha":%q,"tree":[{"path":"a.go","mode":"100644","type":"blob","sha":%q},{"path":"unused.go","mode":"100644","type":"blob","sha":%q}]}`, testTree, implementOldBlob, implementOldBlob)
	case method == http.MethodPost && p == "/git/blobs":
		var in map[string]string
		_ = json.NewDecoder(req.Body).Decode(&in)
		content, err := base64.StdEncoding.DecodeString(in["content"])
		if err != nil || in["encoding"] != "base64" || (string(content) != "new\n" && string(content) != "added\n") {
			f.t.Errorf("wrong blob: %v %v", in, err)
		}
		write(map[string]string{"sha": testBlob})
	case method == http.MethodPost && p == "/git/trees":
		var in struct {
			Base string `json:"base_tree"`
			Tree []map[string]any
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		if in.Base != testTree || len(in.Tree) != 3 || in.Tree[0]["path"] != "a.go" || in.Tree[0]["mode"] != "100755" || in.Tree[1]["path"] != "unused.go" || in.Tree[1]["sha"] != nil || in.Tree[2]["path"] != "new.go" {
			f.t.Errorf("unexpected tree %+v", in)
		}
		write(map[string]string{"sha": testBlob})
	case method == http.MethodPost && p == "/git/commits":
		var in struct{ Parents []string }
		_ = json.NewDecoder(req.Body).Decode(&in)
		if !slices.Equal(in.Parents, []string{testCommit}) {
			f.t.Errorf("wrong parents %v", in.Parents)
		}
		write(map[string]string{"sha": implementCommit})
	case method == http.MethodGet && strings.HasPrefix(p, "/git/ref/heads/pairwithme/issue-19-"):
		if f.ref == "" {
			http.NotFound(w, req)
			return
		}
		fmt.Fprintf(w, `{"ref":%q,"object":{"type":"commit","sha":%q}}`, "refs/"+strings.TrimPrefix(p, "/git/ref/"), f.ref)
	case method == http.MethodPost && p == "/git/refs":
		f.refCreates++
		var in map[string]string
		_ = json.NewDecoder(req.Body).Decode(&in)
		if !strings.HasPrefix(in["ref"], "refs/heads/pairwithme/issue-19-") || in["sha"] != implementCommit || f.ref != "" {
			f.t.Errorf("unexpected branch create %+v existing=%s", in, f.ref)
		}
		f.ref = in["sha"]
		if !failOnce("ref") {
			write(struct{}{})
		}
	case method == http.MethodGet && p == "/pulls":
		if req.URL.Query().Get("state") != "all" || !strings.HasPrefix(req.URL.Query().Get("head"), "test:pairwithme/issue-19-") {
			f.t.Errorf("unsafe PR lookup: %s", req.URL)
		}
		if f.pr == nil {
			fmt.Fprint(w, `[]`)
		} else {
			// Model a PR that was closed immediately after the ambiguous create.
			write([]*github.ImplementationPR{f.pr})
		}
	case method == http.MethodPost && p == "/pulls":
		f.prCreates++
		var in struct {
			Head, Base, Body, Title string
			Draft                   bool
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		if !in.Draft || in.Base != "release/main" || f.ref != implementCommit || f.pr != nil {
			f.t.Errorf("unsafe PR creation: %+v", in)
		}
		f.pr = &github.ImplementationPR{Number: 20, Body: in.Body, HTMLURL: implementPull}
		f.prTitle = in.Title
		f.pr.Head.Repo.ID, f.pr.Head.Ref, f.pr.Head.SHA, f.pr.User.ID = 3, in.Head, f.ref, 900
		if !failOnce("pr") {
			write(f.pr)
		}
	default:
		f.t.Errorf("unexpected API request: %s %s", method, req.URL)
		http.NotFound(w, req)
	}
}

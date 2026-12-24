package worker

import (
	"bytes"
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

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/jbrisbin/pairwithme/internal/webhook"
)

func TestSpecGitHubWorkflow(t *testing.T) {
	const (
		secret = "test-webhook-secret"
		thread = "https://github.com/test/repo/issues/19"
		file   = "https://github.com/test/repo/blob/" + testCommit + "/example.go#L2"
		issue  = "https://github.com/test/repo/issues/7"
		pull   = "https://github.com/test/repo/pull/8"
		first  = "Keep the API.\n\nCite " + pull + " and consider https://github.com/test/repo/issues/6."
		second = "Revise only the new acceptance criteria."
		// A citation in the prior output alone must not become resolver input.
		summary = "## Goal\n\nKeep the API.\n\n## Current state\n\nSee [example.go:2](" + file + "), [issue](" + issue + "), and [PR](" + pull + ").\n\nProposed follow-up: https://github.com/test/repo/issues/88.\n\nComplexity: small"
	)
	var mu sync.Mutex // test and HTTPS fixture share GitHub's conversation state
	makeComment := func(id int64, body string) github.Comment {
		c := github.Comment{ID: id, Body: body, CreatedAt: time.Unix(id, 0), HTMLURL: fmt.Sprintf("%s#issuecomment-%d", thread, id)}
		c.User.Login, c.User.Type = "maintainer", "User"
		return c
	}
	comments := []github.Comment{
		makeComment(10, "Earlier decision: retain the API. "+issue),
		makeComment(20, "Later decision: include acceptance criteria. https://external.invalid/no-fetch"),
		makeComment(30, "@pairwithmeai /spec\n"+first),
	}
	var posted []github.Comment
	var redirects int
	gh, outside := fakeReferenceAPI(t, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		encode := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		if req.Method == http.MethodPost && req.URL.Path == "/api/app/installations/37/access_tokens" {
			var scope tokenRequest
			if err := json.NewDecoder(req.Body).Decode(&scope); err != nil || !slices.Equal(scope.IDs, []int64{3}) || len(scope.Permissions) != 1 {
				t.Errorf("unexpected token scope: %+v (%v)", scope, err)
				http.Error(w, "scope", http.StatusBadRequest)
				return
			}
			for name, access := range scope.Permissions {
				encode(map[string]string{"token": name + "-" + access, "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
			}
			return
		}
		path, _ := strings.CutPrefix(req.URL.Path, "/api/repos/test/repo")
		if req.Method == http.MethodPost && path == "/issues/19/comments" {
			if req.Header.Get("Authorization") != "Bearer issues-write" {
				t.Error("reply does not use target repository's write token")
			}
			var in struct{ Body string }
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
				t.Error(err)
				http.Error(w, "body", http.StatusBadRequest)
				return
			}
			id := int64(35 + 10*len(posted))
			c := appComment(id, in.Body, 42)
			c.HTMLURL = makeComment(id, "").HTMLURL
			comments, posted = append(comments, c), append(posted, c)
			w.WriteHeader(http.StatusCreated)
			encode(c)
			return
		}
		if req.Method != http.MethodGet {
			t.Errorf("unexpected API method: %s %s", req.Method, req.URL)
		}
		switch path {
		case "":
			fmt.Fprint(w, `{"id":3}`)
		case "/issues/19":
			encode(github.Issue{Number: 19, Title: "Preserve the API", HTMLURL: thread, CommentCount: len(comments), Body: "See " + file})
		case "/issues/19/comments":
			encode(comments)
		case "/git/commits/" + testCommit:
			fmt.Fprintf(w, `{"sha":%q,"tree":{"sha":%q}}`, testCommit, testTree)
		case "/git/trees/" + testTree:
			fmt.Fprintf(w, `{"tree":[{"path":"example.go","mode":"100644","type":"blob","sha":%q,"size":8}]}`, testBlob)
		case "/git/blobs/" + testBlob:
			fmt.Fprintf(w, `{"encoding":"base64","size":8,"content":%q}`, base64.StdEncoding.EncodeToString([]byte("one\ntwo\n")))
		case "/issues/7":
			fmt.Fprint(w, `{"title":"Linked issue context","body":"Do not follow https://github.com/test/repo/issues/99"}`)
		case "/pulls/8":
			fmt.Fprint(w, `{"title":"Linked PR context"}`)
		case "/pulls/8/files":
			fmt.Fprint(w, `[{"filename":"example.go","patch":"-one\n+two"}]`)
		case "/issues/6":
			redirects++
			http.Redirect(w, req, "https://redirect.invalid/no-fetch", http.StatusFound)
		default:
			t.Errorf("unplanned API request (including nested or generated links): %s", req.URL)
			http.NotFound(w, req)
		}
	})

	key := t.TempDir() + "/key"
	if err := os.WriteFile(key, bytes.Repeat([]byte{1}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	auth, err := queue.LoadAuthenticator(key)
	if err != nil {
		t.Fatal(err)
	}
	var runs, resolves, published, acks int
	resolver := ReferenceResolver{GitHub: gh, Timeout: 8 * time.Second}
	c := Consumer{
		RepositoryID: 3, GitHubAppID: 42, SenderIDs: []int64{8}, GitHub: gh,
		ResolveSpec: func(ctx context.Context, input SpecInput) *ReferenceContext {
			resolves++
			return resolver.Resolve(ctx, input)
		},
		Spec: func(_ context.Context, delivery string, input SpecInput) (sandbox.Result, error) {
			runs++
			prompt, err := EncodeSpecPrompt(input)
			if err != nil {
				t.Fatal(err)
			}
			if input.Description.Text != "See "+file || len(input.Comments) < 2 || !strings.HasPrefix(input.Comments[0].Text, "Earlier decision") || !strings.HasPrefix(input.Comments[1].Text, "Later decision") {
				t.Fatalf("missing or misordered evidence: %s", prompt)
			}
			refs := input.References.Sources
			if delivery == "spec-1" {
				if input.Request.Text != first || len(input.Comments) != 2 || !strings.Contains(prompt, `"mode":"initial"`) {
					t.Fatalf("unexpected initial request: %s", prompt)
				}
				if len(refs) != 4 || len(refs[0].Excerpts) == 0 || len(refs[1].Excerpts) == 0 || len(refs[2].Excerpts) == 0 ||
					refs[0].Excerpts[0].Text != "two" || refs[0].Excerpts[0].URL != file || refs[1].Excerpts[0].Title != "Linked issue context" ||
					refs[2].Excerpts[0].Title != "Linked PR context" || !slices.Contains(refs[3].Notes, "redirect_refused") {
					t.Fatalf("unexpected reference evidence: %+v", refs)
				}
				return sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: summary}, nil
			}
			if input.Request.Text != second || len(input.Comments) != 3 || !strings.Contains(prompt, `"mode":"revision"`) || len(refs) != 4 {
				t.Fatalf("wrong revision evidence: %s", prompt)
			}
			mu.Lock()
			prior := posted[0]
			mu.Unlock()
			_, _, body, _ := parseSpecReply(prior.Body)
			if input.Baseline == nil || *input.Baseline != (SpecBaseline{URL: prior.HTMLURL, Text: body}) {
				t.Fatalf("wrong revision baseline: %+v", input.Baseline)
			}
			finalLine := body[strings.LastIndex(body, "\n")+1:]
			patch, err := json.Marshal(map[string][]map[string]string{"edits": {
				{"old": finalLine, "new": "## Revised acceptance criteria\n\nPreserve compatibility.\n\n" + finalLine},
			}})
			if err != nil {
				t.Fatal(err)
			}
			return sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: string(patch)}, nil
		},
		Publish: func(_ context.Context, _ []byte, attrs map[string]string) error {
			if attrs["type"] != SpecResultType {
				t.Fatalf("wrong result type: %v", attrs)
			}
			published++
			return nil
		},
	}
	messages := make(chan queue.Message, 1)
	handler := webhook.Handler([]byte(secret), func(_ context.Context, data []byte, attrs map[string]string) error {
		attrs[queue.SignatureAttribute] = auth.Signature(data) // broker boundary; Service signing also has its own integration test
		messages <- queue.Message{Data: data, Attributes: attrs, Ack: func() { acks++ }, Nack: func() { t.Fatal("unexpected retry") }}
		return nil
	})
	deliver := func(comment github.Comment, delivery string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"action": "created",
			"repository": map[string]any{"id": 3, "full_name": "test/repo"}, "issue": map[string]int{"number": 19},
			"installation": map[string]int{"id": 37}, "sender": map[string]any{"id": 8, "login": "maintainer"}, "comment": comment})
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
		req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
		req.Header.Set("X-GitHub-Event", "issue_comment")
		req.Header.Set("X-GitHub-Delivery", delivery)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("webhook rejected request: %d %s", w.Code, w.Body.String())
		}
		select {
		case message := <-messages:
			auth.Require(c.Handle)(t.Context(), message)
		default:
			t.Fatal("webhook did not publish a command")
		}
	}
	original := comments[2]
	deliver(original, "spec-1")
	revision := makeComment(40, "@pairwithmeai /spec "+second)
	mu.Lock()
	comments = append(comments, revision)
	mu.Unlock()
	deliver(revision, "spec-2")
	deliver(original, "spec-1")
	mu.Lock()
	defer mu.Unlock()
	if runs != 2 || resolves != 2 || published != 2 || acks != 3 || len(posted) != 2 || redirects != 2 || outside.Load() != 0 {
		t.Fatalf("runs=%d resolves=%d published=%d acks=%d posts=%d redirects=%d outside=%d", runs, resolves, published, acks, len(posted), redirects, outside.Load())
	}
	for i, comment := range posted {
		id, outcome, body, ok := parseSpecReply(comment.Body)
		if !ok || id != fmt.Sprintf("spec-%d", i+1) || outcome != sandbox.OutcomeDone || !strings.HasPrefix(body, "## Goal") {
			t.Fatalf("invalid GitHub reply: %s", comment.Body)
		}
		rendered := renderReplyHTML(t, body)
		for _, citation := range []string{file, issue, pull} {
			if !strings.Contains(rendered, `href="`+citation+`"`) {
				t.Fatalf("missing rendered citation %s: %s", citation, rendered)
			}
		}
	}
	_, _, originalBody, _ := parseSpecReply(posted[0].Body)
	_, _, revisedBody, _ := parseSpecReply(posted[1].Body)
	before, finalLine, _ := strings.Cut(originalBody, "\n\nComplexity")
	expected := before + "\n\n## Revised acceptance criteria\n\nPreserve compatibility\\.\n\nComplexity" + finalLine
	if revisedBody != expected {
		t.Fatalf("revised spec does not carry the original forward:\n%s\nwant:\n%s", revisedBody, expected)
	}
	run := implementationRun{appID: 42, d: events.GitHubCommandDetected{
		Repository: events.RepositoryRef{ID: 3, FullName: "test/repo"}, Target: events.TargetRef{Number: 19},
		Comment: events.CommentRef{ID: 50, CreatedAt: time.Unix(50, 0), Body: "/implement"},
	}}
	_, files, _ := run.inputs(github.Issue{HTMLURL: thread, CommentCount: len(comments)}, comments)
	if files["spec.md"] != revisedBody {
		t.Fatalf("implementation did not receive the complete revision: %q", files["spec.md"])
	}
}

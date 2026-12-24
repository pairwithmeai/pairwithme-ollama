package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/jbrisbin/pairwithme/internal/events"
)

func TestDetectCommand(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"@pairwithmeai /spec", "/spec"}, {"@pairwithmeai /implement the saved spec", "/implement"},
		{"<!-- pairwithme-result:abc -->\n@pairwithme /spec", ""}, {"please @pairwithmeai /review this PR", "/review"},
		{"(@PAIRWITHMEAI\n/SPEC)", "/spec"}, {"@pairwithmeai\t/review!", "/review"},
		{"@pairwithmeai /status", "/status"},
		{"(@PAIRWITHMEAI\n/STATUS)", "/status"},
		{"@pairwithmeai\t/status!", "/status"},
		{"@pairwithmeai /status show progress", "/status"},
		{"/status", ""}, {"@pairwithme /status", ""},
		{"@pairwithmeai /statuses", "/ask"},
		{"@pairwithmeai /status_extra", "/ask"},
		{"@pairwithmeai /status/other", "/ask"},
		{"@pairwithmeai /status-other", "/ask"},
		{"<!-- pairwithme-result:abc -->\n@pairwithmeai /status", ""},
		{"@pairwithmeai /implement", "/implement"},
		{"@pairwithmeai /cancel", "/cancel"}, {"/cancel", "/cancel"},
		{"@pairwithmeai /spec then @pairwithmeai /review", "/spec"},
		{"@pairwithmeai /unknown then @pairwithmeai /review", "/review"},
		{"", ""}, {"/spec", ""}, {"@pairwithme", ""}, {"@pairwithme-bot /spec", ""},
		{"@pairwithmeai /spec", "/spec"}, {"@pairwithmeai /review_extra", "/ask"}, {"@pairwithmeai /review/other", "/ask"},
		{"name@pairwithme /spec", ""}, {"@@pairwithme /spec", ""}, {"@pairwithme/spec", ""},
	} {
		t.Run(tc.body, func(t *testing.T) {
			if got := detectCommand(tc.body); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
func fixture(t *testing.T) issueCommentEvent {
	t.Helper()
	payload, err := os.ReadFile("../../testdata/webhooks/issue-comment.json")
	if err != nil {
		t.Fatal(err)
	}
	event, err := parseIssueComment(payload)
	if err != nil {
		t.Fatal(err)
	}
	return event
}
func TestParseIssueComment(t *testing.T) {
	event := fixture(t)
	if event.Repository.FullName != "example/demo" || event.Issue.Number != 1 || event.Comment.ID != 1001 || event.Installation == nil || event.Installation.ID != 12345 || event.Comment.User.Login != "developer" {
		t.Fatalf("incorrect metadata: %+v", event)
	}
	for _, payload := range []string{"{", "null", "[]", "{}", `{"action":1}`, `{} {}`, `{"action":"created","comment":{"body":12}}`} {
		if _, err := parseIssueComment([]byte(payload)); err == nil {
			t.Fatalf("accepted invalid payload: %s", payload)
		}
	}
	for _, mutate := range []func(*issueCommentEvent){
		func(e *issueCommentEvent) { e.Action = "" }, func(e *issueCommentEvent) { e.Repository.ID = 0 },
		func(e *issueCommentEvent) { e.Repository.FullName = "" }, func(e *issueCommentEvent) { e.Issue.Number = 0 },
		func(e *issueCommentEvent) { e.Comment.ID = 0 }, func(e *issueCommentEvent) { e.Comment.Body = nil },
	} {
		e := fixture(t)
		mutate(&e)
		payload, _ := json.Marshal(e)
		if _, err := parseIssueComment(payload); err == nil {
			t.Fatal("accepted incomplete payload")
		}
	}
}
func TestParseIssueCommentStatusEligibility(t *testing.T) {
	for _, action := range []string{"created", "edited", "deleted"} {
		for _, pr := range []bool{false, true} {
			e := fixture(t)
			e.Action = action
			body := "@pairwithmeai /status"
			e.Comment.Body = &body
			if pr {
				e.Issue.PullRequest = &struct{}{}
			}
			payload, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			_, err = parseIssueComment(payload)
			wantError := pr && action != "deleted"
			if (err != nil) != wantError {
				t.Fatalf("action=%s pr=%v: error=%v, want error=%v", action, pr, err, wantError)
			}
		}
	}
}

type recorder struct {
	events []cloudevents.Event
	attrs  []map[string]string
	err    error
}

func (r *recorder) publish(_ context.Context, data []byte, attrs map[string]string) error {
	if r.err != nil {
		return r.err
	}
	var e cloudevents.Event
	if err := json.Unmarshal(data, &e); err != nil {
		return err
	}
	r.events = append(r.events, e)
	r.attrs = append(r.attrs, attrs)
	return nil
}

func signedComment(t *testing.T, body string, mutate func(*issueCommentEvent)) []byte {
	t.Helper()
	e := fixture(t)
	e.Comment.Body = &body
	if mutate != nil {
		mutate(&e)
	}
	payload, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func send(h http.Handler, payload []byte, event, delivery, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/webhook", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", event)
	if delivery != "" {
		req.Header.Set("X-GitHub-Delivery", delivery)
	}
	req.Header.Set("X-Hub-Signature-256", sign(secret, string(payload)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestRequestsArePublished(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		mutate     func(*issueCommentEvent)
		command    events.Command
	}{
		{"question", "@pairwithmeai why does this fail?", nil, events.Ask},
		{"spec", "@pairwithmeai /spec keep it small", nil, events.Spec},
		{"implement", "@pairwithmeai /implement", nil, events.Implement},
		{"edited spec", "@pairwithmeai /spec", func(e *issueCommentEvent) { e.Action = "edited" }, events.Spec},
		{"review", "@pairwithmeai /review", func(e *issueCommentEvent) { e.Issue.PullRequest = &struct{}{} }, events.Review},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := new(recorder)
			w := send(Handler([]byte("secret"), rec.publish), signedComment(t, tc.body, tc.mutate), "issue_comment", "delivery-1", "secret")
			if w.Code != http.StatusAccepted || len(rec.events) != 1 {
				t.Fatalf("status=%d published=%d", w.Code, len(rec.events))
			}
			d, err := events.DecodeGitHubCommand(rec.events[0])
			if err != nil {
				t.Fatal(err)
			}
			if d.Command != tc.command || d.DeliveryID != "delivery-1" || d.Comment.Author != "developer" || d.InstallationID != 12345 {
				t.Fatalf("event %+v", d)
			}
			if strings.Contains(d.Comment.Body, "@pairwithmeai") || d.Comment.Body == "" {
				t.Fatalf("request text %q", d.Comment.Body)
			}
			if rec.attrs[0]["id"] != "delivery-1" || rec.attrs[0]["content-type"] != events.StructuredContentType {
				t.Fatalf("attributes %v", rec.attrs[0])
			}
		})
	}
}

func TestSpecEventPreservesMultilineGuidance(t *testing.T) {
	const body = "Explain `/spec` @pairwithmeai /SPEC briefly.\n\nInclude a migration."
	rec := new(recorder)
	w := send(Handler([]byte("secret"), rec.publish), signedComment(t, body, nil), "issue_comment", "delivery-1", "secret")
	if w.Code != http.StatusAccepted || len(rec.events) != 1 {
		t.Fatalf("status=%d published=%d", w.Code, len(rec.events))
	}
	d, err := events.DecodeGitHubCommand(rec.events[0])
	if err != nil || d.Command != events.Spec || d.Comment.Body != "/spec Explain `/spec`   briefly.\n\nInclude a migration." {
		t.Fatalf("unexpected spec event: %+v, err=%v", d, err)
	}
}

func TestImplementRequiresNewCommentAndPreservesGuidance(t *testing.T) {
	const body = "Explain `/implement` @pairwithmeai /IMPLEMENT briefly.\n\nAdd tests."
	rec := new(recorder)
	handler := Handler([]byte("secret"), rec.publish)
	w := send(handler, signedComment(t, body, func(e *issueCommentEvent) { e.Action = "edited" }), "issue_comment", "edited", "secret")
	if w.Code != http.StatusNoContent || len(rec.events) != 0 {
		t.Fatalf("edited implement: status=%d events=%d", w.Code, len(rec.events))
	}
	w = send(handler, signedComment(t, body, nil), "issue_comment", "created", "secret")
	if w.Code != http.StatusAccepted || len(rec.events) != 1 {
		t.Fatalf("new implement: status=%d events=%d", w.Code, len(rec.events))
	}
	d, err := events.DecodeGitHubCommand(rec.events[0])
	if err != nil || d.Command != events.Implement || d.Comment.Action != "created" || d.Comment.Body != "/implement Explain `/implement`   briefly.\n\nAdd tests." {
		t.Fatalf("unexpected implementation event: %+v, err=%v", d, err)
	}
}

func TestIssueCommentFixturePublishesCommandV2(t *testing.T) {
	payload, err := os.ReadFile("../../testdata/webhooks/issue-comment.json")
	if err != nil {
		t.Fatal(err)
	}
	const delivery = "local-unmarshal-001"
	rec := new(recorder)
	before := time.Now()
	w := send(Handler([]byte("secret"), rec.publish), payload, "issue_comment", delivery, "secret")
	if w.Code != http.StatusAccepted || len(rec.events) != 1 {
		t.Fatalf("status=%d published=%d", w.Code, len(rec.events))
	}
	e := rec.events[0]
	const commandType = "ai.pairwithme.github.command.detected.v2"
	if e.Type() != commandType || e.Source() != events.GitHubWebhookSource || e.ID() != delivery || e.Subject() != "repositories/100/issues/1" ||
		e.SpecVersion() != "1.0" || e.DataContentType() != "application/json" || e.Time().Before(before) || e.Time().After(time.Now()) {
		t.Fatalf("unexpected command envelope: %v", e.Context)
	}
	const expectedData = `{
		"delivery_id":"local-unmarshal-001", "installation_id":12345,
		"repository":{"id":100,"full_name":"example/demo"},
		"target":{"number":1,"is_pull_request":false},
		"comment":{"kind":"issue","id":1001,"url":"https://github.com/example/demo/issues/1#issuecomment-1001",
			"author":"developer","body":"/spec","created_at":"2026-10-16T18:05:00Z"},
		"sender":"developer","sender_user_id":101,"command":"/spec"
	}`
	var got, want map[string]any
	if err := e.DataAs(&got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expectedData), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected command data: %s", e.Data())
	}
	wantAttrs := map[string]string{"type": commandType, "source": events.GitHubWebhookSource, "id": delivery, "specversion": "1.0", "content-type": events.StructuredContentType}
	if !reflect.DeepEqual(rec.attrs[0], wantAttrs) {
		t.Fatalf("attributes = %v, want %v", rec.attrs[0], wantAttrs)
	}
}

func TestIssueCommentRequiresInstallation(t *testing.T) {
	assertCommentRequiresInstallation(t, "issue_comment", `"issue":{"number":7}`)
}

func assertCommentRequiresInstallation(t *testing.T, event, thread string) {
	t.Helper()
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	for _, tc := range []struct{ name, installation string }{
		{"omitted", ""}, {"zero", `,"installation":{"id":0}`}, {"negative", `,"installation":{"id":-1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			body := `{"action":"created","repository":{"id":5,"full_name":"o/r"},` + thread + `,"comment":{"id":3,"body":"@pairwithmeai /spec","html_url":"https://github.com/o/r/pull/7#c3","user":{"login":"dev"}},"sender":{"login":"dev"}` + tc.installation + `}`
			rec := new(recorder)
			w := send(Handler([]byte("secret"), rec.publish), []byte(body), event, "delivery", "secret")
			if w.Code != http.StatusNoContent || len(rec.events) != 0 || !strings.Contains(logs.String(), `"reason":"installation id required"`) {
				t.Fatalf("status=%d published=%d logs=%s", w.Code, len(rec.events), logs.String())
			}
		})
	}
}

func TestIgnoredDeliveriesAreNotPublished(t *testing.T) {
	for _, tc := range []struct {
		name, body, event string
		mutate            func(*issueCommentEvent)
	}{
		{"no mention", "just a comment", "issue_comment", nil},
		{"our own result", "<!-- pairwithme-result:x -->\n@pairwithmeai /spec", "issue_comment", nil},
		{"our own typed spec", "<!-- pairwithme-spec:v1 outcome=done delivery=x -->\n\n@pairwithmeai /spec", "issue_comment", nil},
		{"deleted", "@pairwithmeai /spec", "issue_comment", func(e *issueCommentEvent) { e.Action = "deleted" }},
		{"other event", "@pairwithmeai /spec", "issues", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := new(recorder)
			w := send(Handler([]byte("secret"), rec.publish), signedComment(t, tc.body, tc.mutate), tc.event, "delivery-1", "secret")
			if w.Code != http.StatusNoContent || len(rec.events) != 0 {
				t.Fatalf("status=%d published=%d", w.Code, len(rec.events))
			}
		})
	}
}

func TestPublishFailuresAndBadDeliveries(t *testing.T) {
	payload := signedComment(t, "@pairwithmeai /spec", nil)
	rec := &recorder{err: errors.New("pubsub down")}
	if w := send(Handler([]byte("secret"), rec.publish), payload, "issue_comment", "d", "secret"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("publish failure status=%d", w.Code)
	}
	rec = new(recorder)
	if w := send(Handler([]byte("secret"), rec.publish), payload, "issue_comment", "", "secret"); w.Code != http.StatusBadRequest || len(rec.events) != 0 {
		t.Fatalf("missing delivery status=%d", w.Code)
	}
	if w := send(Handler([]byte("secret"), rec.publish), payload, "issue_comment", "d", "wrong"); w.Code != http.StatusUnauthorized || len(rec.events) != 0 {
		t.Fatalf("bad signature status=%d", w.Code)
	}
	if w := send(Handler([]byte("secret"), rec.publish), []byte("invalid-json"), "issue_comment", "d", "secret"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid json status=%d", w.Code)
	}
}

func TestHandlerLogsNoCommentBody(t *testing.T) {
	old := slog.Default()
	defer slog.SetDefault(old)
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	rec := new(recorder)
	send(Handler([]byte("secret"), rec.publish), signedComment(t, "@pairwithmeai private words", nil), "issue_comment", "d", "secret")
	if !strings.Contains(logs.String(), `"command":"/ask"`) || strings.Contains(logs.String(), "private words") {
		t.Fatalf("logs: %s", logs.String())
	}
}

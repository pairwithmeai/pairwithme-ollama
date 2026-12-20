package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/jbrisbin/pairwithme/internal/events"
)

func TestReviewCommentRequiresInstallation(t *testing.T) {
	assertCommentRequiresInstallation(t, "pull_request_review_comment", `"pull_request":{"number":7}`)
}

func TestCommentOrigins(t *testing.T) {
	for _, tc := range []struct {
		event, thread, kind string
		pr                  bool
	}{
		{"issue_comment", `"issue":{"number":7}`, "issue", false},
		{"issue_comment", `"issue":{"number":7,"pull_request":{}}`, "issue", true},
		{"pull_request_review_comment", `"pull_request":{"number":7}`, "review", true},
	} {
		t.Run(tc.event+tc.thread, func(t *testing.T) {
			for _, action := range []string{"created", "edited", "deleted"} {
				body := fmt.Sprintf(`{"action":%q,"repository":{"id":5,"full_name":"o/r"},%s,"comment":{"id":3,"body":"@pairwithmeai /spec please","html_url":"https://github.com/o/r/pull/7#discussion_r3","user":{"login":"dev"}},"sender":{"login":"dev"},"installation":{"id":1}}`, action, tc.thread)
				calls := 0
				handler := githubHandler([]byte("secret"), func(_ context.Context, data []byte, _ map[string]string) error {
					calls++
					var e cloudevents.Event
					if err := json.Unmarshal(data, &e); err != nil {
						t.Fatal(err)
					}
					inv, err := events.DecodeGitHubCommand(e)
					if err != nil || inv.InstallationID != 1 || inv.Command != events.Spec || inv.Comment.Kind != tc.kind || inv.Target.Number != 7 || inv.Target.IsPullRequest != tc.pr || inv.Comment.ID != 3 || inv.Comment.Author != "dev" || inv.Comment.Body != "/spec please" {
						t.Fatalf("%+v %v", inv, err)
					}
					return nil
				}, time.Second)
				req := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
				req.Header.Set("X-Hub-Signature-256", sign("secret", body))
				req.Header.Set("X-GitHub-Event", tc.event)
				req.Header.Set("X-GitHub-Delivery", "delivery")
				w := httptest.NewRecorder()
				handler(w, req)
				want := 202
				if action == "deleted" {
					want = 204
				}
				if w.Code != want || (action != "deleted" && calls != 1) {
					t.Fatalf("%d %s calls=%d", w.Code, w.Body.String(), calls)
				}
			}
		})
	}
}

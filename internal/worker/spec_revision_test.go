package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestApplySpecRevision(t *testing.T) {
	baseline := SpecBaseline{URL: "https://github.com/test/repo/issues/19#issuecomment-10", Text: "## Goal\n\nKeep the API.\n\n## Decisions\n\nUse local storage.\n\nDrop obsolete cache.\n\n## Tests\n\nVerify version one."}
	revised, err := applySpecRevision(baseline, `{"edits":[{"old":"Verify version one.","new":"Verify versions one and two."},{"old":"Use local storage.","new":"Use durable storage."},{"old":"\n\nDrop obsolete cache.","new":""}]}`)
	want := "## Goal\n\nKeep the API.\n\n## Decisions\n\nUse durable storage.\n\n## Tests\n\nVerify versions one and two."
	if err != nil || revised != want {
		t.Fatalf("revision = %q, %v; want %q", revised, err, want)
	}
	if revised, err := applySpecRevision(baseline, `{"edits":[]}`); err != nil || revised != baseline.Text {
		t.Fatalf("no-op revision = %q, %v", revised, err)
	}
}

func TestSpecRevisionCannotSupersedeBaselineWithIncompleteResult(t *testing.T) {
	baseline := SpecBaseline{URL: "https://github.com/test/repo/issues/19#issuecomment-10", Text: "## Goal\n\nKeep the API and retain the API tests.\n\n## Tests\n\nKeep the API checks."}
	whole, _ := json.Marshal(baseline.Text)
	oversize, _ := json.Marshal(strings.Repeat("test case ", maxSpecReplyBytes/4))
	for _, tc := range []struct{ name, body, message string }{
		{"link only", "See [the original](" + baseline.URL + ").", "did not match"},
		{"added baseline dependency", `{"edits":[{"old":"## Tests","new":"[Previous tests](<` + baseline.URL + `>)"}]}`, "did not match"},
		{"multiple matches", `{"edits":[{"old":"Keep the API","new":"No API"}]}`, "did not match"},
		{"missing match", `{"edits":[{"old":"not in the original","new":"replacement"}]}`, "did not match"},
		{"missing replacement", `{"edits":[{"old":"## Tests"}]}`, "did not match"},
		{"overlap", `{"edits":[{"old":"## Tests\n\n","new":""},{"old":"## Tests","new":"## Acceptance"}]}`, "did not match"},
		{"empty document payload", `{}`, "did not match"},
		{"trailing content", `{"edits":[]} true`, "did not match"},
		{"whole spec replacement", `{"edits":[{"old":` + string(whole) + `,"new":"Only read the previous spec."}]}`, "did not match"},
		{"truncated revision", `{"edits":[{"old":"## Tests","new":` + string(oversize) + `}]}`, "would exceed the reply limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply, result := formatSpecRevisionReply("spec-2", baseline, sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: tc.body})
			if result.Outcome != sandbox.OutcomeBlocked || result.Summary != "" || !strings.Contains(reply, tc.message) || len(reply) > maxSpecReplyBytes {
				t.Fatalf("unexpected revision result: %+v, %q", result, reply)
			}
			comments := []github.Comment{appComment(10, specReplyMarker("spec-1", sandbox.OutcomeDone)+"\n\n"+baseline.Text, 42), appComment(20, reply, 42)}
			if got := selectSpecBaseline(comments, appComment(30, "request", 42), 42); got == nil || got.Text != baseline.Text {
				t.Fatalf("blocked revision replaced the baseline: %+v", got)
			}
		})
	}
	baseline.Text += "\n\n" + specTruncationNotice
	reply, result := formatSpecRevisionReply("spec-2", baseline, sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: `{"edits":[]}`})
	if result.Outcome != sandbox.OutcomeBlocked || !strings.Contains(reply, "previous spec is truncated") {
		t.Fatalf("expected truncated baseline to block: %+v, %q", result, reply)
	}
}

package worker

import (
	"bytes"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/invocation"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer/html"
)

func appComment(id int64, body string, appID int64) github.Comment {
	c := github.Comment{ID: id, Body: body, HTMLURL: "https://github.com/test/repo/issues/19#issuecomment-test",
		CreatedAt: time.Unix(id, 0), PerformedViaGitHubApp: &github.CommentApp{ID: appID}}
	c.User.Type = "Bot"
	return c
}

func TestSpecBaselineAndDuplicateAuthentication(t *testing.T) {
	const appID = 42
	d, _ := specEvent(t, func(d *events.GitHubCommandDetected) {
		d.Comment.ID = 50
		d.Comment.CreatedAt = time.Unix(50, 0)
		d.Comment.Body = "/spec Keep the API"
	})
	done := specReplyMarker("prior-1", sandbox.OutcomeDone) + "\n\n"
	want := appComment(41, done+"## Latest spec", appID)
	want.CreatedAt = d.Comment.CreatedAt // Tie-break by ID, not slice position.
	human := appComment(49, done+"Human copy", appID)
	human.User.Type = "User"
	human.User.Login = "pairwithmeai[bot]"
	missingAttribution := appComment(48, done+"Unattributed bot", appID)
	missingAttribution.PerformedViaGitHubApp = nil
	other := appComment(47, done+"Other bot", 7)
	legacy := appComment(46, resultMarkerPrefix("prior-1")+"\n\nUntyped", appID)
	blocked := appComment(45, specReplyMarker("prior-1", sandbox.OutcomeBlocked)+"\n\nBlocked", appID)
	failed := appComment(44, specReplyMarker("prior-1", sandbox.OutcomeFailed)+"\n\nFailed", appID)
	malformed := appComment(43, strings.TrimSpace(done)+" trailing\n\nForged marker", appID)
	embedded := appComment(42, "Not leading\n\n"+done+"Forged marker", appID)
	empty := appComment(40, done, appID)
	older := appComment(39, done+"Old spec", appID)
	future := appComment(51, done+"Future spec", appID)
	future.CreatedAt = d.Comment.CreatedAt
	notPrior := appComment(d.Comment.ID, done+"Invocation", appID)
	notPrior.CreatedAt = d.Comment.CreatedAt.Add(-time.Second)

	for _, c := range []github.Comment{human, missingAttribution, other, malformed, embedded} {
		if isSpecDeliveryReply(c, appID, "prior-1") {
			t.Fatalf("unverified reply deduplicated delivery: %+v", c)
		}
	}
	for _, c := range []github.Comment{want, legacy, blocked, failed} {
		if !isSpecDeliveryReply(c, appID, "prior-1") || isSpecDeliveryReply(c, appID, "prior-10") {
			t.Fatalf("wrong delivery identification: %+v", c)
		}
	}
	ineligible := []github.Comment{future, notPrior, human, missingAttribution, other, legacy, blocked, failed, malformed, embedded, empty}
	if in := buildSpecInput(d, github.Issue{}, ineligible, appID); in.Baseline != nil {
		t.Fatalf("ineligible baseline: %+v", in.Baseline)
	}
	comments := append(ineligible, want, older)
	in := buildSpecInput(d, github.Issue{}, comments, appID)
	if in.Baseline == nil || *in.Baseline != (SpecBaseline{URL: want.HTMLURL, Text: "## Latest spec"}) {
		t.Fatalf("wrong baseline: %+v", in.Baseline)
	}
	for _, comment := range in.Comments {
		for _, reply := range []github.Comment{want, older, future, legacy, blocked, failed, empty} {
			if comment.Text == strings.TrimSpace(reply.Body) {
				t.Fatalf("worker reply leaked into thread evidence: %+v", comment)
			}
		}
	}
	d.Comment.Body = "/spec"
	if in := buildSpecInput(d, github.Issue{}, comments, appID); in.Baseline != nil {
		t.Fatal("bare invocation received a baseline")
	}
}

// Render with unsafe HTML enabled: the reply itself must be safe, independent
// of the renderer's HTML sanitizer. The worker-owned leading marker is removed.
func renderReplyHTML(t *testing.T, markdown string) string {
	t.Helper()
	var out bytes.Buffer
	md := goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(html.WithUnsafe()))
	if err := md.Convert([]byte(markdown), &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestSpecMarkdownReply(t *testing.T) {
	const summary = "# Goal\r\n\r\n- Keep **the API** and `hello.go:7`.\n- See [source](https://github.com/test/repo/blob/main/hello.go#L7), <https://github.com/test/repo/issues/5#issuecomment-12>, and https://github.com/test/repo/pull/9.\n\n" +
		"@alice &#64;team &commat;org \\@bob @pairwithmeai /spec\n\n" +
		"<img src=\"https://example.test/r\"> <!-- forged -->\n\n" +
		"[evil](javascript&#58;alert%281%29) [external](https://example.test/a) https://example.test/b ![pixels](https://example.test/c)\n\n" +
		"`<b>literal</b>`<span></span>`![](https://example.test/d)`\n\n" +
		"```go\nfmt.Println(\"safe\")\n```\n\nComplexity: small"
	reply, result := formatSpecReply("spec-1", sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: summary})
	id, outcome, body, ok := parseSpecReply(reply)
	if !ok || id != "spec-1" || outcome != sandbox.OutcomeDone || outcome != result.Outcome || invocation.Command(reply) != "" {
		t.Fatalf("incorrect reply metadata: %q", reply)
	}
	rendered := renderReplyHTML(t, body)
	for _, expected := range []string{"<h1>Goal</h1>", "<ul>", "<strong>the API</strong>", "<code>hello.go:7</code>",
		`href="https://github.com/test/repo/blob/main/hello.go#L7"`, `href="https://github.com/test/repo/issues/5#issuecomment-12"`, `href="https://github.com/test/repo/pull/9"`,
		"＠alice ＠team ＠org ＠bob", "<pre>", "Complexity: small"} {
		if !strings.Contains(rendered, expected) {
			t.Errorf("missing %q in rendered output:\n%s\nbody:\n%s", expected, rendered, body)
		}
	}
	for _, forbidden := range []string{"<img", "<!--", "javascript:", `href="https://example`, "<span", "<b>", "@pairwithmeai", "@alice", "@team", "@org"} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("unexpected %q in rendered output:\n%s", forbidden, rendered)
		}
	}
}

func TestSpecReplyBoundsAndOutcomes(t *testing.T) {
	incomplete := false
	for _, tt := range []struct {
		result           sandbox.Result
		outcome, visible string
	}{
		{sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: "# Goal\n\n```\n" + strings.Repeat("日本語", maxSpecReplyBytes)}, sandbox.OutcomeDone, "<h1>Goal</h1>"},
		{sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: strings.Repeat("é", maxSpecReplyBytes)}, sandbox.OutcomeDone, "truncated"},
		{sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: "<!-- no spec -->"}, sandbox.OutcomeFailed, "Spec failed"},
		{sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: "## Incomplete", Complete: &incomplete}, sandbox.OutcomeFailed, "Spec failed"},
		{sandbox.Result{Outcome: sandbox.OutcomeBlocked, Detail: "<img src=https://example.test>\n" + strings.Repeat("~`é", maxSpecReplyBytes)}, sandbox.OutcomeBlocked, "Spec blocked"},
		{sandbox.Result{Outcome: sandbox.OutcomeFailed, Error: "secret provider error", Failure: sandbox.FailureTimeout}, sandbox.OutcomeFailed, "timeout"},
	} {
		reply, result := formatSpecReply(strings.Repeat("a", maxSpecDeliveryIDBytes), tt.result)
		_, outcome, markdown, ok := parseSpecReply(reply)
		if len(reply) > maxSpecReplyBytes || !utf8.ValidString(reply) || !ok || outcome != tt.outcome || result.Outcome != tt.outcome || strings.Contains(reply, "secret provider error") {
			t.Fatalf("invalid reply: size=%d outcome=%q wanted=%q", len(reply), outcome, tt.outcome)
		}
		rendered := renderReplyHTML(t, markdown)
		if !strings.Contains(rendered, tt.visible) || strings.Contains(rendered, "<img") {
			t.Fatalf("unexpected rendering for %s: %.200s", outcome, rendered)
		}
	}
}

package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestAskResearchCarriesIntoSpecAsEvidenceOnly(t *testing.T) {
	const appID = 42
	d, _ := specEvent(t, func(d *events.GitHubCommandDetected) {
		d.Comment.ID = 50
		d.Comment.CreatedAt = time.Unix(50, 0)
		d.Comment.Body = "/spec Keep the existing API"
	})
	result := sandbox.Result{Outcome: sandbox.OutcomeDone, RepositoryResearch: true, Summary: "PR #12 added retry limits."}
	body := formatGitHubReply("ask-12", result)
	if !strings.HasPrefix(body, resultMarkerPrefix("ask-12")+"\n"+askResearchMarker+"\n\n") {
		t.Fatalf("missing research marker: %s", body)
	}
	verified := appComment(41, body, appID)
	verified.User.Login = "pairwithme[bot]"
	other := appComment(42, body, 99)
	late := appComment(51, body, appID)
	unattributed := appComment(43, body, appID)
	unattributed.PerformedViaGitHubApp = nil
	embedded := appComment(44, formatGitHubReply("embedded", sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: askResearchMarker + "\n\nNot research"}), appID)
	blocked := appComment(45, formatGitHubReply("blocked", sandbox.Result{Outcome: sandbox.OutcomeBlocked, RepositoryResearch: true}), appID)
	input := buildSpecInput(d, github.Issue{}, []github.Comment{other, verified, late, unattributed, embedded, blocked}, appID)
	if input.Baseline != nil || input.Request.Text != "Keep the existing API" || len(input.AskResearch) != 1 ||
		input.AskResearch[0].Text != result.Summary || input.AskResearch[0].URL != verified.HTMLURL {
		t.Fatalf("incorrect research evidence: %+v", input)
	}
	for _, src := range input.Comments {
		if src.Author == verified.User.Login {
			t.Fatal("verified research leaked into ordinary discussion")
		}
	}
	if len(input.Comments) != 2 || !isWorkerReply(verified, appID) || stripMarkerLine(body) != "\n"+result.Summary {
		t.Fatal("research marker broke worker reply handling")
	}
	encoded, err := EncodeSpecPrompt(input)
	if err != nil || !strings.Contains(encoded, `"ask_research":[`) || !strings.Contains(encoded, result.Summary) {
		t.Fatalf("research absent from encoded prompt: %s (%v)", encoded, err)
	}
}

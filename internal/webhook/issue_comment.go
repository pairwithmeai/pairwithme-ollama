package webhook

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jbrisbin/pairwithme/internal/invocation"
)

type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

type issueCommentEvent struct {
	Action     string `json:"action"`
	Repository struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	} `json:"repository"`
	Issue struct {
		Number      int64     `json:"number"`
		PullRequest *struct{} `json:"pull_request"`
	} `json:"issue"`
	Comment struct {
		ID        int64      `json:"id"`
		Body      *string    `json:"body"`
		HTMLURL   string     `json:"html_url"`
		User      githubUser `json:"user"`
		CreatedAt time.Time  `json:"created_at"`
	} `json:"comment"`
	Installation *struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Sender githubUser `json:"sender"`
}

func parseIssueComment(payload []byte) (issueCommentEvent, error) {
	var event issueCommentEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return event, fmt.Errorf("invalid issue_comment JSON")
	}
	if strings.TrimSpace(event.Action) == "" || event.Repository.ID <= 0 || strings.TrimSpace(event.Repository.FullName) == "" || event.Issue.Number <= 0 || event.Comment.ID <= 0 || event.Comment.Body == nil {
		return event, fmt.Errorf("issue_comment requires action, repository id/full_name, issue number, and comment id/body")
	}
	// Status is issue-only. Reject it at the parsing boundary so the handler
	// cannot enqueue a status request for a pull request. Other commands and
	// ignored actions retain their existing eligibility rules.
	if (event.Action == "created" || event.Action == "edited") && event.Issue.PullRequest != nil && detectCommand(*event.Comment.Body) == "/status" {
		return event, fmt.Errorf("status requires an issue, not a pull request")
	}
	return event, nil
}

// Mentions accept natural-language requests; explicit commands retain role selection.
func detectCommand(body string) string { return invocation.Command(body) }

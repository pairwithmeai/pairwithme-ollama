package webhook

import "encoding/json"

// Review comments share the issue-comment metadata, but identify their thread
// through pull_request.number. Normalize before applying the common validation.
func parseComment(payload []byte, kind string) (issueCommentEvent, error) {
	if kind != "review" {
		return parseIssueComment(payload)
	}
	var e struct {
		issueCommentEvent
		PullRequest struct {
			Number int64 `json:"number"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(payload, &e); err != nil {
		return issueCommentEvent{}, err
	}
	e.Issue.Number = e.PullRequest.Number
	e.Issue.PullRequest = &struct{}{}
	normalized, err := json.Marshal(e.issueCommentEvent)
	if err != nil {
		return issueCommentEvent{}, err
	}
	return parseIssueComment(normalized)
}

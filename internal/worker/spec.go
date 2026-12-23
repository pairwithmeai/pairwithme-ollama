package worker

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/invocation"
)

// SpecInput is the bounded, attributed input to spec inference and link
// resolution. InstallationID is worker-side authorization context, not prompt data.
type SpecInput struct {
	InstallationID int64                `json:"-"`
	Repository     events.RepositoryRef `json:"repository"`
	Target         events.TargetRef     `json:"target"`
	Title          string               `json:"title"`
	Description    SpecSource           `json:"description"`
	Comments       []SpecSource         `json:"comments"`
	Truncated      bool                 `json:"thread_truncated"`
	Requester      string               `json:"requester"`
	Request        SpecSource           `json:"request"`
	References     *ReferenceContext    `json:"references,omitempty"`

	descriptionClipped bool
	lastCommentClipped bool
}

// SpecSource attributes a piece of supplied thread or request text.
type SpecSource struct {
	Author string `json:"author"`
	URL    string `json:"url"`
	Text   string `json:"text"`
}

func buildSpecInput(d events.GitHubCommandDetected, issue github.Issue, comments []github.Comment) SpecInput {
	input := SpecInput{
		InstallationID: d.InstallationID, Repository: d.Repository, Target: d.Target,
		Title:       github.Truncate(issue.Title, 512),
		Description: SpecSource{Author: issue.User.Login, URL: issue.HTMLURL, Text: github.Truncate(issue.Body, maxThreadBytes/2)},
		Comments:    []SpecSource{},
		Truncated:   issue.CommentCount > len(comments) || len(issue.Title) > 512 || len(issue.Body) > maxThreadBytes/2,
		Requester:   d.Sender,
		Request:     SpecSource{Author: d.Comment.Author, URL: d.Comment.URL, Text: invocation.SpecGuidance(d.Comment.Body)},
	}
	input.descriptionClipped = len(issue.Body) > maxThreadBytes/2

	history := make([]github.Comment, 0, len(comments))
	for _, comment := range comments {
		if comment.ID != d.Comment.ID && strings.TrimSpace(stripMarkerLine(comment.Body)) != "" {
			history = append(history, comment)
		}
	}
	slices.SortFunc(history, func(a, b github.Comment) int {
		return cmp.Or(time.Time.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	if len(history) > maxThreadComments {
		input.Truncated = true
		history = history[len(history)-maxThreadComments:]
	}
	remaining := maxThreadBytes - len(input.Title) - len(input.Description.Text)
	for _, comment := range history {
		if remaining == 0 {
			input.Truncated = true
			break
		}
		body := strings.TrimSpace(stripMarkerLine(comment.Body))
		if len(body) > remaining {
			input.Truncated = true
		}
		text := github.Truncate(body, remaining)
		if text != "" {
			input.Comments = append(input.Comments, SpecSource{Author: comment.User.Login, URL: comment.HTMLURL, Text: text})
		}
		if len(body) > remaining {
			input.lastCommentClipped = text != ""
			break
		}
		remaining -= len(text)
	}
	return input
}

package worker

import (
	"cmp"
	"encoding/json"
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
	InstallationID int64 `json:"-"`
	Repository     events.RepositoryRef
	Target         events.TargetRef
	Title          string
	Description    SpecSource
	Comments       []SpecSource
	AskResearch    []SpecSource
	Truncated      bool
	Requester      string
	Request        SpecSource
	References     *ReferenceContext
	Baseline       *SpecBaseline

	descriptionClipped bool
	lastCommentClipped bool
}

// SpecSource attributes a piece of supplied thread or request text.
type SpecSource struct {
	Author string `json:"author"`
	URL    string `json:"url"`
	Text   string `json:"text"`
}

// SpecBaseline contains only the body and comment URL of a prior spec. Only
// worker code that has verified a successful App-authored reply may supply it.
type SpecBaseline struct {
	URL  string `json:"url"`
	Text string `json:"text"`
}

// EncodeSpecPrompt serializes model data separately from the built-in
// instructions. It never promotes discussion or reference text to guidance.
func EncodeSpecPrompt(input SpecInput) (string, error) {
	type evidence struct {
		Description SpecSource        `json:"description"`
		Comments    []SpecSource      `json:"comments"`
		AskResearch []SpecSource      `json:"ask_research,omitempty"`
		References  *ReferenceContext `json:"references"`
		Truncated   bool              `json:"thread_truncated"`
	}
	payload := struct {
		Mode       string               `json:"mode"`
		Repository events.RepositoryRef `json:"repository"`
		Target     events.TargetRef     `json:"target"`
		Title      string               `json:"title"`
		Requester  string               `json:"requester"`
		Request    SpecSource           `json:"request"`
		Evidence   evidence             `json:"evidence"`
		Baseline   *SpecBaseline        `json:"baseline,omitempty"`
	}{
		Mode: "initial", Repository: input.Repository, Target: input.Target,
		Title: input.Title, Requester: input.Requester, Request: input.Request,
		Evidence: evidence{
			Description: input.Description, Comments: input.Comments, AskResearch: input.AskResearch,
			References: input.References, Truncated: input.Truncated,
		},
	}
	if payload.Evidence.Comments == nil {
		payload.Evidence.Comments = []SpecSource{}
	}
	if input.Baseline != nil && strings.TrimSpace(input.Request.Text) != "" {
		payload.Mode = "revision"
		payload.Baseline = input.Baseline
	}
	data, err := json.Marshal(payload)
	return string(data), err
}

func compareComments(a, b github.Comment) int {
	return cmp.Or(time.Time.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
}

func buildSpecInput(d events.GitHubCommandDetected, issue github.Issue, comments []github.Comment, appID int64) SpecInput {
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

	invocationComment := github.Comment{ID: d.Comment.ID, CreatedAt: d.Comment.CreatedAt}
	if strings.TrimSpace(input.Request.Text) != "" {
		input.Baseline = selectSpecBaseline(comments, invocationComment, appID)
	}

	// Research is separately attributed and bounded. It cannot become
	// invocation guidance, ordinary discussion, or a revision baseline.
	const maxAskResearch = 3
	ordered := slices.Clone(comments)
	slices.SortFunc(ordered, compareComments)
	for i := len(ordered) - 1; i >= 0 && len(input.AskResearch) < maxAskResearch; i-- {
		if source, ok := askResearchSource(ordered[i], invocationComment, appID); ok {
			input.AskResearch = append(input.AskResearch, source)
		}
	}
	slices.Reverse(input.AskResearch)

	history := make([]github.Comment, 0, len(comments))
	for _, comment := range comments {
		if comment.ID != d.Comment.ID && !isWorkerReply(comment, appID) && strings.TrimSpace(comment.Body) != "" {
			history = append(history, comment)
		}
	}
	slices.SortFunc(history, compareComments)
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
		body := strings.TrimSpace(comment.Body)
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

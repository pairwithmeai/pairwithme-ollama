// Package worker consumes trusted webhook events and dispatches sandbox tasks.
package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

var deliveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)*$`)

const (
	ResultType     = "ai.pairwithme.sandbox.ask.completed.v1"
	SpecResultType = "ai.pairwithme.sandbox.spec.completed.v1"
)

const (
	maxThreadComments = 50
	maxThreadBytes    = 32 << 10
)

// GitHubClient fetches issue thread context and posts replies.
type GitHubClient interface {
	Issue(ctx context.Context, installationID int64, repo string, number int64) (github.Issue, error)
	Comments(ctx context.Context, installationID int64, repo string, number int64, max int) ([]github.Comment, error)
	RecentComments(ctx context.Context, installationID int64, repo string, number int64, count, limit int) ([]github.Comment, error)
	CreateComment(ctx context.Context, installationID int64, repo string, number int64, body string) (int64, error)
}

// Consumer runs enabled commands for a configured repository and sender IDs.
// It acknowledges requests only after their GitHub reply and optional result
// event are durably published.
type Consumer struct {
	RepositoryID int64
	GitHubAppID  int64
	SenderIDs    []int64
	GitHub       GitHubClient
	Ask          func(ctx context.Context, id, question string) (sandbox.Result, error)
	Spec         func(ctx context.Context, id string, input SpecInput) (sandbox.Result, error)
	ResolveSpec  func(ctx context.Context, input SpecInput) *ReferenceContext
	Implement    *Implementation
	Publish      func(context.Context, []byte, map[string]string) error
}

func (c Consumer) Handle(ctx context.Context, message queue.Message) {
	var event cloudevents.Event
	if err := json.Unmarshal(message.Data, &event); err != nil || event.Type() != events.GitHubCommandDetectedV2 || event.Source() != events.GitHubWebhookSource {
		message.Ack()
		return
	}
	d, err := events.DecodeGitHubCommand(event)
	if err != nil || !deliveryIDPattern.MatchString(d.DeliveryID) || d.Repository.ID != c.RepositoryID || !slices.Contains(c.SenderIDs, d.SenderUserID) || len(d.Comment.Body) > 64<<10 {
		message.Ack()
		return
	}
	switch d.Command {
	case events.Implement:
		c.handleImplement(ctx, message, d)
		return
	case events.Ask:
		if strings.TrimSpace(d.Comment.Body) == "" {
			message.Ack()
			return
		}
	case events.Spec:
		// Inline review comments are not part of the issue conversation.
		if d.Comment.Kind == "review" || len(d.DeliveryID) > maxSpecDeliveryIDBytes {
			message.Ack()
			return
		}
		if c.GitHub == nil || c.Spec == nil || c.GitHubAppID <= 0 {
			slog.ErrorContext(ctx, "spec dispatch is not configured", "message_id", message.ID)
			message.Nack()
			return
		}
	default:
		message.Ack()
		return
	}

	prompt := d.Comment.Body
	var specInput SpecInput
	if c.GitHub != nil {
		issue, err := c.GitHub.Issue(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number)
		if err != nil {
			slog.WarnContext(ctx, "github issue fetch failed; will retry", "message_id", message.ID, "error", err)
			message.Nack()
			return
		}
		var comments []github.Comment
		if d.Command == events.Spec {
			// Leave room to exclude the invoking comment and detect overflow.
			comments, err = c.GitHub.RecentComments(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number, issue.CommentCount, maxThreadComments+2)
		} else {
			comments, err = c.GitHub.Comments(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number, maxThreadComments)
		}
		if err != nil {
			slog.WarnContext(ctx, "github comments fetch failed; will retry", "message_id", message.ID, "error", err)
			message.Nack()
			return
		}
		for _, comment := range comments {
			duplicate := false
			if d.Command == events.Spec {
				duplicate = isSpecDeliveryReply(comment, c.GitHubAppID, d.DeliveryID)
			} else {
				duplicate = strings.HasPrefix(comment.Body, resultMarkerPrefix(d.DeliveryID))
			}
			if duplicate {
				slog.InfoContext(ctx, "duplicate delivery already answered on GitHub", "delivery_id", d.DeliveryID)
				message.Ack()
				return
			}
		}
		if d.Command == events.Spec {
			specInput = buildSpecInput(d, issue, comments, c.GitHubAppID)
		} else {
			prompt = buildAskPrompt(issue, comments, d.Comment.ID, d.Comment.Body)
		}
	}

	var result sandbox.Result
	if d.Command == events.Spec {
		if c.ResolveSpec != nil {
			specInput.References = c.ResolveSpec(ctx, specInput)
		}
		result, err = c.Spec(ctx, d.DeliveryID, specInput)
	} else {
		result, err = c.Ask(ctx, d.DeliveryID, prompt)
	}
	if err != nil {
		slog.WarnContext(ctx, "sandbox request will retry", "message_id", message.ID, "error", err)
		message.Nack()
		return
	}

	if c.GitHub != nil {
		var reply string
		if d.Command == events.Spec {
			if specInput.Baseline != nil {
				reply, result = formatSpecRevisionReply(d.DeliveryID, *specInput.Baseline, result)
			} else {
				reply, result = formatSpecReply(d.DeliveryID, result)
			}
		} else {
			reply = formatGitHubReply(d.DeliveryID, result)
		}
		if _, err := c.GitHub.CreateComment(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number, reply); err != nil {
			slog.WarnContext(ctx, "github comment post failed; will retry", "message_id", message.ID, "error", err)
			message.Nack()
			return
		}
	}

	if c.Publish != nil {
		if err := c.publishResult(ctx, d, result); err != nil {
			slog.WarnContext(ctx, "sandbox result publish failed; will retry", "message_id", message.ID, "error", err)
			message.Nack()
			return
		}
	}
	message.Ack()
}

func resultMarkerPrefix(deliveryID string) string {
	return "<!-- pairwithme-result:" + deliveryID + " -->"
}

func stripMarkerLine(body string) string {
	if !strings.HasPrefix(body, "<!-- pairwithme-result:") {
		return body
	}
	if _, rest, ok := strings.Cut(body, "\n"); ok {
		return rest
	}
	return ""
}

func buildAskPrompt(issue github.Issue, comments []github.Comment, currentCommentID int64, question string) string {
	// Keep untrusted thread text in JSON string values so it cannot add fields.
	type quote struct {
		Author string `json:"author"`
		Text   string `json:"text"`
	}
	thread := struct {
		Number      int64   `json:"number"`
		PullRequest bool    `json:"pull_request"`
		Title       string  `json:"title"`
		State       string  `json:"state"`
		Opening     quote   `json:"opening"`
		Comments    []quote `json:"comments"`
	}{Number: issue.Number, PullRequest: issue.PullRequest != nil, Title: github.Truncate(issue.Title, 512), State: issue.State, Opening: quote{issue.User.Login, github.Truncate(issue.Body, maxThreadBytes/2)}}
	remaining := maxThreadBytes - len(thread.Title) - len(thread.Opening.Text)
	for i := len(comments) - 1; i >= 0; i-- {
		cm := comments[i]
		if cm.ID == currentCommentID {
			continue
		}
		body := strings.TrimSpace(stripMarkerLine(cm.Body))
		if body == "" {
			continue
		}
		if len(body) > remaining {
			break
		}
		remaining -= len(body)
		thread.Comments = append(thread.Comments, quote{cm.User.Login, body})
	}
	slices.Reverse(thread.Comments)
	data, _ := json.Marshal(map[string]any{"thread": thread, "request": strings.TrimSpace(question)})
	return string(data)
}

// Normalize line breaks, neutralize mentions, and bound the model output
// before choosing how to render it.
func normalizeReply(body string) string {
	return github.Truncate(neutralizeReplyText(body), 12<<10)
}

func neutralizeReplyText(body string) string {
	return strings.ReplaceAll(cleanReplyText(body), "@", "＠")
}

func cleanReplyText(body string) string {
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control)) {
			return -1
		}
		return r
	}, body)
}

func formatGitHubReply(deliveryID string, result sandbox.Result) string {
	body := normalizeReply(replyBody(result))
	if result.Outcome != sandbox.OutcomeDone {
		body = "    " + strings.ReplaceAll(body, "\n", "\n    ")
	}
	return resultMarkerPrefix(deliveryID) + "\n\n" + body
}

func replyBody(result sandbox.Result) string {
	var body string
	switch result.Outcome {
	case sandbox.OutcomeDone:
		body = strings.TrimSpace(result.Summary)
		if body == "" {
			body = "Done."
		}
	case sandbox.OutcomeBlocked:
		reason := strings.TrimSpace(result.Reason)
		detail := strings.TrimSpace(result.Detail)
		switch {
		case reason != "" && detail != "":
			body = fmt.Sprintf("Blocked (%s): %s", reason, detail)
		case reason != "":
			body = fmt.Sprintf("Blocked (%s).", reason)
		case detail != "":
			body = fmt.Sprintf("Blocked: %s", detail)
		default:
			body = "Blocked."
		}
	default:
		if result.Failure == sandbox.FailureTimeout {
			body = "Unable to complete this request (timeout)."
		} else {
			body = "Unable to complete this request."
		}
	}
	return body
}

func (c Consumer) publishResult(ctx context.Context, d events.GitHubCommandDetected, result sandbox.Result) error {
	payload := struct {
		DeliveryID string               `json:"delivery_id"`
		Repository events.RepositoryRef `json:"repository"`
		Target     events.TargetRef     `json:"target"`
		Outcome    string               `json:"outcome"`
		Reason     string               `json:"reason,omitempty"`
		Failure    string               `json:"failure,omitempty"`
		Answer     string               `json:"answer,omitempty"`
	}{
		DeliveryID: d.DeliveryID,
		Repository: d.Repository,
		Target:     d.Target,
		Outcome:    result.Outcome,
		Reason:     result.Reason,
		Failure:    result.Failure,
	}
	// Do not publish logs, tool output or provider errors (which may echo a request).
	if result.Outcome == sandbox.OutcomeDone && len(result.Summary) <= 128<<10 {
		payload.Answer = result.Summary
	}
	kind := ResultType
	if d.Command == events.Spec {
		kind = SpecResultType
	}
	return c.publishResultEvent(ctx, d.DeliveryID, kind, payload)
}

func (c Consumer) publishResultEvent(ctx context.Context, id, kind string, payload any) error {
	event := cloudevents.NewEvent()
	event.SetID(id)
	event.SetSource("pairwithme/worker")
	event.SetType(kind)
	event.SetTime(time.Now().UTC())
	if err := event.SetData(cloudevents.ApplicationJSON, payload); err != nil {
		return fmt.Errorf("encode sandbox result: %w", err)
	}
	data, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal sandbox result: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := c.Publish(ctx, data, map[string]string{
		"type": event.Type(), "source": event.Source(), "id": event.ID(), "specversion": "1.0", "content-type": events.StructuredContentType,
	}); err != nil {
		return fmt.Errorf("publish sandbox result: %w", err)
	}
	return nil
}

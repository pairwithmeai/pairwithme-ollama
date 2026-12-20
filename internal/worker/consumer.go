// Package worker consumes trusted webhook events and dispatches sandbox tasks.
package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

const ResultType = "ai.pairwithme.sandbox.ask.completed.v1"

const (
	maxThreadComments = 50
	maxThreadBytes    = 32 << 10
)

// GitHubClient fetches issue thread context and posts replies.
type GitHubClient interface {
	Issue(ctx context.Context, installationID int64, repo string, number int64) (github.Issue, error)
	Comments(ctx context.Context, installationID int64, repo string, number int64, max int) ([]github.Comment, error)
	CreateComment(ctx context.Context, installationID int64, repo string, number int64, body string) (int64, error)
}

// Consumer runs only /ask events for a configured repository and sender IDs.
// It acknowledges requests only after their GitHub reply and optional result
// event are durably published.
type Consumer struct {
	RepositoryID int64
	SenderIDs    []int64
	GitHub       GitHubClient
	Ask          func(ctx context.Context, id, question string) (sandbox.Result, error)
	Publish      func(context.Context, []byte, map[string]string) error
}

func (c Consumer) Handle(ctx context.Context, message queue.Message) {
	var event cloudevents.Event
	if err := json.Unmarshal(message.Data, &event); err != nil || event.Type() != events.GitHubCommandDetectedV2 || event.Source() != events.GitHubWebhookSource {
		message.Ack()
		return
	}
	d, err := events.DecodeGitHubCommand(event)
	if err != nil || d.Command != events.Ask || d.Repository.ID != c.RepositoryID || !slices.Contains(c.SenderIDs, d.SenderUserID) || strings.TrimSpace(d.Comment.Body) == "" || len(d.Comment.Body) > 64<<10 {
		message.Ack()
		return
	}

	prompt := d.Comment.Body
	if c.GitHub != nil {
		issue, err := c.GitHub.Issue(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number)
		if err != nil {
			slog.WarnContext(ctx, "github issue fetch failed; will retry", "message_id", message.ID, "error", err)
			message.Nack()
			return
		}
		comments, err := c.GitHub.Comments(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number, maxThreadComments)
		if err != nil {
			slog.WarnContext(ctx, "github comments fetch failed; will retry", "message_id", message.ID, "error", err)
			message.Nack()
			return
		}
		marker := resultMarkerPrefix(d.DeliveryID)
		for _, comment := range comments {
			if strings.HasPrefix(comment.Body, marker) {
				slog.InfoContext(ctx, "duplicate delivery already answered on GitHub", "delivery_id", d.DeliveryID)
				message.Ack()
				return
			}
		}
		prompt = buildAskPrompt(issue, comments, d.Comment.ID, d.Comment.Body)
	}

	result, err := c.Ask(ctx, d.DeliveryID, prompt)
	if err != nil {
		slog.WarnContext(ctx, "sandbox request will retry", "message_id", message.ID, "error", err)
		message.Nack()
		return
	}

	if c.GitHub != nil {
		reply := formatGitHubReply(d.DeliveryID, result)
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
	kind := "Issue"
	if issue.PullRequest != nil {
		kind = "Pull request"
	}
	head := fmt.Sprintf("# %s #%d: %s\n\nOpened by @%s. State: %s.\n\n%s\n",
		kind, issue.Number, issue.Title, issue.User.Login, issue.State, strings.TrimSpace(issue.Body))

	var parts []string
	size := len(head)
	for i := len(comments) - 1; i >= 0; i-- {
		cm := comments[i]
		if cm.ID == currentCommentID {
			continue
		}
		body := strings.TrimSpace(stripMarkerLine(cm.Body))
		if body == "" {
			continue
		}
		part := fmt.Sprintf("\n---\n\n## @%s (%s)\n\n%s\n", cm.User.Login, cm.CreatedAt.UTC().Format(time.RFC3339), body)
		if size+len(part) > maxThreadBytes {
			parts = append(parts, "\n---\n\n_(older comments omitted)_\n")
			break
		}
		size += len(part)
		parts = append(parts, part)
	}

	var b strings.Builder
	b.WriteString(head)
	for i := len(parts) - 1; i >= 0; i-- {
		b.WriteString(parts[i])
	}
	b.WriteString("\n---\n\n## Current Request\n\n")
	b.WriteString(strings.TrimSpace(question))
	return b.String()
}

func formatGitHubReply(deliveryID string, result sandbox.Result) string {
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
	return resultMarkerPrefix(deliveryID) + "\n" + body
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
	event := cloudevents.NewEvent()
	event.SetID(d.DeliveryID)
	event.SetSource("pairwithme/worker")
	event.SetType(ResultType)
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

package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/invocation"
)

const maxPayloadBytes = 25 << 20
const maxSecretBytes = 64 << 10

type GitHubConfig struct {
	WebhookSecretFile string `config:"webhook-secret-file" required:"true" usage:"Path to the file containing the exact GitHub webhook secret bytes"`
}

// loadSecret preserves all bytes, including trailing newlines. The file must
// contain exactly the secret configured in GitHub. Never log the returned bytes.
func loadSecret(path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("--github.webhook-secret-file is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read webhook secret file: %w", err)
	}
	defer f.Close()
	secret, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read webhook secret file: %w", err)
	}
	if len(secret) == 0 {
		return nil, fmt.Errorf("webhook secret file must not be empty")
	}
	if len(secret) > maxSecretBytes {
		return nil, fmt.Errorf("webhook secret file exceeds %d bytes", maxSecretBytes)
	}
	return secret, nil
}

func githubHandler(secret []byte, publish Publish, timeout time.Duration) http.HandlerFunc {
	// Own the key to avoid changes by callers while requests are in flight.
	key := append([]byte(nil), secret...)
	return func(w http.ResponseWriter, r *http.Request) {
		if len(key) == 0 {
			http.Error(w, "webhook secret is not configured", http.StatusServiceUnavailable)
			return
		}
		signatures := r.Header.Values("X-Hub-Signature-256")
		if len(signatures) != 1 || !strings.HasPrefix(signatures[0], "sha256=") || len(signatures[0]) != len("sha256=")+sha256.Size*2 {
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
			return
		}
		signature, err := hex.DecodeString(strings.TrimPrefix(signatures[0], "sha256="))
		if err != nil {
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxPayloadBytes)
		defer r.Body.Close()
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			var limitErr *http.MaxBytesError
			if errors.As(err, &limitErr) {
				http.Error(w, "webhook payload too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "unable to read webhook payload", http.StatusBadRequest)
			}
			return
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(payload)
		if !hmac.Equal(signature, mac.Sum(nil)) {
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
			return
		}
		eventName := r.Header.Get("X-GitHub-Event")
		logger := slog.Default().With("service", "webhook", "event", eventName, "delivery_id", r.Header.Get("X-GitHub-Delivery"))
		if eventName == "installation" || eventName == "installation_repositories" {
			handleInstallation(w, r, eventName, payload, logger, publish, timeout)
			return
		}
		kind := "issue"
		if eventName == "pull_request_review_comment" {
			kind = "review"
		}
		if eventName != "issue_comment" && kind != "review" {
			logger.InfoContext(r.Context(), "GitHub webhook ignored", "reason", "unsupported event")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		event, err := parseComment(payload, kind)
		if err != nil {
			logger.WarnContext(r.Context(), "invalid issue_comment payload", "error", err)
			http.Error(w, "invalid issue_comment payload", http.StatusBadRequest)
			return
		}
		installationID := int64(0)
		if event.Installation != nil {
			installationID = event.Installation.ID
		}
		command, reason := "", "no request"
		if event.Action == "created" || event.Action == "edited" {
			command = detectCommand(*event.Comment.Body)
		} else {
			reason = "unsupported action"
		}
		if command == string(events.Implement) && (event.Action != "created" || kind != "issue") {
			command, reason = "", "implement requires a new issue conversation comment"
		}
		if installationID <= 0 {
			command, reason = "", "installation id required"
		}
		logger = logger.With("action", event.Action, "repository", event.Repository.FullName, "issue_number", event.Issue.Number,
			"is_pull_request", event.Issue.PullRequest != nil, "comment_id", event.Comment.ID,
			"sender", event.Sender.Login, "installation_id", installationID, "command", command)
		if command == "" {
			logger.InfoContext(r.Context(), "GitHub issue comment ignored", "reason", reason)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		deliveryHeaders := r.Header.Values("X-GitHub-Delivery")
		if len(deliveryHeaders) != 1 {
			http.Error(w, "exactly one GitHub delivery ID is required", http.StatusBadRequest)
			return
		}
		var request, action string
		switch events.Command(command) {
		case events.Spec:
			// Keep the command first so an earlier literal /spec in prose isn't
			// mistaken for the invocation after the mention is stripped.
			request = strings.TrimSpace(command + " " + invocation.SpecGuidance(*event.Comment.Body))
		case events.Implement:
			action = event.Action
			request = strings.TrimSpace(command + " " + invocation.ImplementGuidance(*event.Comment.Body))
		default:
			request, _ = invocation.RequestText(*event.Comment.Body)
		}
		commandEvent, err := events.NewGitHubCommand(events.GitHubCommandDetected{
			DeliveryID: deliveryHeaders[0], InstallationID: installationID,
			Repository: events.RepositoryRef{ID: event.Repository.ID, FullName: event.Repository.FullName},
			Target:     events.TargetRef{Number: event.Issue.Number, IsPullRequest: event.Issue.PullRequest != nil},
			Comment:    events.CommentRef{Kind: kind, Action: action, ID: event.Comment.ID, URL: event.Comment.HTMLURL, Author: event.Comment.User.Login, Body: request, CreatedAt: event.Comment.CreatedAt},
			Sender:     event.Sender.Login, SenderUserID: event.Sender.ID, Command: events.Command(command),
		}, time.Now())
		if err != nil {
			logger.WarnContext(r.Context(), "invalid command metadata", "error", err)
			http.Error(w, "invalid command metadata", http.StatusBadRequest)
			return
		}
		inv, _ := events.DecodeGitHubCommand(commandEvent)
		ctx := events.EnrichTrace(r.Context(), events.InvocationTraceAttributes(inv)...)
		ctx, span := events.StartSpan(ctx, "webhook.publish")
		events.InjectTrace(ctx, &commandEvent)
		data, err := json.Marshal(commandEvent)
		if err == nil {
			publishCtx, cancel := context.WithTimeout(ctx, timeout)
			err = publish(publishCtx, data, map[string]string{"type": commandEvent.Type(), "source": commandEvent.Source(), "id": commandEvent.ID(), "specversion": "1.0", "content-type": events.StructuredContentType})
			cancel()
		}
		events.EndSpan(span, err)
		if err != nil {
			// The failed delivery can be redelivered from GitHub; the worker deduplicates by delivery ID.
			logger.ErrorContext(ctx, "publishing request failed", "error", err)
			http.Error(w, "request publishing unavailable", http.StatusServiceUnavailable)
			return
		}
		logger.InfoContext(ctx, "GitHub request published")
		w.WriteHeader(http.StatusAccepted)
	}
}

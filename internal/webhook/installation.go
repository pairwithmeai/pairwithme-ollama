package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"go.opentelemetry.io/otel/attribute"
)

func handleInstallation(w http.ResponseWriter, r *http.Request, eventName string, payload []byte, logger *slog.Logger, publish Publish, timeout time.Duration) {
	ctx := r.Context()
	var header struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(payload, &header); err != nil || strings.TrimSpace(header.Action) == "" {
		logger.WarnContext(ctx, "invalid GitHub installation action")
		http.Error(w, "invalid GitHub installation payload", http.StatusBadRequest)
		return
	}
	logger = logger.With("action", header.Action)
	state, supported := installationState(eventName, header.Action)
	if !supported {
		logger.InfoContext(ctx, "GitHub installation webhook ignored", "reason", "unsupported action")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	d := events.GitHubInstallationChanged{State: state, ObservedAt: time.Now()}
	err := decodeInstallationMetadata(payload, eventName, header.Action, &d)
	logger = logger.With("installation_id", d.Installation.ID,
		"repositories_added_count", len(d.RepositoriesAdded), "repositories_removed_count", len(d.RepositoriesRemoved))
	if err != nil || (eventName == "installation" && header.Action == "created" && d.Installer == nil) {
		logger.WarnContext(ctx, "invalid GitHub installation metadata")
		http.Error(w, "invalid GitHub installation payload", http.StatusBadRequest)
		return
	}
	delivery := r.Header.Values("X-GitHub-Delivery")
	if len(delivery) != 1 {
		logger.WarnContext(ctx, "invalid GitHub installation delivery ID")
		http.Error(w, "invalid GitHub installation delivery ID", http.StatusBadRequest)
		return
	}
	d.DeliveryID = delivery[0]
	e, err := events.NewGitHubInstallationChanged(d)
	if err != nil {
		logger.WarnContext(ctx, "invalid GitHub installation metadata")
		http.Error(w, "invalid GitHub installation payload", http.StatusBadRequest)
		return
	}

	ctx = events.EnrichTrace(ctx, attribute.String("delivery.id", d.DeliveryID))
	ctx, span := events.StartSpan(ctx, "webhook.publish")
	events.InjectTrace(ctx, &e)
	data, err := json.Marshal(e)
	if err == nil {
		publishCtx, cancel := context.WithTimeout(ctx, timeout)
		err = publish(publishCtx, data, map[string]string{"type": e.Type(), "source": e.Source(), "id": e.ID(), "specversion": e.SpecVersion(), "content-type": events.StructuredContentType})
		if err == nil {
			err = publishCtx.Err()
		}
		cancel()
	}
	events.EndSpan(span, err)
	if err != nil {
		// Do not log provider errors, which may contain message contents.
		logger.ErrorContext(ctx, "publishing GitHub installation change failed", "timed_out", errors.Is(err, context.DeadlineExceeded))
		http.Error(w, "installation publishing unavailable", http.StatusServiceUnavailable)
		return
	}
	logger.InfoContext(ctx, "GitHub installation change published")
	w.WriteHeader(http.StatusAccepted)
}

func installationState(eventName, action string) (string, bool) {
	if eventName == "installation_repositories" {
		return "", action == "added" || action == "removed"
	}
	switch action {
	case "created", "unsuspend", "new_permissions_accepted":
		return "active", true
	case "suspend":
		return "suspended", true
	case "deleted":
		return "deleted", true
	default:
		return "", false
	}
}

// Decode only the GitHub fields that contribute to this action's delta.
func decodeInstallationMetadata(payload []byte, eventName, action string, d *events.GitHubInstallationChanged) error {
	type installationMetadata struct {
		Installation *events.InstallationRef `json:"installation"`
	}
	metadata := installationMetadata{Installation: &d.Installation}
	switch {
	case eventName == "installation_repositories":
		body := struct {
			installationMetadata
			Added   []events.RepositoryRef `json:"repositories_added"`
			Removed []events.RepositoryRef `json:"repositories_removed"`
		}{installationMetadata: metadata}
		err := json.Unmarshal(payload, &body)
		d.RepositoriesAdded, d.RepositoriesRemoved = body.Added, body.Removed
		return err
	case action == "created":
		body := struct {
			installationMetadata
			Sender       *events.InstallerRef   `json:"sender"`
			Repositories []events.RepositoryRef `json:"repositories"`
		}{installationMetadata: metadata}
		err := json.Unmarshal(payload, &body)
		d.Installer, d.RepositoriesAdded = body.Sender, body.Repositories
		return err
	default:
		return json.Unmarshal(payload, &metadata)
	}
}

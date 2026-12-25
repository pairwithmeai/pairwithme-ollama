package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
)

type commentReactor interface {
	SetCommentReaction(ctx context.Context, installationID int64, repo, kind string, commentID int64, content string) error
}

// Run the at-most-three updates in order, off the sandbox and acknowledgement
// paths. A terminal reply can be acknowledged even if GitHub reactions fail.
func commentReactions(ctx context.Context, client commentReactor, d events.GitHubCommandDetected) (send func(string), closeQueue func()) {
	if client == nil {
		return func(string) {}, func() {}
	}
	ctx = context.WithoutCancel(ctx)
	updates := make(chan string, 3)
	go func() {
		for content := range updates {
			update, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := client.SetCommentReaction(update, d.InstallationID, d.Repository.FullName, d.Comment.Kind, d.Comment.ID, content)
			cancel()
			if err != nil {
				slog.WarnContext(ctx, "comment reaction update failed", "delivery_id", d.DeliveryID, "reaction", content, "error", err)
			}
		}
	}()
	return func(content string) { updates <- content }, func() { close(updates) }
}

package webhook_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/cmd/webhook"
)

func TestRunRequiresConfiguration(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := webhook.Run(t.Context(), nil, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr: %s", code, &stderr)
	}
	for _, flag := range []string{"--github.webhook-secret-file", "--gcp.project", "--pubsub.topic"} {
		if !strings.Contains(stderr.String(), flag) {
			t.Errorf("missing %s in %q", flag, stderr.String())
		}
	}
}

func TestRunWithCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// No secret file or Pub/Sub credentials are needed after cancellation.
	args := []string{"--github.webhook-secret-file=unused", "--gcp.project=test", "--pubsub.topic=test"}
	var stdout, stderr bytes.Buffer
	if code := webhook.Run(ctx, args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("exit code = %d, stderr: %s", code, &stderr)
	}
}

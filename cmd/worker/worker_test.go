package worker

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestWorkerFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	args := []string{
		"--gcp.project=test", "--pubsub.subscription=in",
		"--repository-id=123", "--sender-ids=456,789", "--sandbox.image=registry/test:v1",
		"--github.app-id=42", "--github.private-key-secret=projects/test/secrets/gh-key/versions/latest",
		"--ollama.url=https://tunnel.example.com", "--ollama.model=test",
		"--ollama.token-secret=projects/test/secrets/tunnel-token/versions/latest",
	}
	if code := Run(ctx, args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("canceled command exit code %d: %s", code, &stderr)
	}
	for _, tc := range []struct{ flag, message string }{
		{"--ollama.url=http://tunnel.example.com/v1", "HTTPS"},
		{"--ollama.token-secret=projects/test/secrets/tunnel-token", "versions/VERSION"},
		{"--ollama.token-secret=", "choose exactly one"},
		{"--ollama.token-file=unused", "choose exactly one"},
		{"--github.app-id=0", "--github.app-id"},
		{"--github.private-key-secret=projects/test/secrets/gh-key", "versions/VERSION"},
		{"--github.private-key-secret=", "choose exactly one"},
		{"--github.private-key-file=unused", "choose exactly one"},
		{"--ollama.context-window=0", "context-window"},
		{"--sandbox.max-turns=0", "max-turns"},
	} {
		stderr.Reset()
		if code := Run(ctx, append(args, tc.flag), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.message) {
			t.Errorf("%s: exit code %d: %s", tc.flag, code, &stderr)
		}
	}
	args[len(args)-1] = "--ollama.token-file=unused"
	args[6] = "--github.private-key-file=unused"
	stderr.Reset()
	if code := Run(ctx, args, &stdout, &stderr); code != 0 {
		t.Errorf("file alternatives exit code %d: %s", code, &stderr)
	}
}

func TestOllamaBaseURL(t *testing.T) {
	for _, path := range []string{"", "/", "/v1", "/v1/"} {
		if got, err := ollamaBaseURL("https://tunnel.example.com" + path); err != nil || got != "https://tunnel.example.com/v1" {
			t.Errorf("path %q: got %q, err %v", path, got, err)
		}
	}
}

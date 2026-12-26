package worker

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func TestWorkerFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	urlFile := t.TempDir() + "/url"
	if err := os.WriteFile(urlFile, []byte("https://tunnel.example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"--gcp.project=test", "--pubsub.subscription=in",
		"--repository-id=123", "--sender-ids=456,789", "--sandbox.image=registry/test:v1",
		"--github.app-id=42", "--github.private-key-secret=projects/test/secrets/gh-key/versions/latest",
		"--ollama.url-file=" + urlFile, "--ollama.model=test",
		"--ollama.token-secret=projects/test/secrets/tunnel-token/versions/latest",
	}
	if code := Run(ctx, args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("canceled command exit code %d: %s", code, &stderr)
	}
	if code := Run(ctx, append(args, "--ask.repository-search=true", "--ask.repository-browse=true", "--ask.find-code=true"), &stdout, &stderr); code != 0 {
		t.Fatalf("valid ask search setting: exit code %d: %s", code, &stderr)
	}
	if code := Run(ctx, append(args, "--spec.reference-timeout=20s", "--spec.reference-allowlist=other/repo=42,other/project=43"), &stdout, &stderr); code != 0 {
		t.Fatalf("valid spec settings: exit code %d: %s", code, &stderr)
	}
	if code := Run(ctx, append(args, "--sandbox.cpu=250m", "--sandbox.memory=512Mi"), &stdout, &stderr); code != 0 {
		t.Fatalf("valid sandbox resource flags: exit code %d: %s", code, &stderr)
	}
	if code := Run(ctx, append(args, "--metrics.token-secret=projects/1045169785700/secrets/ollama-metrics-token/versions/latest"), &stdout, &stderr); code != 0 {
		t.Fatalf("valid metrics secret: exit code %d: %s", code, &stderr)
	}
	for _, tc := range []struct{ flag, message string }{
		{"--metrics.token-secret=projects/test/secrets/metrics", "versions/VERSION"},
		{"--ollama.url-file=", "url-file"},
		{"--ollama.token-secret=projects/test/secrets/tunnel-token", "versions/VERSION"},
		{"--ollama.token-secret=", "choose exactly one"},
		{"--ollama.token-file=unused", "choose exactly one"},
		{"--github.app-id=0", "--github.app-id"},
		{"--github.private-key-secret=projects/test/secrets/gh-key", "versions/VERSION"},
		{"--github.private-key-secret=", "choose exactly one"},
		{"--github.private-key-file=unused", "choose exactly one"},
		{"--ollama.context-window=0", "context-window"},
		{"--sandbox.max-turns=0", "max-turns"},
		{"--ask.find-code=true", "--ask.find-code requires --ask.repository-browse"},
		{"--sandbox.cpu=0m", "--sandbox.cpu"},
		{"--sandbox.cpu=0.0005", "--sandbox.cpu"},
		{"--sandbox.memory=-1Gi", "--sandbox.memory"},
		{"--sandbox.memory=512MB", "--sandbox.memory"},
		{"--spec.reference-timeout=0s", "reference-timeout"},
		{"--spec.reference-timeout=5h", "ack extension"},
		{"--spec.reference-allowlist=other/repo", "owner/repo=positive-repository-id"},
		{"--spec.reference-allowlist=other/repo=2,OTHER/repo=8", "conflicting repository IDs"},
	} {
		stderr.Reset()
		if code := Run(ctx, append(args, tc.flag), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.message) {
			t.Errorf("%s: exit code %d: %s", tc.flag, code, &stderr)
		}
	}
	stderr.Reset()
	if code := Run(ctx, append(args, "--implement.enabled", "--implement.timeout=30m", "--implement.max-turns=60", "--pubsub.max-extension=52m"), &stdout, &stderr); code != 0 {
		t.Errorf("valid implementation settings: exit code %d: %s", code, &stderr)
	}
	stderr.Reset()
	if code := Run(ctx, append(args, "--implement.enabled", "--pubsub.max-extension=51m"), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "implementation timeout plus 22m") {
		t.Errorf("short implementation ack extension: exit code %d: %s", code, &stderr)
	}
	args[len(args)-1] = "--ollama.token-file=unused"
	args[6] = "--github.private-key-file=unused"
	stderr.Reset()
	if code := Run(ctx, args, &stdout, &stderr); code != 0 {
		t.Errorf("file alternatives exit code %d: %s", code, &stderr)
	}
}

func TestOllamaBaseURL(t *testing.T) {
	if _, err := ollamaBaseURL("http://tunnel.example.com"); err == nil {
		t.Fatal("accepted HTTP")
	}
	for _, path := range []string{"", "/", "/v1", "/v1/"} {
		if got, err := ollamaBaseURL("https://tunnel.example.com" + path); err != nil || got != "https://tunnel.example.com/v1" {
			t.Errorf("path %q: got %q, err %v", path, got, err)
		}
	}
}

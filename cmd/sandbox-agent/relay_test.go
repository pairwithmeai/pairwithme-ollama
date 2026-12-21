package main

import (
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestShellSeesOnlyLocalModel(t *testing.T) {
	t.Setenv("OLLAMA_HOST", "https://private.example")
	t.Setenv("OLLAMA_TOKEN", "private-token")
	cfg := Config{WorkRoot: t.TempDir()}
	cfg.defaults()
	task := sandbox.Task{Tools: []string{"bash", "read"}, Model: sandbox.Model{ID: "test", API: "openai-completions"}}
	args, err := preparePi(cfg, task, "http://127.0.0.1:1234/v1")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"-c", `env; printf '%s\n' "$@"; cat "$PI_CODING_AGENT_DIR/models.json"`, "bash"}, args...)...)
	cmd.Env = append(piEnvironment(), "PI_CODING_AGENT_DIR="+cfg.AgentDir)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "private.example") || strings.Contains(string(out), "private-token") || !strings.Contains(string(out), "bash,read") || !strings.Contains(string(out), "http://127.0.0.1:1234/v1") {
		t.Fatalf("unexpected shell visibility: %v", err)
	}
}

func TestLoopbackRelay(t *testing.T) {
	in := strings.NewReader("{\"data\":\"chunk\"}\n{\"done\":true}\n{\"done\":true,\"failed\":true}\n")
	url, closeRelay, err := startRelay(in, func(body []byte) {
		if string(body) != "{}" {
			t.Error("wrong body")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()
	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/models", 404, "404 page not found\n"},
		{"/chat/completions", 200, "data: chunk\n\ndata: [DONE]\n\n"},
		{"/chat/completions", 502, "model request failed\n"},
	} {
		resp, err := http.Post(url+tc.path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || string(body) != tc.body {
			t.Fatalf("got %d %q %v", resp.StatusCode, body, err)
		}
	}
}

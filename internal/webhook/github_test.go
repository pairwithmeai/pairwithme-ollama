package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
func TestGitHubSignatureValidation(t *testing.T) {
	const secret = "It's a Secret to Everybody"
	const body = "Hello, World!"
	// Published GitHub test vector, independent of our signing helper.
	const valid = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	for _, tc := range []struct {
		name, body, signature string
		status                int
	}{
		{"GitHub vector", body, valid, 204},
		{"missing", body, "", 401}, {"sha1", body, "sha1=" + strings.Repeat("0", 40), 401},
		{"bad hex", body, "sha256=" + strings.Repeat("z", 64), 401},
		{"short", body, "sha256=00", 401}, {"wrong secret", body, sign("wrong", body), 401},
		{"tampered", body + "!", valid, 401},
		{"raw unicode", "{\"message\":\"こんにちは\"}\n", sign(secret, "{\"message\":\"こんにちは\"}\n"), 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/webhook", strings.NewReader(tc.body))
			if tc.signature != "" {
				req.Header.Set("X-Hub-Signature-256", tc.signature)
			}
			w := httptest.NewRecorder()
			Handler([]byte(secret), nil).ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if w.Code == 204 && w.Body.Len() != 0 {
				t.Fatal("unexpected success body")
			}
			if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), valid) {
				t.Fatal("response leaked credentials")
			}
		})
	}
}
func TestGitHubRoutesAndDuplicateSignatures(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
	}{{"GET", "/webhook", 405}, {"POST", "/webhook/extra", 404}} {
		w := httptest.NewRecorder()
		Handler([]byte("secret"), nil).ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status {
			t.Fatalf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
	req := httptest.NewRequest("POST", "/webhook", strings.NewReader("body"))
	req.Header.Add("X-Hub-Signature-256", sign("secret", "body"))
	req.Header.Add("X-Hub-Signature-256", sign("secret", "body"))
	w := httptest.NewRecorder()
	Handler([]byte("secret"), nil).ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("duplicate signature accepted: %d", w.Code)
	}
	w = httptest.NewRecorder()
	Handler(nil, nil).ServeHTTP(w, httptest.NewRequest("POST", "/webhook", nil))
	if w.Code != 503 {
		t.Fatal("empty secret enabled webhook")
	}
}

type failedReader struct{}

func (failedReader) Read([]byte) (int, error) { return 0, errors.New("read failure") }
func TestGitHubBodyErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   io.Reader
		status int
	}{
		{"read failure", failedReader{}, 400},
		{"too large", io.LimitReader(repeatingReader{}, maxPayloadBytes+1), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/webhook", tc.body)
			req.Header.Set("X-Hub-Signature-256", sign("secret", ""))
			w := httptest.NewRecorder()
			Handler([]byte("secret"), nil).ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status=%d", w.Code)
			}
		})
	}
}

type repeatingReader struct{}

func (repeatingReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = 'a'
	}
	return len(b), nil
}

func TestLoadSecret(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, contents string
		valid          bool
	}{
		{"normal", "test-secret", true}, {"preserve newline", "test-secret\n", true}, {"empty", "", false}, {"too large", strings.Repeat("x", maxSecretBytes+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name)
			if err := os.WriteFile(path, []byte(tc.contents), 0600); err != nil {
				t.Fatal(err)
			}
			secret, err := loadSecret(path)
			if tc.valid {
				if err != nil || string(secret) != tc.contents {
					t.Fatalf("secret not preserved: %v", err)
				}
			} else if err == nil {
				t.Fatal("invalid file accepted")
			}
		})
	}
	for _, path := range []string{"", filepath.Join(dir, "missing"), dir} {
		if _, err := loadSecret(path); err == nil {
			t.Fatalf("accepted invalid path %q", path)
		}
	}
}
func TestRunRejectsSecretBeforeListening(t *testing.T) {
	cfg := Config{Server: ServerConfig{Host: "127.0.0.1", Port: 8080, ShutdownTimeout: time.Second, PublishTimeout: time.Second}}
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing")} {
		cfg.GitHub.WebhookSecretFile = path
		err := New(cfg).Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected secret error: %v", err)
		}
	}
}

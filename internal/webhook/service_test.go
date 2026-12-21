package webhook

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/messaging"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestOnlyWebhookRouteProducesRequestSpans(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(old)
	defer provider.Shutdown(context.Background())
	handler := Handler([]byte("private-secret"), nil)
	for _, path := range []string{"/healthz", "/missing"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	if len(exporter.GetSpans()) != 0 {
		t.Fatal("health or missing routes were traced")
	}
	req := httptest.NewRequest("POST", "/webhook", strings.NewReader("private-body"))
	req.Header.Set("X-Hub-Signature-256", sign("private-secret", "private-body"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 204 || len(exporter.GetSpans()) != 1 {
		t.Fatal("request tracing changed ignored-event outcome")
	}
	for _, span := range exporter.GetSpans() {
		for _, attr := range span.Attributes {
			if strings.Contains(attr.Value.AsString(), "private-") {
				t.Fatal("body or signature secret leaked into span")
			}
		}
	}
}

func TestHealthRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/healthz", 200, "ok\n"}, {"HEAD", "/healthz", 200, "ok\n"}, {"POST", "/healthz", 405, "Method Not Allowed\n"}, {"GET", "/missing", 404, "404 page not found\n"}, {"GET", "/healthz/extra", 404, "404 page not found\n"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			Handler([]byte("test-secret"), nil).ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != tc.status || w.Body.String() != tc.body {
				t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
			}
			if tc.status == 200 && w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Fatal("incorrect content type")
			}
		})
	}
}
func testListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}
func await(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("service did not stop")
		return nil
	}
}
func TestGracefulShutdownDrainsRequest(t *testing.T) {
	l := testListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	svc := New(Config{Server: ServerConfig{ShutdownTimeout: time.Second}})
	go func() {
		done <- svc.serve(ctx, l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			_, _ = w.Write([]byte("finished"))
		}))
	}()
	response := make(chan error, 1)
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	go func() {
		resp, err := client.Get("http://" + l.Addr().String())
		if err == nil {
			defer resp.Body.Close()
			var body []byte
			body, err = io.ReadAll(resp.Body)
			if err == nil && string(body) != "finished" {
				err = errors.New("incomplete response")
			}
		}
		response <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not enter handler")
	}
	cancel()
	// A draining service must remain running while the request is blocked.
	select {
	case err := <-done:
		t.Fatalf("stopped before request finished: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	release <- struct{}{}
	if err := await(t, response); err != nil {
		t.Fatal(err)
	}
	if err := await(t, done); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("listener remained open")
	}
}
func TestShutdownTimeoutClosesConnections(t *testing.T) {
	l := testListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	response := make(chan error, 1)
	svc := New(Config{Server: ServerConfig{ShutdownTimeout: 20 * time.Millisecond}})
	go func() {
		done <- svc.serve(ctx, l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release }))
	}()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	go func() {
		resp, err := client.Get("http://" + l.Addr().String())
		if resp != nil {
			resp.Body.Close()
		}
		response <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not enter handler")
	}
	cancel()
	if err := await(t, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected shutdown deadline: %v", err)
	}
	if err := await(t, response); err == nil {
		t.Fatal("active connection was not closed")
	}
}
func TestRunBindFailureAndValidation(t *testing.T) {
	l := testListener(t)
	addr := l.Addr().(*net.TCPAddr)
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("test-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{CommandKeyFile: key, Server: ServerConfig{Host: "127.0.0.1", Port: addr.Port, ShutdownTimeout: time.Second, PublishTimeout: time.Second}, GitHub: GitHubConfig{WebhookSecretFile: path}})
	closed := false
	svc.openPublish = func(context.Context, string, string) (messaging.Publisher, error) {
		return fakePublisher{closed: &closed}, nil
	}
	if err := svc.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("expected bind failure: %v", err)
	}
	if !closed {
		t.Fatal("publisher not closed")
	}
	for _, cfg := range []ServerConfig{{Port: 0, ShutdownTimeout: time.Second}, {Port: 65536, ShutdownTimeout: time.Second}, {Port: 8080, ShutdownTimeout: 0}} {
		if err := New(Config{Server: cfg}).Run(context.Background()); err == nil {
			t.Fatalf("accepted invalid config: %+v", cfg)
		}
	}
}
func TestUnexpectedListenerFailure(t *testing.T) {
	l := testListener(t)
	l.Close()
	err := New(Config{Server: ServerConfig{ShutdownTimeout: time.Second}}).serve(context.Background(), l, Handler([]byte("test-secret"), nil))
	if err == nil || !strings.Contains(err.Error(), "serve") {
		t.Fatalf("expected serve failure: %v", err)
	}
}

type fakePublisher struct{ closed *bool }

func (fakePublisher) Publish(context.Context, string, []byte, map[string]string) (string, error) {
	return "1", nil
}
func (p fakePublisher) Close() error { *p.closed = true; return nil }

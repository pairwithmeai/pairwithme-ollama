// Package webhook verifies GitHub deliveries and publishes detected requests
// straight to Pub/Sub. It keeps no state: the worker deduplicates by
// delivery ID, so a GitHub redelivery or a publish retry is harmless.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/messaging"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

type Config struct {
	TraceProject   string `config:"trace-project" usage:"Google Cloud project for OTLP trace export; empty disables export"`
	CommandKeyFile string `config:"command-key-file" default:"/var/run/secrets/pairwithme/commands/key" usage:"File with a dedicated 32-byte command authentication key"`
	Server         ServerConfig
	GitHub         GitHubConfig `config:"github"`
	PubSub         struct {
		Topic string `required:"true" usage:"Pub/Sub topic ID or full resource name that the worker subscribes to"`
	} `config:"pubsub"`
	GCP struct {
		Project         string `required:"true" usage:"Google Cloud project for Pub/Sub"`
		CredentialsFile string `usage:"Google credential JSON file; omit for Application Default Credentials"`
	} `config:"gcp"`
}
type ServerConfig struct {
	Host            string        `default:"0.0.0.0" usage:"HTTP listener host"`
	Port            int           `default:"8080" usage:"HTTP listener port"`
	ShutdownTimeout time.Duration `default:"10s" usage:"Maximum time to drain HTTP requests on shutdown"`
	PublishTimeout  time.Duration `default:"5s" usage:"Maximum time to publish each request"`
}

// Publish sends one structured CloudEvent to the worker topic.
type Publish func(ctx context.Context, data []byte, attributes map[string]string) error

type Service struct {
	cfg         Config
	openPublish func(context.Context, string, string) (messaging.Publisher, error)
}

func New(cfg Config) *Service { return &Service{cfg: cfg, openPublish: messaging.OpenPubSub} }

func newHandler(secret []byte, publish Publish, timeout time.Duration) http.Handler {
	mux := http.NewServeMux()
	github := githubHandler(secret, publish, timeout)
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		ctx, span := events.StartSpan(r.Context(), "webhook.request")
		defer span.End()
		response := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		github(response, r.WithContext(ctx))
		span.SetAttributes(attribute.Int("http.status", response.status))
		if response.status >= 500 {
			span.SetStatus(codes.Error, "webhook_failed")
		}
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Handler builds the HTTP handler for tests and embedding.
func Handler(secret []byte, publish Publish) http.Handler {
	return newHandler(secret, publish, 5*time.Second)
}

// Run binds the configured address and serves until cancellation or a server error.
func (s *Service) Run(ctx context.Context) error {
	if s.cfg.Server.Port < 1 || s.cfg.Server.Port > 65535 {
		return fmt.Errorf("--server.port must be between 1 and 65535")
	}
	if s.cfg.Server.ShutdownTimeout <= 0 || s.cfg.Server.PublishTimeout <= 0 {
		return fmt.Errorf("--server.shutdown-timeout and --server.publish-timeout must be positive")
	}
	if ctx.Err() != nil {
		return nil
	}
	secret, err := loadSecret(s.cfg.GitHub.WebhookSecretFile)
	if err != nil {
		return err
	}
	auth, err := queue.LoadAuthenticator(s.cfg.CommandKeyFile)
	if err != nil {
		return err
	}
	publisher, err := s.openPublish(ctx, s.cfg.GCP.Project, s.cfg.GCP.CredentialsFile)
	if err != nil {
		return err
	}
	defer publisher.Close()
	topic := s.cfg.PubSub.Topic
	publish := func(ctx context.Context, data []byte, attrs map[string]string) error {
		if attrs == nil {
			attrs = make(map[string]string)
		}
		attrs[queue.SignatureAttribute] = auth.Signature(data)
		_, err := publisher.Publish(ctx, topic, data, attrs)
		return err
	}
	addr := net.JoinHostPort(s.cfg.Server.Host, strconv.Itoa(s.cfg.Server.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("webhook listen on %s: %w", addr, err)
	}
	return s.serve(ctx, listener, newHandler(secret, publish, s.cfg.Server.PublishTimeout))
}

func (s *Service) serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	logger := slog.Default().With("service", "webhook")
	logger.InfoContext(ctx, "webhook HTTP server listening", "address", listener.Addr().String())
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		_ = server.Close()
		if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
			logger.InfoContext(ctx, "webhook HTTP server stopped")
			return nil
		}
		logger.ErrorContext(ctx, "webhook HTTP server failed", "error", err)
		return fmt.Errorf("webhook serve: %w", err)
	case <-ctx.Done():
		logger.InfoContext(ctx, "shutting down webhook HTTP server", "timeout", s.cfg.Server.ShutdownTimeout)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.Server.ShutdownTimeout)
		defer cancel()
		err := server.Shutdown(shutdownCtx)
		if err != nil {
			logger.WarnContext(ctx, "webhook shutdown failed; closing remaining connections", "error", err)
			_ = server.Close()
		}
		serveErr := <-done
		if err != nil {
			return fmt.Errorf("webhook shutdown: %w", err)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("webhook serve: %w", serveErr)
		}
		logger.InfoContext(ctx, "webhook HTTP server stopped")
		return nil
	}
}

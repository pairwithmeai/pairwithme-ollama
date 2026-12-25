package worker

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

type deliveryMetrics struct {
	Active  uint64 `json:"active"`
	Acked   uint64 `json:"acked"`
	Retried uint64 `json:"retried"`
}

type sandboxMetrics struct {
	Active          uint64 `json:"active"`
	Finished        uint64 `json:"finished"`
	Failed          uint64 `json:"failed"`
	TotalDurationMS uint64 `json:"totalDurationMs"`
}

type metricsSnapshot struct {
	Version   int             `json:"version"`
	SampledAt time.Time       `json:"sampledAt"`
	StartedAt time.Time       `json:"startedAt"`
	Worker    deliveryMetrics `json:"worker"`
	Sandbox   sandboxMetrics  `json:"sandbox"`
}

// workerMetrics holds aggregate data for one worker process, not a job ledger.
type workerMetrics struct {
	mu   sync.Mutex
	data metricsSnapshot
}

func newWorkerMetrics() *workerMetrics {
	return &workerMetrics{data: metricsSnapshot{Version: 1, StartedAt: time.Now().UTC()}}
}

func (m *workerMetrics) update(fn func(*metricsSnapshot)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(&m.data)
}

func (m *workerMetrics) delivery(handle func(context.Context, queue.Message)) func(context.Context, queue.Message) {
	return func(ctx context.Context, message queue.Message) {
		m.update(func(s *metricsSnapshot) { s.Worker.Active++ })
		defer m.update(func(s *metricsSnapshot) { s.Worker.Active-- })
		ack, nack := message.Ack, message.Nack
		message.Ack = func() {
			ack()
			m.update(func(s *metricsSnapshot) { s.Worker.Acked++ })
		}
		message.Nack = func() {
			nack()
			m.update(func(s *metricsSnapshot) { s.Worker.Retried++ })
		}
		handle(ctx, message)
	}
}

func (m *workerMetrics) sandbox(run func() (sandbox.Result, error)) (result sandbox.Result, err error) {
	start := time.Now()
	m.update(func(s *metricsSnapshot) { s.Sandbox.Active++ })
	defer func() {
		m.update(func(s *metricsSnapshot) {
			s.Sandbox.Active--
			s.Sandbox.Finished++
			s.Sandbox.TotalDurationMS += uint64(time.Since(start).Milliseconds())
			if err != nil || result.Failure != "" || result.Outcome == sandbox.OutcomeFailed {
				s.Sandbox.Failed++
			}
		})
	}()
	return run()
}

func (m *workerMetrics) handler(token string) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		have := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(want[:], have[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var snapshot metricsSnapshot
		m.update(func(s *metricsSnapshot) { snapshot = *s; snapshot.SampledAt = time.Now().UTC() })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snapshot)
	})
	return mux
}

func loadMetricsToken(ctx context.Context, secret, envToken, credentialsFile string, load func(context.Context, string, string) (string, error)) (string, error) {
	token := envToken
	if secret != "" {
		if envToken != "" {
			return "", fmt.Errorf("choose only one of --metrics.token-secret and PAIRWITHME_METRICS_TOKEN")
		}
		var err error
		token, err = load(ctx, secret, credentialsFile)
		if err != nil {
			return "", fmt.Errorf("load metrics token: %w", err)
		}
	}
	if len(token) < 32 {
		return "", fmt.Errorf("metrics bearer token must contain at least 32 characters when worker metrics are enabled")
	}
	return token, nil
}

func (m *workerMetrics) start(address, token string) (func(), error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen for worker metrics: %w", err)
	}
	server := &http.Server{Handler: m.handler(token), ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8 << 10}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			slog.Error("worker metrics listener stopped", "error", err)
		}
	}()
	return func() { _ = server.Close() }, nil
}

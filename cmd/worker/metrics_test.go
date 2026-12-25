package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestLoadMetricsToken(t *testing.T) {
	const secret = "projects/test/secrets/metrics/versions/latest"
	const credentials = "/test/credentials.json"
	token := strings.Repeat("a", 32)
	for _, tc := range []struct {
		name, secret, env, payload, want, wantErr string
		loadErr                                   error
		wantLoad                                  bool
	}{
		{name: "Secret Manager", secret: secret, payload: token, want: token, wantLoad: true},
		{name: "Kubernetes Secret", env: token, want: token},
		{name: "both sources", secret: secret, env: token, wantErr: "choose only one"},
		{name: "access failure", secret: secret, wantErr: "load metrics token", loadErr: errors.New("denied"), wantLoad: true},
		{name: "short secret", secret: secret, payload: "short", wantErr: "at least 32", wantLoad: true},
		{name: "missing token", wantErr: "at least 32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			got, err := loadMetricsToken(t.Context(), tc.secret, tc.env, credentials, func(_ context.Context, name, file string) (string, error) {
				called = true
				if name != secret || file != credentials {
					t.Errorf("loader called with wrong resource or credentials file")
				}
				return tc.payload, tc.loadErr
			})
			if called != tc.wantLoad || got != tc.want {
				t.Fatal("unexpected token source or result")
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestWorkerMetrics(t *testing.T) {
	metrics := newWorkerMetrics()
	token := strings.Repeat("a", 32)
	handler := metrics.handler(token)
	read := func() metricsSnapshot {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var snapshot metricsSnapshot
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("bad metrics response: %d %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	for _, auth := range []string{"", "Bearer " + strings.Repeat("b", 32)} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", auth)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated metrics status = %d", rec.Code)
		}
	}

	var nacked bool
	metrics.delivery(func(_ context.Context, msg queue.Message) {
		_, err := metrics.sandbox(func() (sandbox.Result, error) {
			live := read()
			if live.Worker.Active != 1 || live.Sandbox.Active != 1 {
				t.Fatalf("wrong active counters: %+v", live)
			}
			return sandbox.Result{}, errors.New("sandbox failed")
		})
		if err == nil {
			t.Fatal("lost sandbox result error")
		}
		msg.Nack()
	})(t.Context(), queue.Message{Nack: func() { nacked = true }})
	metrics.delivery(func(_ context.Context, msg queue.Message) { msg.Ack() })(t.Context(), queue.Message{Ack: func() {}})
	final := read()
	if !nacked || final.Version != 1 || final.Worker != (deliveryMetrics{Retried: 1, Acked: 1}) || final.Sandbox.Active != 0 || final.Sandbox.Finished != 1 || final.Sandbox.Failed != 1 || final.SampledAt.Before(final.StartedAt) {
		t.Fatalf("wrong completed counters: %+v", final)
	}
}

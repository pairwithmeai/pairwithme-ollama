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
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated metrics status = %d", rec.Code)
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

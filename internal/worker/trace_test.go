package worker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/jbrisbin/pairwithme/internal/webhook"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestGitHubTraceCrossesQueueAndCorrelatesRetries(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })

	payload, err := os.ReadFile("../../testdata/webhooks/issue-comment.json")
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("test-secret")
	sig := hmac.New(sha256.New, secret)
	_, _ = sig.Write(payload)
	var data []byte
	handler := webhook.Handler(secret, func(_ context.Context, body []byte, _ map[string]string) error {
		data = bytes.Clone(body)
		return nil
	})
	req := httptest.NewRequest("POST", "/webhook", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(sig.Sum(nil)))
	req.Header.Set("X-GitHub-Event", "issue_comment")
	req.Header.Set("X-GitHub-Delivery", "delivery-1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != 202 || len(data) == 0 {
		t.Fatalf("webhook: %d %s", response.Code, response.Body)
	}

	gh := &fakeGitHub{postErr: errors.New("sensitive GitHub response")}
	consumer := Consumer{RepositoryID: 100, GitHubAppID: 1, SenderIDs: []int64{101}, GitHub: gh,
		Spec: func(ctx context.Context, id string, input SpecInput) (sandbox.Result, error) {
			_, span := events.StartSpan(ctx, "test.sandbox")
			span.End()
			return sandbox.Result{Outcome: sandbox.OutcomeBlocked, Reason: "environment"}, nil
		},
	}
	acks, retries := 0, 0
	for attempt := 1; attempt <= 2; attempt++ {
		consumer.Handle(t.Context(), queue.Message{Data: data, DeliveryAttempt: attempt,
			Ack: func() { acks++ }, Nack: func() { retries++ }})
		gh.postErr = nil
	}
	if acks != 1 || retries != 1 {
		t.Fatalf("acks=%d retries=%d", acks, retries)
	}
	byName := make(map[string][]tracetest.SpanStub)
	for _, span := range exporter.GetSpans() {
		byName[span.Name] = append(byName[span.Name], span)
		attrs := attribute.NewSet(span.Attributes...)
		for key, want := range map[attribute.Key]string{"delivery.id": "delivery-1", "repository.name": "example/demo"} {
			value, ok := attrs.Value(key)
			if !ok || value.AsString() != want {
				t.Fatalf("%s span %s=%v", span.Name, key, value)
			}
		}
	}
	if len(byName["webhook.request"]) != 1 || len(byName["webhook.publish"]) != 1 || len(byName["worker.run"]) != 2 || len(byName["worker.publish.reply"]) != 2 {
		t.Fatalf("missing traced phases: %v", byName)
	}
	published := byName["webhook.publish"][0]
	if published.Parent.SpanID() != byName["webhook.request"][0].SpanContext.SpanID() {
		t.Fatal("webhook publish is not a child")
	}
	for i, run := range byName["worker.run"] {
		if run.SpanContext.TraceID() != published.SpanContext.TraceID() || run.Parent.SpanID() != published.SpanContext.SpanID() {
			t.Fatal("worker trace disconnected from webhook publish")
		}
		attrs := attribute.NewSet(run.Attributes...)
		attempt, _ := attrs.Value("attempt")
		attemptID, _ := attrs.Value("attempt.id")
		if attempt.AsInt64() != int64(i+1) || attemptID.AsString() != run.SpanContext.SpanID().String() {
			t.Fatalf("bad attempt identity: %v", run.Attributes)
		}
		if byName["worker.publish.reply"][i].Parent.SpanID() != run.SpanContext.SpanID() {
			t.Fatal("GitHub publication disconnected from worker attempt")
		}
	}
}

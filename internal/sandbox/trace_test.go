package sandbox

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/events"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestObservedSandboxTraceIncludesTurnsAndModelRequests(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	var wire, replies bytes.Buffer
	reader, err := StartEvents(&wire)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := AcceptEvents(&wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, frame := range []Event{
		{Type: EventProgress, Progress: &Progress{Phase: "turn_start", Turn: 1}},
		{Type: EventChat, Chat: []byte(`{"messages":[{"role":"user","content":"secret"}]}`)},
		{Type: EventProgress, Progress: &Progress{Phase: "tool_execution_end", Turn: 1, Tool: "bash", Failed: true, DurationMS: 5}},
		{Type: EventProgress, Progress: &Progress{Phase: "turn_end", Turn: 1, ToolCalls: 1, InputTokens: 15, OutputTokens: 10, StopReason: "toolUse", DurationMS: 10}},
		{Type: EventProgress, Progress: &Progress{Phase: "turn_start", Turn: 2}},
		{Type: EventResult, Result: &Result{Outcome: OutcomeFailed, Failure: FailureTimeout}},
	} {
		if err := writer.WriteEvent(&wire, frame); err != nil {
			t.Fatal(err)
		}
	}
	ctx, agent := events.StartSpan(t.Context(), "sandbox.agent", attribute.String("delivery.id", "d-1"))
	tracker := &progressTrace{ctx: ctx, maxTurns: 20, stages: map[string]trace.Span{}}
	chat := Endpoint{BaseURL: server.URL, Model: Model{ID: "model", MaxTokens: 100}}.relayObserved(&replies, 20, tracker.modelContext)
	result, err := readObservedResult(&wire, reader, chat, func(p Progress) error { tracker.observe(p); return nil }, nil)
	tracker.finish()
	traceResult(agent, result)
	agent.End()
	if err != nil || result.Failure != FailureTimeout {
		t.Fatalf("result: %+v %v", result, err)
	}
	spans := make(map[string][]tracetest.SpanStub)
	for _, s := range exporter.GetSpans() {
		spans[s.Name] = append(spans[s.Name], s)
		set := attribute.NewSet(s.Attributes...)
		id, _ := set.Value("delivery.id")
		if id.AsString() != "d-1" || s.SpanContext.TraceID() != agent.SpanContext().TraceID() {
			t.Fatalf("disconnected span %s", s.Name)
		}
	}
	if len(spans["sandbox.turn"]) != 2 || len(spans["sandbox.turn.started"]) != 2 || len(spans["sandbox.tool"]) != 1 || len(spans["model.request"]) != 1 {
		t.Fatalf("missing spans: %v", spans)
	}
	first, interrupted := spans["sandbox.turn"][0], spans["sandbox.turn"][1]
	attrs := attribute.NewSet(first.Attributes...)
	output, _ := attrs.Value("tokens.output")
	if output.AsInt64() != 10 || interrupted.Status.Code != codes.Error || spans["sandbox.tool"][0].Status.Code != codes.Error {
		t.Fatal("missing usage or failure status")
	}
	if spans["model.request"][0].Parent.SpanID() != first.SpanContext.SpanID() || spans["sandbox.tool"][0].Parent.SpanID() != first.SpanContext.SpanID() {
		t.Fatal("model/tool spans should be children of the active turn")
	}
}

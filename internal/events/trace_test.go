package events

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTraceAttributeAllowlist(t *testing.T) {
	keep := []attribute.KeyValue{
		attribute.String("run.id", "d-1"), attribute.String("command", "/implement"), attribute.Int64("turn.number", 3),
		attribute.String("tool.name", "bash"), attribute.String("tool.summary", "go test ./... -run 'TestX' (päth)"),
		attribute.Int64("installation.id", 22), attribute.String("refusal.reason", "lost_access_during_run"),
		attribute.Bool("tool.error", true), attribute.Int64("tokens.output", 0), attribute.Int64("milli_credits", 0),
	}
	drop := []attribute.KeyValue{
		attribute.String("prompt", "private"), attribute.String("run.id", "has spaces"), attribute.Int64("turn.number", -1),
		attribute.String("turn.number", "3"), attribute.String("tool.summary", "line\nbreak"), attribute.String("tool.summary", strings.Repeat("x", MaxTraceText+1)),
		attribute.String("installation.id", "22"), attribute.String("refusal.reason", "raw_store_error"),
		attribute.String("tool.summary", "\xff"), attribute.String("tool.summary", ""), attribute.Int64("tool.error", 1), attribute.Int64("milli_credits", -1),
	}
	if got := SafeTraceAttributes(append(drop, keep...)...); len(got) != len(keep) {
		t.Fatalf("kept %v", got)
	}
	exported := ExportTraceAttributes(keep)
	if len(exported) != len(keep) || exported[0].Key != "pairwithme.run_id" || exported[4].Key != "pairwithme.tool.summary" || exported[5].Key != "pairwithme.installation_id" || exported[6].Key != "pairwithme.refusal_reason" || exported[len(exported)-1].Key != "pairwithme.milli_credits" {
		t.Fatalf("exported %v", exported)
	}
}

func TestRepositoryBrowseTraceAttributeAllowlist(t *testing.T) {
	attrs := ExportTraceAttributes([]attribute.KeyValue{
		attribute.String("browse.action", "read"),
		attribute.String("browse.action", "private/path"),
		attribute.String("browse.failure", "github_http_error"),
		attribute.String("browse.failure", "ghp_secret"),
		attribute.Int("github.status", 403),
		attribute.Int("github.status", 0),
		attribute.Int("github.status", 600),
		attribute.String("github.status", "403"),
	})
	if len(attrs) != 3 || attrs[0].Key != "pairwithme.repository_browse.action" ||
		attrs[1].Key != "pairwithme.repository_browse.failure_reason" || attrs[2].Key != "pairwithme.github.http_status" {
		t.Fatalf("unexpected exported attributes: %v", attrs)
	}
}

func TestRecordSpanKeepsIDsAndParent(t *testing.T) {
	memory := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memory), sdktrace.WithIDGenerator(IDGenerator{}))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(old)

	ctx, root := StartSpan(EnrichTrace(context.Background(), attribute.String("run.id", "d-1")), "sandbox.run")
	parent, _ := trace.SpanIDFromHex("1111111111111111")
	id, _ := trace.SpanIDFromHex("2222222222222222")
	psc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: root.SpanContext().TraceID(), SpanID: parent, TraceFlags: trace.FlagsSampled, Remote: true})
	start := time.Unix(1_700_000_000, 0)
	RecordSpan(ctx, "sandbox.turn", psc, id, start, start.Add(time.Second), true, attribute.Int64("turn.number", 1), attribute.String("prompt", "private"))
	root.End()

	spans := memory.GetSpans()
	if len(spans) != 2 {
		t.Fatal(len(spans))
	}
	s := spans[0]
	if s.SpanContext.SpanID() != id || s.Parent.SpanID() != parent || s.SpanContext.TraceID() != root.SpanContext().TraceID() {
		t.Fatalf("ids %v parent %v", s.SpanContext, s.Parent)
	}
	if !s.StartTime.Equal(start) || s.EndTime.Sub(s.StartTime) != time.Second || s.Status.Code != codes.Error {
		t.Fatalf("timing or status %+v", s)
	}
	got := map[attribute.Key]bool{}
	for _, a := range s.Attributes {
		got[a.Key] = true
	}
	if !got["run.id"] || !got["turn.number"] || got["prompt"] {
		t.Fatalf("attributes %v", s.Attributes)
	}
	if root.SpanContext().SpanID() == id || !root.SpanContext().SpanID().IsValid() {
		t.Fatal("ordinary spans must get random IDs")
	}
}

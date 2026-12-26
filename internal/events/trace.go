package events

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// A request is one trace across every service it touches:
//
//	webhook.request
//	└─ webhook.publish ──(Pub/Sub, CloudEvent traceparent)──▶ worker.run
//	                                                          ├─ worker.prepare
//	                                                          ├─ sandbox.run
//	                                                          │  ├─ sandbox.start / sandbox.cleanup
//	                                                          │  └─ sandbox.agent
//	                                                          │     ├─ sandbox.turn.started / sandbox.turn / sandbox.tool
//	                                                          │     ├─ model.request (worker-side relay)
//	                                                          │     └─ worker.repository_browse (worker-side lookup)
//	                                                          └─ worker.publish
//
// Sandbox pods have no route to the trace backend. The worker constructs spans
// from lifecycle records received over the private sandbox stdout protocol.

// Only W3C trace context crosses durable boundaries. In particular, baggage,
// request headers, payloads and model input are never copied into telemetry.
func InjectTrace(ctx context.Context, e *cloudevents.Event) {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	for _, key := range []string{"traceparent", "tracestate"} {
		if value := carrier.Get(key); value != "" {
			e.SetExtension(key, value)
		}
	}
}

func ExtractTrace(ctx context.Context, e cloudevents.Event) context.Context {
	carrier := propagation.MapCarrier{}
	for _, key := range []string{"traceparent", "tracestate"} {
		if value, ok := e.Extensions()[key].(string); ok && len(value) <= 512 {
			carrier.Set(key, value)
		}
	}
	// A poller's current span must never replace a missing persisted parent.
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	return propagation.TraceContext{}.Extract(ctx, carrier)
}

// Traceparent returns the W3C traceparent of ctx's span when it is sampled,
// and "" otherwise, so unsampled runs cost the sandbox nothing.
func Traceparent(ctx context.Context) string {
	if !trace.SpanContextFromContext(ctx).IsSampled() {
		return ""
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

type attrKind int

const (
	kindCount attrKind = iota // nonnegative integer
	kindID                    // short identifier: [A-Za-z0-9-_.:/]
	kindText                  // bounded single-line text (tool summaries)
	kindBool
	kindRefusalReason
	kindBrowseAction
	kindBrowseOutcome
	kindBrowseFailure
	kindHTTPStatus
)

// traceAttributes is the application-owned allowlist: internal key, exported
// name and the only value shape accepted. Anything else, including SDK or
// library attributes, is never exported.
var traceAttributes = map[string]struct {
	export string
	kind   attrKind
}{
	"delivery.id":       {"pairwithme.github.delivery_id", kindID},
	"run.id":            {"pairwithme.run_id", kindID},
	"worker.variant":    {"pairwithme.worker.variant", kindID},
	"attempt":           {"pairwithme.attempt", kindCount},
	"attempt.id":        {"pairwithme.attempt_id", kindID},
	"repository.id":     {"pairwithme.repository_id", kindCount},
	"repository.name":   {"pairwithme.repository", kindID},
	"installation.id":   {"pairwithme.installation_id", kindCount},
	"refusal.reason":    {"pairwithme.refusal_reason", kindRefusalReason},
	"issue.number":      {"pairwithme.issue_number", kindCount},
	"comment.id":        {"pairwithme.github.comment_id", kindCount},
	"command":           {"pairwithme.command", kindID},
	"run.status":        {"pairwithme.run.status", kindID},
	"queue.disposition": {"pairwithme.queue.disposition", kindID},
	"queue.age_ms":      {"pairwithme.queue.age_ms", kindCount},
	"duplicate":         {"pairwithme.duplicate", kindBool},
	"base.sha":          {"pairwithme.base_sha", kindID},
	"sandbox.language":  {"pairwithme.sandbox.language", kindID},
	"sandbox.outcome":   {"pairwithme.sandbox.outcome", kindID},
	"sandbox.failure":   {"pairwithme.sandbox.failure", kindID},
	"blocked.reason":    {"pairwithme.blocked_reason", kindID},
	"cache.restore":     {"pairwithme.cache.restore", kindID},
	"changes":           {"pairwithme.changes", kindCount},
	"turns":             {"pairwithme.turns", kindCount},
	"max_turns":         {"pairwithme.max_turns", kindCount},
	"tool_calls":        {"pairwithme.tool_calls", kindCount},
	"turn.number":       {"pairwithme.turn.number", kindCount},
	"turn.tool_calls":   {"pairwithme.turn.tool_calls", kindCount},
	"turn.duration_ms":  {"pairwithme.turn.duration_ms", kindCount},
	"model.call":        {"pairwithme.model.call", kindCount},
	"retry.number":      {"pairwithme.retry.number", kindCount},
	"turn.stop_reason":  {"pairwithme.turn.stop_reason", kindID},
	"tool.name":         {"pairwithme.tool.name", kindID},
	"tool.summary":      {"pairwithme.tool.summary", kindText},
	"tool.error":        {"pairwithme.tool.error", kindBool},
	"browse.action":     {"pairwithme.repository_browse.action", kindBrowseAction},
	"browse.outcome":    {"pairwithme.repository_browse.outcome", kindBrowseOutcome},
	"browse.failure":    {"pairwithme.repository_browse.failure_reason", kindBrowseFailure},
	"github.status":     {"pairwithme.github.http_status", kindHTTPStatus},
	"tokens.input":      {"pairwithme.tokens.input", kindCount},
	"tokens.cached":     {"pairwithme.tokens.cached_input", kindCount},
	"tokens.output":     {"pairwithme.tokens.output", kindCount},
	"milli_credits":     {"pairwithme.milli_credits", kindCount},
	"model.endpoint":    {"pairwithme.model.endpoint", kindID},
	"http.status":       {"http.response.status_code", kindCount},
}

// MaxTraceText bounds kindText values, in bytes.
const MaxTraceText = 512

func safeValue(kind attrKind, v attribute.Value) bool {
	switch kind {
	case kindCount:
		return v.Type() == attribute.INT64 && v.AsInt64() >= 0
	case kindBool:
		return v.Type() == attribute.BOOL
	case kindRefusalReason:
		switch v.AsString() {
		case "installation_not_found", "installation_suspended", "installation_deleted", "repository_not_in_installation", "lost_access_during_run":
			return v.Type() == attribute.STRING
		}
	case kindBrowseAction:
		return v.Type() == attribute.STRING && (v.AsString() == "list" || v.AsString() == "read" || v.AsString() == "history")
	case kindBrowseOutcome:
		switch v.AsString() {
		case "path_not_found", "not_a_directory", "not_a_file":
			return v.Type() == attribute.STRING
		}
	case kindBrowseFailure:
		switch v.AsString() {
		case "disabled", "lookup_limit", "invalid_request", "repository_denied", "unknown_commit",
			"request_budget_exhausted", "response_too_large", "deadline_exceeded", "canceled",
			"path_or_revision_unavailable", "github_token_error", "github_http_error",
			"github_invalid_response", "github_transport_error", "lookup_failed", "relay_write_failed":
			return v.Type() == attribute.STRING
		}
	case kindHTTPStatus:
		return v.Type() == attribute.INT64 && v.AsInt64() >= 100 && v.AsInt64() <= 599
	case kindID:
		s := v.AsString()
		return v.Type() == attribute.STRING && len(s) > 0 && len(s) <= 256 && strings.IndexFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/", r))
		}) < 0
	case kindText:
		s := v.AsString()
		return v.Type() == attribute.STRING && len(s) > 0 && len(s) <= MaxTraceText && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
	}
	return false
}

// SafeTraceAttributes keeps only allowlisted keys whose values have the
// expected shape. Arbitrary metadata keys and error messages never pass.
func SafeTraceAttributes(attrs ...attribute.KeyValue) []attribute.KeyValue {
	var safe []attribute.KeyValue
	for _, a := range attrs {
		if spec, ok := traceAttributes[string(a.Key)]; ok && safeValue(spec.kind, a.Value) {
			safe = append(safe, a)
		}
	}
	return safe
}

// ExportTraceAttributes is SafeTraceAttributes with exported names.
func ExportTraceAttributes(attrs []attribute.KeyValue) []attribute.KeyValue {
	var out []attribute.KeyValue
	for _, a := range SafeTraceAttributes(attrs...) {
		out = append(out, attribute.KeyValue{Key: attribute.Key(traceAttributes[string(a.Key)].export), Value: a.Value})
	}
	return out
}

type traceAttributesKey struct{}

// EnrichTrace adds safe coordinates to the current span and to every span
// later started from ctx.
func EnrichTrace(ctx context.Context, attrs ...attribute.KeyValue) context.Context {
	previous, _ := ctx.Value(traceAttributesKey{}).([]attribute.KeyValue)
	all := append(append([]attribute.KeyValue(nil), previous...), SafeTraceAttributes(attrs...)...)
	trace.SpanFromContext(ctx).SetAttributes(all...)
	return context.WithValue(ctx, traceAttributesKey{}, all)
}

// StartSpan copies known safe coordinates to children. Names are constants at
// call sites, never issue titles, URLs, prompts or provider responses.
func StartSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return StartSpanAt(ctx, name, time.Time{}, attrs...)
}

func StartSpanAt(ctx context.Context, name string, start time.Time, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	known, _ := ctx.Value(traceAttributesKey{}).([]attribute.KeyValue)
	all := append(append([]attribute.KeyValue(nil), known...), SafeTraceAttributes(attrs...)...)
	ctx, span := otel.Tracer("pairwithme/workflow").Start(ctx, name, trace.WithTimestamp(start), trace.WithAttributes(all...))
	return context.WithValue(ctx, traceAttributesKey{}, all), span
}

// RecordSpan exports a span that finished elsewhere (in a sandbox), keeping
// its span ID so spans that other services parented on it stay connected.
// ctx supplies the known coordinates; parent must belong to ctx's trace.
func RecordSpan(ctx context.Context, name string, parent trace.SpanContext, id trace.SpanID, start, end time.Time, failed bool, attrs ...attribute.KeyValue) {
	known, _ := ctx.Value(traceAttributesKey{}).([]attribute.KeyValue)
	all := append(append([]attribute.KeyValue(nil), known...), SafeTraceAttributes(attrs...)...)
	ctx = context.WithValue(trace.ContextWithRemoteSpanContext(ctx, parent), spanIDKey{}, id)
	_, span := otel.Tracer("pairwithme/sandbox").Start(ctx, name, trace.WithTimestamp(start), trace.WithAttributes(all...))
	if failed {
		span.SetStatus(codes.Error, "operation_failed")
	}
	span.End(trace.WithTimestamp(end))
}

type spanIDKey struct{}

// IDGenerator creates random IDs, except that RecordSpan's span ID is kept.
// Install it on the tracer provider.
type IDGenerator struct{}

func (IDGenerator) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	var tid trace.TraceID
	for !tid.IsValid() {
		_, _ = rand.Read(tid[:])
	}
	return tid, IDGenerator{}.NewSpanID(ctx, tid)
}

func (IDGenerator) NewSpanID(ctx context.Context, _ trace.TraceID) trace.SpanID {
	if id, ok := ctx.Value(spanIDKey{}).(trace.SpanID); ok && id.IsValid() {
		return id
	}
	var sid trace.SpanID
	for !sid.IsValid() {
		_, _ = rand.Read(sid[:])
	}
	return sid
}

func SpanError(span trace.Span, err error) {
	// Application-owned expected retry boundaries are outcomes, not failures.
	var outcome interface{ TraceOutcome() }
	if err == nil || errors.Is(err, context.Canceled) || errors.As(err, &outcome) {
		return
	}
	code := "operation_failed"
	if errors.Is(err, context.DeadlineExceeded) {
		code = "deadline_exceeded"
	}
	span.RecordError(errors.New(code))
	span.SetStatus(codes.Error, code)
}

func EndSpan(span trace.Span, err error) {
	SpanError(span, err)
	span.End()
}

func InvocationTraceAttributes(d GitHubCommandDetected) []attribute.KeyValue {
	return SafeTraceAttributes(attribute.String("delivery.id", d.DeliveryID), attribute.Int64("repository.id", d.Repository.ID), attribute.String("repository.name", d.Repository.FullName), attribute.Int64("installation.id", d.InstallationID), attribute.Int64("issue.number", d.Target.Number), attribute.Int64("comment.id", d.Comment.ID), attribute.String("command", string(d.Command)))
}

// TraceLogHandler adds Cloud Logging correlation only to context-aware logs.
// WithAttrs/WithGroup retain the wrapper rather than losing correlation.
type TraceLogHandler struct {
	Handler slog.Handler
	Project string
}

func (h TraceLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.Handler.Enabled(ctx, level)
}
func (h TraceLogHandler) Handle(ctx context.Context, r slog.Record) error {
	sc := trace.SpanContextFromContext(ctx)
	if sc.IsValid() && h.Project != "" {
		r = r.Clone()
		r.AddAttrs(slog.String("logging.googleapis.com/trace", "projects/"+h.Project+"/traces/"+sc.TraceID().String()), slog.String("logging.googleapis.com/spanId", sc.SpanID().String()), slog.Bool("logging.googleapis.com/trace_sampled", sc.IsSampled()))
	}
	return h.Handler.Handle(ctx, r)
}
func (h TraceLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}
func (h TraceLogHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

package sandbox

import (
	"context"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// TraceToolName is intentionally not derived from arguments or tool output.
func TraceToolName(name string) string {
	switch name {
	case "read", "edit", "write", "bash", "grep", "find", "ls", "done", "blocked", RepositorySearchTool, RepositoryPullDiffTool, RepositoryBrowseTool, FindCodeTool:
		return name
	default:
		return "other"
	}
}

func traceResult(span trace.Span, result Result) {
	switch result.Outcome {
	case OutcomeDone, OutcomeBlocked, OutcomeFailed:
		span.SetAttributes(attribute.String("sandbox.outcome", result.Outcome), attribute.Int("turns", max(0, result.Turns)))
	}
	switch result.Failure {
	case FailureTimeout, FailureAgent, FailureExportSize, FailureModelLimit:
		span.SetAttributes(attribute.String("sandbox.failure", result.Failure))
	}
	if result.Outcome == OutcomeFailed {
		span.SetStatus(codes.Error, "sandbox_failed")
	}
}

// progressTrace consumes only a small fixed vocabulary from the sandbox. It
// keeps a bounded number of active spans even if a pod emits invalid records.
type progressTrace struct {
	ctx       context.Context
	maxTurns  int
	seen      int
	lastTurn  int
	turnCtx   context.Context
	turnSpan  trace.Span
	turnStart time.Time
	stages    map[string]trace.Span
}

func (t *progressTrace) modelContext() context.Context {
	if t.turnCtx != nil {
		return t.turnCtx
	}
	return t.ctx
}

func (t *progressTrace) observe(p Progress) {
	if p.Phase == "heartbeat" || p.Phase == "connected" || t.seen >= 512 {
		return
	}
	t.seen++
	switch p.Phase {
	case "turn_start":
		if p.Turn != t.lastTurn+1 || p.Turn > t.maxTurns || t.turnSpan != nil {
			return
		}
		t.lastTurn = p.Turn
		attrs := []attribute.KeyValue{attribute.Int("turn.number", p.Turn)}
		t.turnStart = time.Now()
		t.turnCtx, t.turnSpan = events.StartSpanAt(t.ctx, "sandbox.turn", t.turnStart, attrs...)
		_, started := events.StartSpan(t.ctx, "sandbox.turn.started", attrs...)
		started.End()
	case "turn_end":
		if t.turnSpan == nil || p.Turn != t.lastTurn {
			return
		}
		attrs := []attribute.KeyValue{
			attribute.Int("turn.tool_calls", p.ToolCalls), attribute.Int64("tokens.input", p.InputTokens),
			attribute.Int64("tokens.cached", p.CacheTokens), attribute.Int64("tokens.output", p.OutputTokens),
		}
		if p.DurationMS >= 0 && p.DurationMS <= (2*time.Hour).Milliseconds() {
			attrs = append(attrs, attribute.Int64("turn.duration_ms", p.DurationMS))
		}
		switch p.StopReason {
		case "stop", "length", "toolUse", "error", "aborted":
			attrs = append(attrs, attribute.String("turn.stop_reason", p.StopReason))
		}
		t.turnSpan.SetAttributes(events.SafeTraceAttributes(attrs...)...)
		if p.StopReason == "error" || p.StopReason == "aborted" {
			t.turnSpan.SetStatus(codes.Error, "turn_failed")
		}
		t.turnSpan.End()
		t.turnCtx, t.turnSpan = nil, nil
	case "tool_execution_end":
		if t.turnSpan == nil || p.Turn != t.lastTurn {
			return
		}
		now := time.Now()
		start := now
		if p.DurationMS > 0 && p.DurationMS <= (2*time.Hour).Milliseconds() {
			start = now.Add(-time.Duration(p.DurationMS) * time.Millisecond)
			if start.Before(t.turnStart) {
				start = t.turnStart
			}
		}
		_, tool := events.StartSpanAt(t.turnCtx, "sandbox.tool", start,
			attribute.Int("turn.number", p.Turn), attribute.String("tool.name", TraceToolName(p.Tool)), attribute.Bool("tool.error", p.Failed))
		if p.Failed {
			tool.SetStatus(codes.Error, "tool_failed")
		}
		tool.End(trace.WithTimestamp(now))
	case "prepare_start", "prepare_end":
		t.stage("sandbox.prepare", p.Phase == "prepare_start", p.Failed)
	case "export_start", "export_end":
		t.stage("sandbox.export", p.Phase == "export_start", p.Failed)
	case "compaction_start", "compaction_end":
		t.stage("sandbox.compaction", p.Phase == "compaction_start", p.Failed)
	case "auto_retry_start", "auto_retry_end":
		t.stage("sandbox.retry", p.Phase == "auto_retry_start", p.Failed, attribute.Int("retry.number", p.Attempt))
	case "harness_nudge":
		_, span := events.StartSpan(t.ctx, "sandbox.harness_nudge", attribute.Int("retry.number", p.Attempt))
		span.End()
	}
}

func (t *progressTrace) stage(name string, start, failed bool, attrs ...attribute.KeyValue) {
	if start && t.stages[name] == nil {
		_, t.stages[name] = events.StartSpan(t.ctx, name, attrs...)
	} else if !start && t.stages[name] != nil {
		span := t.stages[name]
		if failed {
			span.SetStatus(codes.Error, "stage_failed")
		}
		span.End()
		delete(t.stages, name)
	}
}

func (t *progressTrace) finish() {
	end := func(span trace.Span) {
		if span != nil {
			span.SetAttributes(attribute.String("run.status", "interrupted"))
			span.SetStatus(codes.Error, "incomplete_progress")
			span.End()
		}
	}
	end(t.turnSpan)
	for _, span := range t.stages {
		end(span)
	}
}

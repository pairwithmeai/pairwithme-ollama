package main

import (
	"time"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

// piProgress only constructs structured records with operational metadata.
// It must not forward RPC messages, model text, tool arguments or errors.
type piProgress struct {
	send    func(sandbox.Progress)
	started time.Time
	tools   int
}

func (p *piProgress) observe(rec piRecord, turn int) {
	if p.send == nil {
		return
	}
	event := sandbox.Progress{Phase: rec.Type, Turn: turn}
	switch rec.Type {
	case "turn_start":
		p.started, p.tools = time.Now(), 0
	case "turn_end":
		if !p.started.IsZero() {
			event.DurationMS = time.Since(p.started).Milliseconds()
		}
		event.ToolCalls = p.tools
		if m := rec.Message; m != nil && m.Role == "assistant" {
			switch m.StopReason {
			case "stop", "length", "toolUse", "error", "aborted":
				event.StopReason = m.StopReason
			}
			if u := m.Usage; u != nil {
				event.InputTokens, event.CacheTokens, event.OutputTokens = u.Input, u.CacheRead, u.Output
			}
		}
	case "tool_execution_start":
		p.tools++
		return
	case "tool_execution_end":
		event.Tool, event.Failed = sandbox.TraceToolName(rec.ToolName), rec.IsError
		if rec.DurationMs > 0 && rec.DurationMs < float64((2*time.Hour).Milliseconds()) {
			event.DurationMS = int64(rec.DurationMs)
		}
	case "auto_retry_start", "auto_retry_end":
		event.Attempt = rec.Attempt
		event.Failed = rec.Success != nil && !*rec.Success
	case "compaction_start", "compaction_end":
		event.Failed = rec.Aborted || rec.ErrorMessage != ""
	default:
		return
	}
	p.send(event)
}

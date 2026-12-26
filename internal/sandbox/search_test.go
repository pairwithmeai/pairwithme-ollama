package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/repository"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRepositoryBrowseProtocol(t *testing.T) {
	var stream bytes.Buffer
	worker, err := StartEvents(&stream)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := AcceptEvents(&stream)
	if err != nil {
		t.Fatal(err)
	}
	requests := []RepositorySearchRequest{
		{Query: "search disabled"},
		{Browse: &repository.Request{Action: "read", Path: "../invalid"}},
	}
	for range 8 {
		requests = append(requests, RepositorySearchRequest{Browse: &repository.Request{Action: "read", Path: "ROADMAP.md"}})
	}
	for _, req := range requests {
		if err := agent.WriteEvent(&stream, Event{Type: EventRepositorySearch, RepositorySearchRequest: req}); err != nil {
			t.Fatal(err)
		}
	}
	if err := agent.WriteEvent(&stream, Event{Type: EventResult, Result: &Result{Outcome: OutcomeDone}}); err != nil {
		t.Fatal(err)
	}

	var replies bytes.Buffer
	var found bool
	calls := 0
	tools := RepositoryTools{Browse: func(ctx context.Context, req RepositorySearchRequest) RepositorySearchReply {
		calls++
		if _, ok := ctx.Deadline(); !ok || req.Browse.Path != "ROADMAP.md" {
			t.Errorf("unexpected lookup: %+v", req)
		}
		return RepositorySearchReply{Snapshot: &repository.Snapshot{Text: "# Roadmap", Action: "read"}}
	}}
	if got := strings.Join(tools.appendTo([]string{"done", "blocked"}), ","); got != "done,blocked,browse_repository" {
		t.Fatalf("unexpected browse-only tools: %s", got)
	}
	if _, err := readObservedResult(&stream, worker, nil, nil, repositorySearchRelay(t.Context(), &replies, tools, &found)); err != nil || found || calls != 7 {
		t.Fatalf("browse relay: calls=%d research=%v err=%v", calls, found, err)
	}
	dec := json.NewDecoder(&replies)
	for i := range requests {
		var reply RepositorySearchReply
		wantError := i < 2 || i == len(requests)-1
		if err := dec.Decode(&reply); err != nil || wantError != (reply.Error != "") || (!wantError && (reply.Snapshot == nil || reply.Snapshot.Text != "# Roadmap")) {
			t.Fatalf("reply %d: %+v err=%v", i, reply, err)
		}
	}
	for _, name := range []string{RepositoryBrowseTool, RepositorySearchTool, RepositoryPullDiffTool} {
		if TraceToolName(name) != name {
			t.Fatalf("tool name hidden in traces: %s", name)
		}
	}
}

func TestRepositoryBrowseWorkerTraceIsSanitized(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	ctx, agent := events.StartSpan(t.Context(), "sandbox.agent", attribute.String("delivery.id", "delivery-123"))
	defer agent.End()

	const private = "private-file.md"
	var replies bytes.Buffer
	var found bool
	handler := repositorySearchRelay(ctx, &replies, RepositoryTools{Browse: func(_ context.Context, req RepositorySearchRequest) RepositorySearchReply {
		if req.Browse.Action == "list" {
			return RepositorySearchReply{Snapshot: &repository.Snapshot{Path: private, Outcome: repository.PathNotFound}}
		}
		return RepositorySearchReply{
			Error:            "unavailable " + private,
			BrowseDiagnostic: RepositoryBrowseDiagnostic{Reason: "github_http_error", GitHubStatus: 403},
		}
	}}, &found)
	for _, req := range []repository.Request{
		{Action: "read", Path: private},
		{Action: "list"},
		{Action: private},
	} {
		if err := handler(RepositorySearchRequest{Browse: &req}); err != nil {
			t.Fatal(err)
		}
	}

	spans := exporter.GetSpans()
	if len(spans) != 3 || spans[1].Status.Code == codes.Error {
		t.Fatalf("expected browse failure, success, and rejected request")
	}
	want := []map[string]any{
		{"pairwithme.repository_browse.action": "read", "pairwithme.repository_browse.failure_reason": "github_http_error", "pairwithme.github.http_status": int64(403), "pairwithme.tool.error": true},
		{"pairwithme.repository_browse.action": "list", "pairwithme.repository_browse.outcome": repository.PathNotFound},
		{"pairwithme.repository_browse.failure_reason": "invalid_request", "pairwithme.tool.error": true},
	}
	for i, span := range spans {
		if span.Name != "worker.repository_browse" || span.SpanContext.TraceID() != agent.SpanContext().TraceID() || span.Parent.SpanID() != agent.SpanContext().SpanID() {
			t.Fatalf("disconnected browse span: %s", span.Name)
		}
		if i != 1 && (span.Status.Code != codes.Error || span.Status.Description != "tool_failed") {
			t.Fatalf("missing safe failure status: %+v", span.Status)
		}
		want[i]["pairwithme.github.delivery_id"] = "delivery-123"
		want[i]["pairwithme.tool.name"] = RepositoryBrowseTool
		attrs := events.ExportTraceAttributes(span.Attributes)
		if len(attrs) != len(span.Attributes) || len(attrs) != len(want[i]) || len(span.Events) != 0 {
			t.Fatalf("unexpected trace metadata: %+v", span.Attributes)
		}
		for _, a := range attrs {
			if a.Value.AsInterface() != want[i][string(a.Key)] {
				t.Fatalf("unexpected trace attribute: %+v", a)
			}
		}
	}
	if strings.Contains(replies.String(), "github_http_error") || strings.Contains(replies.String(), "403") {
		t.Fatal("worker-only diagnostics escaped onto the tool wire")
	}
}

func TestRepositorySearchProtocol(t *testing.T) {
	stream := func() (*bytes.Buffer, *EventStream) {
		t.Helper()
		wire := new(bytes.Buffer)
		worker, err := StartEvents(wire)
		if err != nil {
			t.Fatal(err)
		}
		agent, err := AcceptEvents(wire)
		if err != nil {
			t.Fatal(err)
		}
		var events []Event
		for _, req := range []RepositorySearchRequest{
			{Query: "reactions"}, {PullRequest: 2}, {Query: strings.Repeat("x", 201)},
			{PullRequest: 2, Query: "ambiguous"}, {PullRequest: 3}, {Query: "empty"}, {Query: "over limit"},
		} {
			events = append(events, Event{Type: EventRepositorySearch, RepositorySearchRequest: req})
		}
		events = append(events, Event{Type: EventResult, Result: &Result{Outcome: OutcomeDone, Summary: "Relevant PR #2"}})
		for _, event := range events {
			if err := agent.WriteEvent(wire, event); err != nil {
				t.Fatal(err)
			}
		}
		return wire, worker
	}
	wire, keys := stream()
	if _, err := readTaskResult(wire, keys, nil); err == nil {
		t.Fatal("disabled search accepted")
	}
	wire, keys = stream()
	var replies bytes.Buffer
	var found bool
	calls := 0
	handler := repositorySearchRelay(t.Context(), &replies, RepositoryTools{Search: func(ctx context.Context, req RepositorySearchRequest) RepositorySearchReply {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Error("search without a deadline")
		}
		if req.Query == "reactions" {
			return RepositorySearchReply{Hits: []RepositoryHit{{Number: 2, Kind: "pull_request"}}}
		}
		if req.PullRequest == 2 && req.Query == "" {
			return RepositorySearchReply{Diff: &RepositoryPullDiff{Number: 2, Files: []RepositoryPullFile{{Filename: "reactions.go", Patch: "+react(ReactionRocket)"}}}}
		}
		if req.Query != "empty" {
			t.Errorf("unexpected lookup: %+v", req)
		}
		return RepositorySearchReply{}
	}}, &found)
	result, err := readObservedResult(wire, keys, nil, nil, handler)
	if err != nil || !found || result.Outcome != OutcomeDone || calls != 3 || result.RepositoryResearch {
		t.Fatalf("search protocol: found=%v result=%+v calls=%d err=%v", found, result, calls, err)
	}
	dec := json.NewDecoder(&replies)
	for i, wantError := range []bool{false, false, true, true, true, false, true} {
		var reply RepositorySearchReply
		if err := dec.Decode(&reply); err != nil || (reply.Error != "") != wantError || (i == 0) != (len(reply.Hits) == 1) || (i == 1) != (reply.Diff != nil) {
			t.Fatalf("unexpected reply %d: %+v, %v", i, reply, err)
		}
		if i == 1 && (reply.Diff.Number != 2 || len(reply.Diff.Files) != 1 || reply.Diff.Files[0].Patch != "+react(ReactionRocket)") {
			t.Fatalf("diff did not reach Pi intact: %+v", reply.Diff)
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("unexpected extra reply: %v, %v", extra, err)
	}
}

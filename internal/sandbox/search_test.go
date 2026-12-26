package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/repository"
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

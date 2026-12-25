package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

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
		for _, event := range []Event{
			{Type: EventRepositorySearch, Query: "webhook retries"},
			{Type: EventRepositorySearch, Query: strings.Repeat("x", 201)},
			{Type: EventRepositorySearch, Query: "empty"},
			{Type: EventRepositorySearch, Query: "over limit"},
			{Type: EventResult, Result: &Result{Outcome: OutcomeDone, Summary: "Relevant PR #2"}},
		} {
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
	handler := repositorySearchRelay(t.Context(), &replies, func(ctx context.Context, query string) RepositorySearchReply {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Error("search without a deadline")
		}
		if query == "webhook retries" {
			return RepositorySearchReply{Hits: []RepositoryHit{{Number: 2, Kind: "pull_request"}}}
		}
		if query != "empty" {
			t.Errorf("unexpected search: %q", query)
		}
		return RepositorySearchReply{}
	}, &found)
	result, err := readObservedResult(wire, keys, nil, nil, handler)
	if err != nil || !found || result.Outcome != OutcomeDone || calls != 2 || result.RepositoryResearch {
		t.Fatalf("search protocol: found=%v result=%+v calls=%d err=%v", found, result, calls, err)
	}
	dec := json.NewDecoder(&replies)
	for i, wantHitCount := range []int{1, 0, 0, 0} {
		var reply RepositorySearchReply
		if err := dec.Decode(&reply); err != nil || len(reply.Hits) != wantHitCount || (reply.Error != "") != (i == 1 || i == 3) || reply.Hits == nil {
			t.Fatalf("unexpected reply %d: %+v, %v", i, reply, err)
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("unexpected extra reply: %v, %v", extra, err)
	}
}

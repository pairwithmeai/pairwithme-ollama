package sandbox

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRelayBoundary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.RequestURI != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer worker-only" {
			t.Error("wrong route or authorization")
		}
		var request map[string]any
		if json.NewDecoder(r.Body).Decode(&request) != nil || request["model"] != "fixed" || request["max_tokens"] != float64(42) || request["stream"] != true || request["url"] != nil || request["tools"] == nil {
			t.Errorf("unexpected request: %v", request)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Diagnostic", "worker-only")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	endpoint := Endpoint{BaseURL: server.URL + "/v1", Token: "worker-only", Model: Model{ID: "fixed", MaxTokens: 42}}
	task, _ := json.Marshal(Task{Model: endpoint.Model})
	var replies, events bytes.Buffer
	chat := endpoint.relay(t.Context(), &replies, 1)
	body := []byte(`{"messages":[],"tools":[],"url":"http://other","model":"other","max_tokens":99999,"stream":false}`)
	reader, _ := StartEvents(&events)
	writer, _ := AcceptEvents(&events)
	writer.WriteEvent(&events, Event{Type: EventChat, Chat: body})
	writer.WriteEvent(&events, Event{Type: EventResult, Result: &Result{Outcome: OutcomeDone}})
	if _, err := readTaskResult(&events, reader, chat); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(replies.String(), "hello") || !strings.Contains(replies.String(), `"done":true`) {
		t.Fatal(replies.String())
	}
	for _, secret := range []string{server.URL, "worker-only"} {
		if strings.Contains(string(task)+replies.String(), secret) {
			t.Fatal("worker detail reached sandbox")
		}
	}
	if chat(body) == nil {
		t.Fatal("exceeded request budget")
	}
}

func TestRelayHidesFailures(t *testing.T) {
	for _, status := range []int{200, 307, 502} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Error("followed redirect")
			}
			w.Header().Set("Location", "/private")
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(status)
			io.WriteString(w, "data: {\"error\":\"private tunnel details\"}\n\n")
		}))
		endpoint := Endpoint{BaseURL: server.URL + "/v1", Token: "private"}
		var replies bytes.Buffer
		err := endpoint.relay(t.Context(), &replies, 1)([]byte(`{"messages":[]}`))
		server.Close()
		if err != nil || strings.TrimSpace(replies.String()) != `{"done":true,"failed":true}` {
			t.Fatalf("status %d: %s %v", status, replies.String(), err)
		}
	}
}

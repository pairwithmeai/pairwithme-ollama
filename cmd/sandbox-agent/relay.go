package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

// Pi's OpenAI client sees only a loopback endpoint and a dummy API key.
// Opted-in /ask runs can also use a repository lookup route on the same listener.
// Serialize requests and drain each reply even if the client disconnects,
// since the attach stream has a single stdin reader.
func startRelay(in io.Reader, send func([]byte), search func(sandbox.RepositorySearchRequest)) (string, func(), error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	var mu sync.Mutex
	dec := json.NewDecoder(in)
	server := &http.Server{ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if search != nil && r.Method == http.MethodPost && r.URL.Path == sandbox.RepositorySearchPath {
			var req sandbox.RepositorySearchRequest
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
			if err != nil || json.Unmarshal(body, &req) != nil || !req.Valid() {
				http.Error(w, "invalid repository lookup", http.StatusBadRequest)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Context().Err() != nil {
				return
			}
			search(req)
			var reply sandbox.RepositorySearchReply
			if err := dec.Decode(&reply); err != nil {
				http.Error(w, "repository search failed", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, sandbox.MaxChatBytes))
		if err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Context().Err() != nil {
			return
		}
		send(body)
		w.Header().Set("Content-Type", "text/event-stream")
		started := false
		for {
			var reply sandbox.ChatReply
			if dec.Decode(&reply) != nil || reply.Failed {
				if started {
					panic(http.ErrAbortHandler)
				}
				http.Error(w, "model request failed", http.StatusBadGateway)
				return
			}
			if reply.Done {
				io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			started = true
			io.WriteString(w, "data: "+reply.Data+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	go server.Serve(ln)
	return "http://" + ln.Addr().String() + "/v1", func() { _ = server.Close() }, nil
}

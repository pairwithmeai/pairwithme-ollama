package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// Endpoint stays in the worker. Never serialize tunnel credentials into a Task.
type Endpoint struct {
	Model   Model
	BaseURL string `json:"-"`
	Token   string `json:"-"`
}

const MaxChatBytes = 4 << 20

var errModelCallLimit = errors.New("sandbox model request limit reached")

type ChatReply struct {
	Data   string `json:"data,omitempty"`
	Done   bool   `json:"done,omitempty"`
	Failed bool   `json:"failed,omitempty"`
}

// Treat even a fabricated pod stdout event as untrusted. The worker owns
// the destination, route, headers, model, generation limit and call budget.
func (e Endpoint) relay(ctx context.Context, w io.Writer, remaining int) func([]byte) error {
	enc := json.NewEncoder(w)
	return func(body []byte) error {
		if remaining <= 0 {
			return errModelCallLimit
		}
		remaining--
		ok := e.stream(ctx, body, enc)
		return enc.Encode(ChatReply{Done: true, Failed: !ok})
	}
}

func (e Endpoint) stream(ctx context.Context, body []byte, enc *json.Encoder) bool {
	var input map[string]json.RawMessage
	if len(body) > MaxChatBytes || json.Unmarshal(body, &input) != nil || input["messages"] == nil {
		return false
	}
	payload := map[string]any{"model": e.Model.ID, "stream": true, "max_tokens": e.Model.MaxTokens}
	for _, key := range []string{"messages", "tools", "tool_choice", "temperature", "top_p", "stop", "stream_options", "reasoning_effort", "parallel_tool_calls"} {
		if value, ok := input[key]; ok {
			payload[key] = value
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.BaseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+e.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// Never forward gateway errors, headers, redirect locations or diagnostics.
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return false
	}
	lines := bufio.NewScanner(io.LimitReader(resp.Body, 16<<20))
	lines.Buffer(make([]byte, 4096), 1<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return true
		}
		var chunk struct {
			Choices []json.RawMessage `json:"choices"`
			Error   json.RawMessage   `json:"error"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil || chunk.Choices == nil || chunk.Error != nil {
			return false
		}
		if enc.Encode(ChatReply{Data: data}) != nil {
			return false
		}
	}
	return false
}

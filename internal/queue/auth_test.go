package queue

import (
	"context"
	"os"
	"testing"
)

func TestCommandAuthentication(t *testing.T) {
	path := t.TempDir() + "/key"
	if err := os.WriteFile(path, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAuthenticator(path); err == nil {
		t.Fatal("short key accepted")
	}
	if err := os.WriteFile(path, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	auth, err := LoadAuthenticator(path)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("event")
	sig := auth.Signature(data)
	for _, tc := range []struct {
		body, sig string
		accept    bool
	}{
		{"event", sig, true}, {"other", sig, false}, {"event", "", false}, {"event", "invalid", false},
	} {
		handled, acked := false, false
		handler := auth.Require(func(context.Context, Message) { handled = true })
		handler(t.Context(), Message{Data: []byte(tc.body), Attributes: map[string]string{SignatureAttribute: tc.sig}, Ack: func() { acked = true }})
		if handled != tc.accept || acked == handled {
			t.Errorf("handled=%v acked=%v", handled, acked)
		}
	}
}

package webhook

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/messaging"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/jbrisbin/pairwithme/internal/worker"
)

// Capture the actual service's broker output, including message attributes.
type commandCapture chan queue.Message

func (c commandCapture) Publish(_ context.Context, _ string, data []byte, attrs map[string]string) (string, error) {
	c <- queue.Message{Data: data, Attributes: attrs}
	return "test", nil
}
func (commandCapture) Close() error { return nil }

func TestWebhookToWorkerAuthentication(t *testing.T) {
	dir := t.TempDir()
	key, secret := filepath.Join(dir, "key"), filepath.Join(dir, "secret")
	if err := os.WriteFile(key, bytes.Repeat([]byte{1}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	listener := testListener(t)
	addr := listener.Addr().String()
	svc := New(Config{CommandKeyFile: key, GitHub: GitHubConfig{WebhookSecretFile: secret}, Server: ServerConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, ShutdownTimeout: time.Second, PublishTimeout: time.Second}})
	broker := make(commandCapture, 1)
	svc.openPublish = func(context.Context, string, string) (messaging.Publisher, error) { return broker, nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	listener.Close()
	go func() { done <- svc.Run(ctx) }()
	defer func() {
		cancel()
		if err := await(t, done); err != nil {
			t.Error(err)
		}
	}()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	url := "http://" + addr
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := client.Get(url + "/healthz")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	payload := signedComment(t, "@pairwithmeai /ask example", nil)
	request, err := http.NewRequest(http.MethodPost, url+"/webhook", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-GitHub-Event", "issue_comment")
	request.Header.Set("X-GitHub-Delivery", "test-delivery")
	request.Header.Set("X-Hub-Signature-256", sign("fixture", string(payload)))
	resp, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("webhook status %d", resp.StatusCode)
	}
	msg := <-broker
	auth, err := queue.LoadAuthenticator(key)
	if err != nil {
		t.Fatal(err)
	}
	calls, acks := 0, 0
	consumer := worker.Consumer{RepositoryID: 100, SenderIDs: []int64{101}, Ask: func(_ context.Context, d events.GitHubCommandDetected, question string) (sandbox.Result, error) {
		if d.DeliveryID != "test-delivery" || question != "/ask example" {
			t.Fatal("unexpected command")
		}
		calls++
		return sandbox.Result{Outcome: sandbox.OutcomeDone}, nil
	}}
	msg.Ack = func() { acks++ }
	msg.Nack = func() { t.Fatal("unexpected retry") }
	handle := auth.Require(consumer.Handle)
	handle(ctx, msg)
	if calls != 1 || acks != 1 {
		t.Fatal("signed command did not reach worker")
	}
	msg.Data = append(msg.Data, ' ')
	handle(ctx, msg)
	if calls != 1 || acks != 2 {
		t.Fatal("modified command was not discarded")
	}
}

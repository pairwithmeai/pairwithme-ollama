package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

type reactorFunc func(context.Context, int64, string, string, int64, string) error

func (f reactorFunc) SetCommentReaction(ctx context.Context, inst int64, repo, kind string, id int64, content string) error {
	return f(ctx, inst, repo, kind, id, content)
}

func TestCommentReactionLifecycle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"metadata":{"name":"sandbox"}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/attach"):
			// The test only needs to bring the container to running.
			w.WriteHeader(http.StatusForbidden)
		default:
			_, _ = io.WriteString(w, `{"status":{"containerStatuses":[{"name":"agent","state":{"running":{}}}]}}`)
		}
	}))
	defer srv.Close()
	kube := sandbox.New(srv.URL, "test", nil, func() (string, error) { return "test", nil })
	_, data := newTestCommandEvent(t, events.Ask, 8)
	gh := &fakeGitHub{}
	reactions := make(chan string, 4)
	acked := make(chan struct{})
	c := Consumer{RepositoryID: 3, SenderIDs: []int64{8}, GitHub: gh,
		Reactions: reactorFunc(func(ctx context.Context, inst int64, repo, kind string, id int64, content string) error {
			if inst != 1 || repo != "test/repo" || kind != "issue" || id != 6 {
				t.Errorf("reaction targeted %d %s %s %d", inst, repo, kind, id)
			}
			if content == github.ReactionEyes {
				// A slow reaction must not block the sandbox or settlement.
				select {
				case <-acked:
				case <-ctx.Done():
					t.Error("worker didn't acknowledge independently of reactions")
				}
			}
			reactions <- content
			return errors.New("best-effort reaction failure")
		}),
		Ask: func(ctx context.Context, d events.GitHubCommandDetected, question string) (sandbox.Result, error) {
			_, err := kube.Ask(ctx, sandbox.AgentPod{Image: "agent"}, d.DeliveryID, question, sandbox.Endpoint{}, time.Minute, 1)
			if !errors.Is(err, sandbox.ErrAttach) {
				t.Fatalf("expected mock attach failure, got %v", err)
			}
			return sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: "answer"}, nil
		},
	}
	c.Handle(t.Context(), queue.Message{Data: data, Ack: func() { close(acked) }, Nack: func() { t.Fatal("unexpected retry") }})
	if len(gh.posted) != 1 {
		t.Fatalf("posted %d replies, want 1", len(gh.posted))
	}
	check := func(want string) {
		t.Helper()
		select {
		case got := <-reactions:
			if got != want {
				t.Fatalf("got reaction %q, want %q", got, want)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("missing reaction %q", want)
		}
	}
	check(github.ReactionEyes)
	check(github.ReactionThumbsUp)
	check(github.ReactionRocket)

	gh.comments = []github.Comment{{Body: gh.posted[0]}}
	c.Ask = func(context.Context, events.GitHubCommandDetected, string) (sandbox.Result, error) {
		t.Fatal("redelivery restarted completed sandbox")
		return sandbox.Result{}, nil
	}
	c.Handle(t.Context(), queue.Message{Data: data, Ack: func() {}, Nack: func() { t.Fatal("unexpected retry") }})
	check(github.ReactionRocket)
}

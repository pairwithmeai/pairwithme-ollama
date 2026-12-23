package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func specEvent(t *testing.T, change func(*events.GitHubCommandDetected)) (events.GitHubCommandDetected, cloudevents.Event) {
	t.Helper()
	d := events.GitHubCommandDetected{
		DeliveryID: "spec-1", InstallationID: 37,
		Repository: events.RepositoryRef{ID: 3, FullName: "test/repo"},
		Target:     events.TargetRef{Number: 19, IsPullRequest: true},
		Comment:    events.CommentRef{Kind: "issue", ID: 12, URL: "https://github.com/test/repo/pull/19#issuecomment-12", Author: "author", Body: "/spec"},
		Sender:     "requester", SenderUserID: 8, Command: events.Spec,
	}
	change(&d)
	e, err := events.NewGitHubCommand(d, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return d, e
}

func handleSpecEvent(t *testing.T, c Consumer, e cloudevents.Event, wantAck bool) {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var ack, nack int
	c.Handle(t.Context(), queue.Message{Data: data, Ack: func() { ack++ }, Nack: func() { nack++ }})
	if ack+nack != 1 || (ack == 1) != wantAck {
		t.Fatalf("ack=%d nack=%d, want ack=%t", ack, nack, wantAck)
	}
}

type specGitHub struct {
	fakeGitHub
	t *testing.T
	d events.GitHubCommandDetected
}

func (gh *specGitHub) checkTarget(inst int64, repo string, number int64) {
	gh.t.Helper()
	if inst != gh.d.InstallationID || repo != gh.d.Repository.FullName || number != gh.d.Target.Number {
		gh.t.Fatalf("wrong target: installation=%d, repository=%s, number=%d", inst, repo, number)
	}
}

func (gh *specGitHub) Issue(ctx context.Context, inst int64, repo string, number int64) (github.Issue, error) {
	gh.checkTarget(inst, repo, number)
	return gh.fakeGitHub.Issue(ctx, inst, repo, number)
}

func (gh *specGitHub) RecentComments(ctx context.Context, inst int64, repo string, number int64, count, limit int) ([]github.Comment, error) {
	gh.checkTarget(inst, repo, number)
	if count != gh.issue.CommentCount || limit != maxThreadComments+2 {
		gh.t.Fatalf("wrong discussion bounds: count=%d limit=%d", count, limit)
	}
	return gh.fakeGitHub.RecentComments(ctx, inst, repo, number, count, limit)
}

func (gh *specGitHub) CreateComment(ctx context.Context, inst int64, repo string, number int64, body string) (int64, error) {
	gh.checkTarget(inst, repo, number)
	return gh.fakeGitHub.CreateComment(ctx, inst, repo, number, body)
}

func TestHandleSpec(t *testing.T) {
	for _, tc := range []struct{ name, body, guidance string }{
		{"bare", "/spec", ""},
		{"multiline", "/SPEC\nKeep the API.\n\n  Include migrations.", "Keep the API.\n\n  Include migrations."},
		{"full invocation", "@pairwithmeai /spec", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, e := specEvent(t, func(d *events.GitHubCommandDetected) { d.Comment.Body = tc.body })
			gh := &specGitHub{t: t, d: d}
			// Deliberately different header number/type: the event identifies the target.
			gh.issue = github.Issue{Number: 99, Title: "The title", Body: "The description", HTMLURL: "https://github.com/test/repo/pull/19", CommentCount: 3}
			gh.issue.User.Login = "owner"
			later := github.Comment{ID: 11, Body: "Later", HTMLURL: d.Comment.URL + "-later", CreatedAt: time.Unix(20, 0)}
			later.User.Login = "bob"
			earlier := github.Comment{ID: 13, Body: "Earlier", HTMLURL: d.Comment.URL + "-earlier", CreatedAt: time.Unix(10, 0)}
			earlier.User.Login = "alice"
			gh.comments = []github.Comment{later, {ID: d.Comment.ID, Body: tc.body}, earlier}
			var runs, resolutions int
			c := Consumer{RepositoryID: 3, SenderIDs: []int64{8}, GitHub: gh,
				ResolveSpec: func(_ context.Context, in SpecInput) *ReferenceContext {
					resolutions++
					if in.Description.Text != gh.issue.Body || in.Request.Text != tc.guidance {
						t.Fatalf("resolver did not receive the assembled input: %+v", in)
					}
					return &ReferenceContext{Sources: []ReferenceSource{{Status: "unavailable"}}}
				},
				Spec: func(_ context.Context, id string, in SpecInput) (sandbox.Result, error) {
					runs++
					if resolutions != 1 || in.References == nil || in.References.Sources[0].Status != "unavailable" {
						t.Fatalf("missing resolution before inference: %+v", in.References)
					}
					if id != d.DeliveryID || in.InstallationID != d.InstallationID || in.Repository != d.Repository || in.Target != d.Target || in.Requester != d.Sender || in.Request != (SpecSource{d.Comment.Author, d.Comment.URL, tc.guidance}) {
						t.Fatalf("wrong invocation: %+v", in)
					}
					if in.Truncated || in.Title != gh.issue.Title || in.Description != (SpecSource{"owner", gh.issue.HTMLURL, gh.issue.Body}) || len(in.Comments) != 2 || in.Comments[0] != (SpecSource{"alice", earlier.HTMLURL, earlier.Body}) || in.Comments[1] != (SpecSource{"bob", later.HTMLURL, later.Body}) {
						t.Fatalf("wrong thread: %+v", in)
					}
					return sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: "A spec"}, nil
				},
				Publish: func(_ context.Context, _ []byte, attrs map[string]string) error {
					if attrs["type"] != SpecResultType || attrs["id"] != d.DeliveryID {
						t.Fatalf("wrong result attributes: %+v", attrs)
					}
					return nil
				},
			}
			handleSpecEvent(t, c, e, true)
			if runs != 1 || len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], resultMarkerPrefix(d.DeliveryID)) {
				t.Fatalf("unexpected delivery: runs=%d posted=%v", runs, gh.posted)
			}
			gh.comments = append(gh.comments, github.Comment{ID: 20, Body: gh.posted[0]})
			gh.issue.CommentCount++
			handleSpecEvent(t, c, e, true)
			if runs != 1 || resolutions != 1 || len(gh.posted) != 1 {
				t.Fatal("redelivery resolved, inferred, or posted twice")
			}
		})
	}
}

func TestSpecIgnoresUnauthorizedAndUnsupportedEvents(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*events.GitHubCommandDetected)
	}{
		{"sender", func(d *events.GitHubCommandDetected) { d.SenderUserID++ }},
		{"repository", func(d *events.GitHubCommandDetected) { d.Repository.ID++ }},
		{"inline review comment", func(d *events.GitHubCommandDetected) { d.Comment.Kind = "review" }},
		{"other command", func(d *events.GitHubCommandDetected) { d.Command = events.Review }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e := specEvent(t, tc.change)
			c := Consumer{RepositoryID: 3, SenderIDs: []int64{8}, GitHub: &fakeGitHub{issueErr: errors.New("GitHub should not be called")}}
			handleSpecEvent(t, c, e, true)
		})
	}
}

func TestBuildSpecInputBounds(t *testing.T) {
	d, _ := specEvent(t, func(*events.GitHubCommandDetected) {})
	t.Run("comment count", func(t *testing.T) {
		comments := []github.Comment{{ID: d.Comment.ID, Body: d.Comment.Body}}
		// Same timestamp, reverse input order: ID breaks ties consistently.
		for i := maxThreadComments; i >= 0; i-- {
			comments = append(comments, github.Comment{ID: int64(100 + i), Body: fmt.Sprint(i)})
		}
		in := buildSpecInput(d, github.Issue{}, comments)
		if !in.Truncated || len(in.Comments) != maxThreadComments || in.Comments[0].Text != "1" || in.Comments[maxThreadComments-1].Text != fmt.Sprint(maxThreadComments) {
			t.Fatalf("wrong comment window: %+v", in)
		}
	})
	t.Run("upstream truncation", func(t *testing.T) {
		if !buildSpecInput(d, github.Issue{CommentCount: 100}, nil).Truncated {
			t.Fatal("missing truncation indication for unfetched comments")
		}
	})
	t.Run("text budget", func(t *testing.T) {
		in := buildSpecInput(d, github.Issue{Title: strings.Repeat("t", 513), Body: strings.Repeat("é", maxThreadBytes)}, []github.Comment{
			{ID: 99, Body: strings.Repeat("é", maxThreadBytes)}, {ID: 100, Body: "omitted"},
		})
		if !in.Truncated || len(in.Comments) != 1 || len(in.Title)+len(in.Description.Text)+len(in.Comments[0].Text) > maxThreadBytes {
			t.Fatal("expected a bounded, truncated thread")
		}
		for _, s := range []string{in.Title, in.Description.Text, in.Comments[0].Text} {
			if !strings.HasSuffix(s, "_(truncated)_") {
				t.Fatal("missing field truncation note")
			}
		}
	})
}

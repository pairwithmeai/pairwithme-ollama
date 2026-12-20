package events

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

func commandData() GitHubCommandDetected {
	return GitHubCommandDetected{
		DeliveryID: "delivery-123", InstallationID: 12345,
		Repository: RepositoryRef{ID: 100, FullName: "example/demo"}, Target: TargetRef{Number: 1},
		Comment: CommentRef{ID: 1001, URL: "https://github.com/example/demo/issues/1#issuecomment-1001", Author: "developer"}, Sender: "developer", Command: Spec,
	}
}
func TestCommandStructuredRoundTrip(t *testing.T) {
	now := time.Date(2026, 10, 16, 18, 0, 0, 0, time.UTC)
	for _, command := range []Command{Spec, Review, Implement, Cancel, Status} {
		d := commandData()
		d.Command = command
		d.Sender = "requesting-user"
		d.Target.IsPullRequest = command == Review
		e, err := NewGitHubCommand(d, now)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var envelope map[string]any
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope["specversion"] != "1.0" || envelope["type"] != GitHubCommandDetectedV2 || envelope["source"] != GitHubWebhookSource || envelope["id"] != d.DeliveryID || envelope["subject"] != "repositories/100/issues/1" || envelope["datacontenttype"] != "application/json" {
			t.Fatalf("invalid envelope: %s", body)
		}
		if _, ok := envelope["data"].(map[string]any); !ok {
			t.Fatalf("data is not a JSON object: %s", body)
		}
		var decoded cloudevents.Event
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		got, err := DecodeGitHubCommand(decoded)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, d) {
			t.Fatalf("round trip mismatch: %+v", got)
		}
		retry, err := NewGitHubCommand(d, now)
		if err != nil {
			t.Fatal(err)
		}
		if retry.ID() != e.ID() || retry.Source() != e.Source() {
			t.Fatal("retry identity changed")
		}
	}
}
func TestCommentKindCompatibility(t *testing.T) {
	for _, kind := range []string{"", "issue", "review", "unknown"} {
		d := commandData()
		d.Comment.Kind = kind
		e, err := NewGitHubCommand(d, time.Now())
		if kind == "unknown" {
			if err == nil {
				t.Fatal("accepted invalid kind")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeGitHubCommand(e)
		if err != nil || got.Comment.Kind != kind {
			t.Fatalf("%+v %v", got, err)
		}
	}
}

func TestInvalidCommandData(t *testing.T) {
	mutations := []func(*GitHubCommandDetected){
		func(d *GitHubCommandDetected) { d.DeliveryID = " " },
		func(d *GitHubCommandDetected) { d.Repository.ID = -1 }, func(d *GitHubCommandDetected) { d.Repository.FullName = "invalid" },
		func(d *GitHubCommandDetected) { d.Target.Number = 0 }, func(d *GitHubCommandDetected) { d.Comment.ID = 0 },
		func(d *GitHubCommandDetected) { d.Comment.URL = "http://github.com/comment" }, func(d *GitHubCommandDetected) { d.Comment.URL = "https://user:password@github.com/comment" },
		func(d *GitHubCommandDetected) { d.Comment.Author = "" }, func(d *GitHubCommandDetected) { d.Sender = "" },
		func(d *GitHubCommandDetected) { d.Command = "/unknown" },
		func(d *GitHubCommandDetected) { d.Command = "/plan" },
	}
	for _, command := range []Command{Spec, Status} {
		for i, mutate := range mutations {
			d := commandData()
			d.Command = command
			mutate(&d)
			if _, err := NewGitHubCommand(d, time.Now()); err == nil {
				t.Fatalf("accepted invalid %s data %d", command, i)
			}
			valid := commandData()
			valid.Command = command
			e, err := NewGitHubCommand(valid, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := e.SetData("application/json", d); err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeGitHubCommand(e); err == nil {
				t.Fatalf("decoded invalid %s data %d", command, i)
			}
		}
		d := commandData()
		d.Command = command
		if _, err := NewGitHubCommand(d, time.Time{}); err == nil {
			t.Fatalf("accepted missing time for %s", command)
		}
	}
}
func TestCommandRequiresPositiveInstallationID(t *testing.T) {
	for _, id := range []int64{0, -1} {
		d := commandData()
		e, err := NewGitHubCommand(d, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		d.InstallationID = id
		if _, err := NewGitHubCommand(d, time.Now()); err == nil || !strings.Contains(err.Error(), "installation ID") {
			t.Fatalf("construct with ID %d: %v", id, err)
		}
		if err := e.SetData("application/json", d); err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeGitHubCommand(e); err == nil || !strings.Contains(err.Error(), "installation ID") {
			t.Fatalf("decode with ID %d: %v", id, err)
		}
	}
}

func TestDecodeRejectsEnvelopeAndPayloadMismatch(t *testing.T) {
	for _, command := range []Command{Spec, Status} {
		for i, mutate := range []func(*cloudevents.Event){
			func(e *cloudevents.Event) { e.SetID("different") }, func(e *cloudevents.Event) { e.SetSource("https://other.example") },
			func(e *cloudevents.Event) { e.SetSubject("other") }, func(e *cloudevents.Event) { e.SetType("ai.pairwithme.github.command.detected.v1") },
			func(e *cloudevents.Event) { e.SetTime(time.Time{}) }, func(e *cloudevents.Event) { e.SetDataContentType("text/plain") },
			func(e *cloudevents.Event) { _ = e.SetData("application/json", map[string]any{"command": command}) },
			func(e *cloudevents.Event) { e.SetSpecVersion("0.3") },
			func(e *cloudevents.Event) { e.SetSubject("repositories/101/issues/1") },
			func(e *cloudevents.Event) { e.SetSubject("repositories/100/issues/2") },
		} {
			d := commandData()
			d.Command = command
			e, err := NewGitHubCommand(d, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			mutate(&e)
			if _, err := DecodeGitHubCommand(e); err == nil {
				t.Fatalf("accepted invalid %s envelope %d", command, i)
			}
		}
	}
}

func TestCommandSourcesAndOptionalBody(t *testing.T) {
	for _, source := range []string{GitHubWebhookSource, CLISource} {
		for _, body := range []string{"", "@pairwithmeai /spec\nPreserve <text> and Unicode: café"} {
			d := commandData()
			d.Comment.Body = body
			e, err := NewGitHubCommand(d, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if e.Source() != GitHubWebhookSource {
				t.Fatal("constructor default source changed")
			}
			e.SetSource(source)
			encoded, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			var decoded cloudevents.Event
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			got, err := DecodeGitHubCommand(decoded)
			if err != nil || got != d {
				t.Fatalf("source=%s round trip: %+v, %v", source, got, err)
			}
			var data struct {
				Comment map[string]json.RawMessage `json:"comment"`
			}
			if err := json.Unmarshal(decoded.Data(), &data); err != nil {
				t.Fatal(err)
			}
			if _, present := data.Comment["body"]; present != (body != "") {
				t.Fatal("optional body presence mismatch")
			}
			for _, mutate := range []func(*cloudevents.Event){
				func(e *cloudevents.Event) { e.SetID("other") },
				func(e *cloudevents.Event) { e.SetSubject("repositories/100/issues/2") },
				func(e *cloudevents.Event) { e.SetSource("pairwithme/unrelated") },
			} {
				invalid := decoded.Clone()
				mutate(&invalid)
				if _, err := DecodeGitHubCommand(invalid); err == nil {
					t.Fatal("accepted invalid identity, subject or source")
				}
			}
		}
	}
}

func TestCommandFixture(t *testing.T) {
	body, err := os.ReadFile("../../testdata/events/github-command-detected.v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var e cloudevents.Event
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatal(err)
	}
	d, err := DecodeGitHubCommand(e)
	if err != nil {
		t.Fatal(err)
	}
	if d.Command != Spec || d.DeliveryID != "local-unmarshal-001" {
		t.Fatalf("incorrect fixture: %+v", d)
	}
}

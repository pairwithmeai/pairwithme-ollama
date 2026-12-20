package events

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

func installationData() GitHubInstallationChanged {
	return GitHubInstallationChanged{
		DeliveryID: "delivery-123", ObservedAt: time.Date(2026, 11, 26, 11, 0, 0, 0, time.FixedZone("UTC-5", -5*60*60)),
		Installation: InstallationRef{ID: 12345, AppID: 678, Account: InstallationAccountRef{ID: 99, Login: "example", Type: "Organization"}},
		State:        "active", Installer: &InstallerRef{ID: 101, Login: "developer"},
		RepositoriesAdded:   []RepositoryRef{{ID: 100, FullName: "example/demo"}},
		RepositoriesRemoved: []RepositoryRef{{ID: 200, FullName: "example/old"}},
	}
}

func TestInstallationStructuredRoundTrip(t *testing.T) {
	d := installationData()
	e, err := NewGitHubInstallationChanged(d)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	const expected = `{
		"specversion":"1.0", "id":"delivery-123", "source":"https://pairwithme.ai/github/webhooks",
		"type":"ai.pairwithme.github.installation.changed.v1", "subject":"installations/12345",
		"time":"2026-11-26T16:00:00Z", "datacontenttype":"application/json",
		"data":{
			"delivery_id":"delivery-123", "observed_at":"2026-11-26T16:00:00Z",
			"installation":{"id":12345,"app_id":678,"account":{"id":99,"login":"example","type":"Organization"}},
			"state":"active", "installer":{"id":101,"login":"developer"},
			"repositories_added":[{"id":100,"full_name":"example/demo"}],
			"repositories_removed":[{"id":200,"full_name":"example/old"}]
		}
	}`
	var gotWire, wantWire map[string]any
	if err := json.Unmarshal(body, &gotWire); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &wantWire); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotWire, wantWire) {
		t.Fatalf("unexpected structured event: %s", body)
	}
	var decoded cloudevents.Event
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeGitHubInstallationChanged(decoded)
	d.ObservedAt = d.ObservedAt.UTC()
	if err != nil || !reflect.DeepEqual(got, d) {
		t.Fatalf("decoded %+v, error %v", got, err)
	}
	d.ObservedAt = d.ObservedAt.Add(time.Minute)
	retry, err := NewGitHubInstallationChanged(d)
	if err != nil || retry.ID() != e.ID() || retry.Source() != e.Source() || !retry.Time().Equal(d.ObservedAt) {
		t.Fatalf("redelivery changed identity or did not update observation time: %v, %v", retry.Context, err)
	}
}

func TestInstallationOptionalFields(t *testing.T) {
	d := installationData()
	d.State, d.Installer = "", nil
	d.RepositoriesAdded, d.RepositoriesRemoved = []RepositoryRef{}, nil
	d.Installation.Account.Type = "Enterprise"
	e, err := NewGitHubInstallationChanged(d)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := e.DataAs(&wire); err != nil {
		t.Fatal(err)
	}
	if len(wire) != 3 || wire["installation"] == nil || wire["delivery_id"] == nil || wire["observed_at"] == nil {
		t.Fatalf("unexpected required-only data: %s", e.Data())
	}
	got, err := DecodeGitHubInstallationChanged(e)
	if err != nil || got.Installation.Account.Type != "Enterprise" {
		t.Fatalf("account type not preserved: %+v, %v", got.Installation.Account, err)
	}
}

func TestInvalidInstallationData(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*GitHubInstallationChanged)
	}{
		{"blank delivery", func(d *GitHubInstallationChanged) { d.DeliveryID = " \t" }},
		{"oversized delivery", func(d *GitHubInstallationChanged) { d.DeliveryID = strings.Repeat("é", 129) }},
		{"missing observed time", func(d *GitHubInstallationChanged) { d.ObservedAt = time.Time{} }},
		{"zero installation ID", func(d *GitHubInstallationChanged) { d.Installation.ID = 0 }},
		{"negative installation ID", func(d *GitHubInstallationChanged) { d.Installation.ID = -1 }},
		{"zero app ID", func(d *GitHubInstallationChanged) { d.Installation.AppID = 0 }},
		{"zero account ID", func(d *GitHubInstallationChanged) { d.Installation.Account.ID = 0 }},
		{"blank account login", func(d *GitHubInstallationChanged) { d.Installation.Account.Login = " " }},
		{"missing account type", func(d *GitHubInstallationChanged) { d.Installation.Account.Type = "" }},
		{"unknown state", func(d *GitHubInstallationChanged) { d.State = "pending" }},
		{"zero installer ID", func(d *GitHubInstallationChanged) { d.Installer.ID = 0 }},
		{"blank installer login", func(d *GitHubInstallationChanged) { d.Installer.Login = " " }},
		{"zero added repository ID", func(d *GitHubInstallationChanged) { d.RepositoriesAdded[0].ID = 0 }},
		{"zero removed repository ID", func(d *GitHubInstallationChanged) { d.RepositoriesRemoved[0].ID = 0 }},
		{"invalid added repository name", func(d *GitHubInstallationChanged) { d.RepositoriesAdded[0].FullName = "example/" }},
		{"invalid removed repository name", func(d *GitHubInstallationChanged) { d.RepositoriesRemoved[0].FullName = "example/old repo" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := installationData()
			tc.mutate(&d)
			if _, err := NewGitHubInstallationChanged(d); err == nil {
				t.Fatal("constructor accepted invalid data")
			}
			e, err := NewGitHubInstallationChanged(installationData())
			if err != nil {
				t.Fatal(err)
			}
			if err := e.SetData("application/json", d); err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeGitHubInstallationChanged(e); err == nil {
				t.Fatal("decoder accepted invalid data")
			}
		})
	}
}

func TestInstallationDecodeRejectsInvalidEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*cloudevents.Event)
	}{
		{"missing ID", func(e *cloudevents.Event) { e.SetID("") }},
		{"mismatched ID", func(e *cloudevents.Event) { e.SetID("other") }},
		{"mismatched subject", func(e *cloudevents.Event) { e.SetSubject("installations/8") }},
		{"mismatched time", func(e *cloudevents.Event) { e.SetTime(e.Time().Add(time.Second)) }},
		{"missing time", func(e *cloudevents.Event) { e.SetTime(time.Time{}) }},
		{"non-webhook source", func(e *cloudevents.Event) { e.SetSource(CLISource) }},
		{"wrong type", func(e *cloudevents.Event) { e.SetType(GitHubCommandDetectedV2) }},
		{"wrong specversion", func(e *cloudevents.Event) { e.SetSpecVersion("0.3") }},
		{"wrong content type", func(e *cloudevents.Event) { e.SetDataContentType("text/plain") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := NewGitHubInstallationChanged(installationData())
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(&e)
			if _, err := DecodeGitHubInstallationChanged(e); err == nil {
				t.Fatal("decoder accepted invalid envelope")
			}
		})
	}
}

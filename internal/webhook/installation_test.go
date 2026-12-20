package webhook

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func installationFixture(t *testing.T, name string) []byte {
	t.Helper()
	payload, err := os.ReadFile("../../testdata/webhooks/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestInstallationDeliveriesArePublished(t *testing.T) {
	createdRepo := events.RepositoryRef{ID: 100, FullName: "example/demo"}
	addedRepo := events.RepositoryRef{ID: 200, FullName: "example/added"}
	removedRepo := events.RepositoryRef{ID: 300, FullName: "example/removed"}
	for _, tc := range []struct {
		fixture, event, state string
		installer             *events.InstallerRef
		added, removed        []events.RepositoryRef
	}{
		{"installation-created", "installation", "active", &events.InstallerRef{ID: 101, Login: "developer"}, []events.RepositoryRef{createdRepo}, nil},
		{"installation-suspend", "installation", "suspended", nil, nil, nil},
		{"installation-unsuspend", "installation", "active", nil, nil, nil},
		{"installation-deleted", "installation", "deleted", nil, nil, nil},
		{"installation-new-permissions-accepted", "installation", "active", nil, nil, nil},
		{"installation-repositories-added", "installation_repositories", "", nil, []events.RepositoryRef{addedRepo}, []events.RepositoryRef{removedRepo}},
		{"installation-repositories-removed", "installation_repositories", "", nil, nil, []events.RepositoryRef{removedRepo}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			rec := new(recorder)
			h := newHandler([]byte("secret"), rec.publish, time.Second)
			payload := installationFixture(t, tc.fixture)
			const delivery = "lifecycle-delivery"
			before := time.Now()
			w := send(h, payload, tc.event, delivery, "secret")
			if w.Code != http.StatusAccepted || len(rec.events) != 1 {
				t.Fatalf("status=%d published=%d: %s", w.Code, len(rec.events), w.Body.String())
			}
			wantAttrs := map[string]string{
				"type": "ai.pairwithme.github.installation.changed.v1", "source": events.GitHubWebhookSource,
				"id": delivery, "specversion": "1.0", "content-type": events.StructuredContentType,
			}
			if !reflect.DeepEqual(rec.attrs[0], wantAttrs) {
				t.Fatalf("attributes = %v, want %v", rec.attrs[0], wantAttrs)
			}
			got, err := events.DecodeGitHubInstallationChanged(rec.events[0])
			if err != nil {
				t.Fatal(err)
			}
			if got.ObservedAt.Location() != time.UTC || got.ObservedAt.Before(before) || got.ObservedAt.After(time.Now()) {
				t.Fatalf("invalid observation time %v", got.ObservedAt)
			}
			want := events.GitHubInstallationChanged{
				DeliveryID: delivery, ObservedAt: got.ObservedAt,
				Installation: events.InstallationRef{ID: 12345, AppID: 678, Account: events.InstallationAccountRef{ID: 99, Login: "example", Type: "Organization"}},
				State:        tc.state, Installer: tc.installer, RepositoriesAdded: tc.added, RepositoriesRemoved: tc.removed,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected published data: %s", rec.events[0].Data())
			}
		})
	}
}

func TestInstallationDeliveriesNotPublished(t *testing.T) {
	created := string(installationFixture(t, "installation-created"))
	added := string(installationFixture(t, "installation-repositories-added"))
	validDelivery := []string{"delivery"}
	for _, tc := range []struct {
		name, event, payload string
		deliveries           []string
		wrongSignature       bool
		status               int
	}{
		{"ignored installation", "installation", string(installationFixture(t, "installation-ignored")), nil, false, 204},
		{"ignored repository change", "installation_repositories", string(installationFixture(t, "installation-repositories-ignored")), nil, false, 204},
		{"malformed JSON", "installation", "{", validDelivery, false, 400},
		{"trailing JSON", "installation", created + "{}", validDelivery, false, 400},
		{"missing action", "installation", `{}`, validDelivery, false, 400},
		{"blank action", "installation", `{"action":"  "}`, validDelivery, false, 400},
		{"non-string action", "installation_repositories", `{"action":123}`, validDelivery, false, 400},
		{"null action", "installation_repositories", `{"action":null}`, validDelivery, false, 400},
		{"missing installation", "installation", `{"action":"suspend"}`, validDelivery, false, 400},
		{"bad app ID", "installation", strings.Replace(created, `"app_id": 678`, `"app_id": 0`, 1), validDelivery, false, 400},
		{"missing created sender", "installation", strings.Replace(created, `"sender"`, `"not_sender"`, 1), validDelivery, false, 400},
		{"bad created sender", "installation", strings.Replace(created, `"id": 101`, `"id": 0`, 1), validDelivery, false, 400},
		{"bad removed repository", "installation_repositories", strings.Replace(added, `"id": 300`, `"id": 0`, 1), validDelivery, false, 400},
		{"invalid added list", "installation_repositories", strings.Replace(added, `[{"id": 200, "full_name": "example/added"}]`, `"not a list"`, 1), validDelivery, false, 400},
		{"missing delivery ID", "installation", created, nil, false, 400},
		{"empty delivery ID", "installation", created, []string{""}, false, 400},
		{"blank delivery ID", "installation", created, []string{" "}, false, 400},
		{"duplicate delivery ID", "installation_repositories", added, []string{"delivery", "delivery"}, false, 400},
		{"wrong signature", "installation", created, validDelivery, true, 401},
		{"signature precedes parsing", "installation", "{", nil, true, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/webhook", strings.NewReader(tc.payload))
			req.Header.Set("X-GitHub-Event", tc.event)
			for _, delivery := range tc.deliveries {
				req.Header.Add("X-GitHub-Delivery", delivery)
			}
			secret := "secret"
			if tc.wrongSignature {
				secret = "wrong"
			}
			req.Header.Set("X-Hub-Signature-256", sign(secret, tc.payload))
			rec := new(recorder)
			w := httptest.NewRecorder()
			Handler([]byte("secret"), rec.publish).ServeHTTP(w, req)
			if w.Code != tc.status || len(rec.events) != 0 {
				t.Fatalf("status=%d published=%d: %s", w.Code, len(rec.events), w.Body.String())
			}
		})
	}
}

func TestInstallationPublishFailure(t *testing.T) {
	payload := installationFixture(t, "installation-created")
	for _, tc := range []struct {
		name    string
		publish Publish
	}{
		{"error", func(context.Context, []byte, map[string]string) error { return errors.New("private publisher error") }},
		{"timeout", func(ctx context.Context, _ []byte, _ map[string]string) error {
			select {
			case <-ctx.Done():
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Errorf("publish context: %v", ctx.Err())
				}
				return ctx.Err()
			case <-time.After(time.Second):
				t.Error("configured publish timeout did not take effect")
				return nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := newHandler([]byte("secret"), func(ctx context.Context, data []byte, attrs map[string]string) error {
				calls++
				return tc.publish(ctx, data, attrs)
			}, 10*time.Millisecond)
			w := send(h, payload, "installation", "delivery", "secret")
			if w.Code != http.StatusServiceUnavailable || calls != 1 || strings.Contains(w.Body.String(), "private publisher error") {
				t.Fatalf("status=%d calls=%d body=%q", w.Code, calls, w.Body.String())
			}
		})
	}
}

func TestInstallationLogsAndTrace(t *testing.T) {
	oldLogger := slog.Default()
	defer slog.SetDefault(oldLogger)
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	oldProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(oldProvider)
	defer provider.Shutdown(context.Background())

	const marker = "private-marker"
	payload := bytes.ReplaceAll(installationFixture(t, "installation-repositories-added"), []byte("example/added"), []byte("example/"+marker))
	rec := new(recorder)
	w := send(Handler([]byte("secret"), rec.publish), payload, "installation_repositories", "delivery", "secret")
	if w.Code != http.StatusAccepted || len(rec.events) != 1 {
		t.Fatalf("status=%d published=%d", w.Code, len(rec.events))
	}
	for _, field := range []string{`"event":"installation_repositories"`, `"delivery_id":"delivery"`, `"action":"added"`, `"installation_id":12345`, `"repositories_added_count":1`, `"repositories_removed_count":1`} {
		if !strings.Contains(logs.String(), field) {
			t.Fatalf("missing %s in log: %s", field, logs.String())
		}
	}
	if strings.Contains(logs.String(), marker) || strings.Contains(logs.String(), "example/removed") || strings.Contains(logs.String(), sign("secret", string(payload))) {
		t.Fatalf("log leaked payload or signature: %s", logs.String())
	}
	parent := trace.SpanContextFromContext(events.ExtractTrace(context.Background(), rec.events[0]))
	spans := exporter.GetSpans()
	if len(spans) != 2 || spans[0].Name != "webhook.publish" || spans[1].Name != "webhook.request" ||
		spans[0].Parent.SpanID() != spans[1].SpanContext.SpanID() || !parent.IsRemote() ||
		parent.TraceID() != spans[0].SpanContext.TraceID() || parent.SpanID() != spans[0].SpanContext.SpanID() {
		t.Fatalf("incorrect publish trace: propagated=%v spans=%v", parent, spans)
	}
}

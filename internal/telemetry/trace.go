// Package telemetry configures the control-plane OTLP exporter. It is never
// used by sandbox pods, which have neither Google credentials nor egress.
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"cloud.google.com/go/auth/credentials"
	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/messaging"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	googleHost = "telemetry.googleapis.com"
	tracesPath = "/v1/traces"
)

// Start installs tracing only when an operator specifies a destination project.
// Publishing is asynchronous; export failures cannot affect a job's outcome.
func Start(ctx context.Context, service, project, credentialsFile string) (func(), error) {
	if project == "" {
		return func() {}, nil
	}
	if err := messaging.ValidateProject(project); err != nil {
		return nil, errors.New("--trace-project must be a Google Cloud project ID")
	}
	creds, err := credentials.DetectDefault(&credentials.DetectOptions{
		Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"}, CredentialsFile: credentialsFile,
	})
	if err != nil {
		return nil, errors.New("configure Google ADC for OTLP export")
	}
	exporter, err := newGoogleExporter(ctx, googleTransport{project: project, base: http.DefaultTransport, token: func(ctx context.Context) (string, error) {
		token, err := creds.Token(ctx)
		if err != nil {
			return "", errors.New("obtain Google access token for OTLP export")
		}
		return token.Value, nil
	}})
	if err != nil {
		return nil, errors.New("initialize Google OTLP exporter")
	}
	previous := otel.GetTracerProvider()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithIDGenerator(events.IDGenerator{}),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
		sdktrace.WithResource(resource.NewSchemaless(
			attribute.String("service.name", service), attribute.String("gcp.project_id", project),
		)),
		sdktrace.WithBatcher(exporter, sdktrace.WithExportTimeout(8*time.Second)),
	)
	otel.SetTracerProvider(provider)
	return func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		if err := provider.Shutdown(shutdown); err != nil {
			slog.Warn("OpenTelemetry trace flush did not finish")
		}
		otel.SetTracerProvider(previous)
	}, nil
}

func newGoogleExporter(ctx context.Context, transport googleTransport) (sdktrace.SpanExporter, error) {
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       8 * time.Second,
	}
	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL("https://"+googleHost+tracesPath),
		otlptracehttp.WithHTTPClient(client), otlptracehttp.WithTimeout(8*time.Second),
		otlptracehttp.WithHeaders(map[string]string{}),
	)
	if err != nil {
		return nil, err
	}
	return applicationExporter{exporter}, nil
}

type googleTransport struct {
	base    http.RoundTripper
	project string
	token   func(context.Context) (string, error)
}

func (t googleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != googleHost || r.URL.EscapedPath() != tracesPath || r.URL.RawQuery != "" || r.URL.User != nil {
		return nil, errors.New("unexpected Google OTLP destination")
	}
	bearer, err := t.token(r.Context())
	if err != nil {
		return nil, err
	}
	request := r.Clone(r.Context())
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("X-Goog-User-Project", t.project)
	return t.base.RoundTrip(request)
}

// Do not export automatically instrumented client spans or unknown fields.
// Provider and tool errors can echo secrets; use only application-owned status.
type applicationExporter struct{ sdktrace.SpanExporter }

func (e applicationExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		switch span.InstrumentationScope().Name {
		case "pairwithme/workflow", "pairwithme/sandbox":
			out = append(out, safeSpan{span})
		}
	}
	if len(out) == 0 {
		return nil
	}
	if err := e.SpanExporter.ExportSpans(ctx, out); err != nil {
		return errors.New("Google OTLP trace export failed")
	}
	return nil
}

type safeSpan struct{ sdktrace.ReadOnlySpan }

func (s safeSpan) Attributes() []attribute.KeyValue {
	var out []attribute.KeyValue
	for _, a := range events.ExportTraceAttributes(s.ReadOnlySpan.Attributes()) {
		if a.Key != "pairwithme.tool.summary" {
			out = append(out, a)
		}
	}
	return out
}
func (s safeSpan) Events() []sdktrace.Event { return nil }
func (s safeSpan) Links() []sdktrace.Link   { return nil }
func (s safeSpan) Status() sdktrace.Status {
	status := s.ReadOnlySpan.Status()
	if status.Code == codes.Error {
		switch status.Description {
		case "operation_failed", "deadline_exceeded", "webhook_failed", "will_retry", "sandbox_failed",
			"turn_failed", "tool_failed", "stage_failed", "incomplete_progress", "call_limit", "model_request_failed":
		default:
			status.Description = "operation_failed"
		}
	} else {
		status.Description = ""
	}
	return status
}

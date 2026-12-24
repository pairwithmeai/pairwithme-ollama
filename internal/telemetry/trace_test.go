package telemetry

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGoogleOTLPExport(t *testing.T) {
	var calls int
	transport := googleTransport{project: "trace-project", token: func(context.Context) (string, error) { return "test-access-token", nil },
		base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != http.MethodPost || r.URL.String() != "https://telemetry.googleapis.com/v1/traces" ||
				r.Header.Get("Authorization") != "Bearer test-access-token" || r.Header.Get("X-Goog-User-Project") != "trace-project" ||
				r.Header.Get("Content-Type") != "application/x-protobuf" {
				t.Fatalf("invalid Google OTLP request: %s %s", r.Method, r.URL)
			}
			defer r.Body.Close()
			body, err := io.ReadAll(r.Body)
			var req collector.ExportTraceServiceRequest
			if err != nil || proto.Unmarshal(body, &req) != nil {
				t.Fatal("invalid OTLP body")
			}
			var count int
			for _, rs := range req.ResourceSpans {
				for _, scope := range rs.ScopeSpans {
					for _, span := range scope.Spans {
						count++
						attrs := span.GetAttributes()
						if span.GetName() != "worker.run" || len(attrs) != 1 || attrs[0].GetKey() != "pairwithme.github.delivery_id" ||
							attrs[0].GetValue().GetStringValue() != "delivery-123" || len(span.Events) != 0 {
							t.Fatalf("invalid exported span: %s", span)
						}
					}
				}
			}
			if count != 1 {
				t.Fatalf("exported %d spans", count)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/x-protobuf"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}
	exporter, err := newGoogleExporter(t.Context(), transport)
	if err != nil {
		t.Fatal(err)
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer provider.Shutdown(context.Background())
	_, span := provider.Tracer("pairwithme/workflow").Start(t.Context(), "worker.run")
	span.SetAttributes(attribute.String("delivery.id", "delivery-123"), attribute.String("prompt", "sensitive"), attribute.String("tool.summary", "private file"))
	span.AddEvent("raw error")
	span.End()
	_, foreign := provider.Tracer("library").Start(t.Context(), "foreign-span")
	foreign.End()
	if calls != 1 {
		t.Fatalf("expected one Google OTLP request, got %d", calls)
	}

	req, _ := http.NewRequestWithContext(t.Context(), "POST", "https://wrong.example/v1/traces", nil)
	if _, err := transport.RoundTrip(req); err == nil || calls != 1 {
		t.Fatal("unexpected destination accepted")
	}
}

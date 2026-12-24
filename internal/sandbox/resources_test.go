package sandbox

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWorkerSandboxPodResources(t *testing.T) {
	for _, tc := range []struct {
		name, task, cpu, memory, wantCPU, wantMemory, wantWork string
	}{
		{name: "ask defaults", task: "ask", wantCPU: "500m", wantMemory: "1Gi", wantWork: "1Gi"},
		{name: "ask CPU only", task: "ask", cpu: "250m", wantCPU: "250m", wantMemory: "1Gi", wantWork: "1Gi"},
		{name: "spec overrides", task: "spec", cpu: "250m", memory: "512Mi", wantCPU: "250m", wantMemory: "512Mi", wantWork: "1Gi"},
		{name: "implement defaults", task: "implement", wantCPU: "2", wantMemory: "8Gi", wantWork: "8Gi"},
		{name: "implement memory only", task: "implement", memory: "2Gi", wantCPU: "2", wantMemory: "2Gi", wantWork: "8Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type manifest struct {
				Spec struct {
					Containers []struct {
						Resources map[string]map[string]string
					}
				}
			}
			manifests := make(chan manifest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var p manifest
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/namespaces/test/pods" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				} else if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Errorf("decode manifest: %v", err)
				} else {
					manifests <- p
				}
				// End the run after inspecting pod creation; no attach required.
				w.WriteHeader(http.StatusForbidden)
			}))
			defer server.Close()
			c := New(server.URL, "test", nil, func() (string, error) { return "test", nil })
			pod := AgentPod{Image: "example/test", CPU: tc.cpu, Memory: tc.memory}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			switch tc.task {
			case "ask":
				_, _ = c.Ask(ctx, pod, "run", "prompt", Endpoint{}, time.Minute, 1)
			case "spec":
				_, _ = c.Spec(ctx, pod, "run", "prompt", Endpoint{}, time.Minute, 1)
			case "implement":
				_, _ = c.Implement(ctx, pod, "run", "prompt", nil, []byte("archive"), Endpoint{}, time.Minute, 1)
			}
			select {
			case p := <-manifests:
				if len(p.Spec.Containers) != 1 {
					t.Fatalf("unexpected containers: %v", p.Spec.Containers)
				}
				want := map[string]string{"cpu": tc.wantCPU, "memory": tc.wantMemory, "ephemeral-storage": tc.wantWork}
				res := p.Spec.Containers[0].Resources
				if !maps.Equal(res["requests"], want) || !maps.Equal(res["limits"], want) {
					t.Errorf("got %v, want requests and limits each %v", res, want)
				}
			default:
				t.Fatal("worker did not send pod manifest")
			}
		})
	}
}

package sandbox

import (
	"sort"
	"time"
)

// AgentPod is a restricted gVisor pod for one run. It has no service-account
// token, a read-only root and a writable /work emptyDir. The cluster must
// enforce a sandbox egress policy.
type AgentPod struct {
	Name     string
	Image    string
	Deadline time.Duration
	CPU      string
	Memory   string
	WorkSize string
	Env      map[string]string
	Labels   map[string]string
	DNS      bool // Enable cluster DNS for a TLS model endpoint.
}

// Manifest returns the pod object. The agent reads its task from stdin, so
// stdin stays open (stdinOnce false) until the agent has read it.
func (p AgentPod) Manifest() map[string]any {
	if p.CPU == "" {
		p.CPU = "2"
	}
	if p.Memory == "" {
		p.Memory = "8Gi"
	}
	if p.WorkSize == "" {
		p.WorkSize = "8Gi"
	}
	if p.Deadline <= 0 {
		p.Deadline = 2 * time.Hour
	}
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "pairwithme-worker",
		"app.kubernetes.io/name":       "pairwithme-agent",
		"pairwithme.dev/role":          "agent",
	}
	for k, v := range p.Labels {
		labels[k] = v
	}
	quantity := map[string]string{"cpu": p.CPU, "memory": p.Memory, "ephemeral-storage": p.WorkSize}
	security := map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	env := []any{}
	for _, k := range sortedKeys(p.Env) {
		env = append(env, map[string]string{"name": k, "value": p.Env[k]})
	}
	container := map[string]any{
		"name": "agent", "image": p.Image, "stdin": true, "stdinOnce": false, "tty": false,
		"env": env, "securityContext": security, "resources": map[string]any{"requests": quantity, "limits": quantity},
		"volumeMounts": []any{map[string]any{"name": "work", "mountPath": "/work"}},
	}
	dnsPolicy := "None"
	if p.DNS {
		dnsPolicy = "ClusterFirst"
	}
	manifest := map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": p.Name, "labels": labels},
		"spec": map[string]any{
			"restartPolicy": "Never", "runtimeClassName": "gvisor", "serviceAccountName": "pairwithme-sandbox",
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"dnsPolicy":                     dnsPolicy,
			"activeDeadlineSeconds":         int64(p.Deadline / time.Second),
			"terminationGracePeriodSeconds": 15,
			"securityContext": map[string]any{
				"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
				"seccompProfile": map[string]string{"type": "RuntimeDefault"},
			},
			"volumes":    []any{map[string]any{"name": "work", "emptyDir": map[string]any{"sizeLimit": p.WorkSize}}},
			"containers": []any{container},
		},
	}
	if !p.DNS {
		manifest["spec"].(map[string]any)["dnsConfig"] = map[string]any{"nameservers": []string{"127.0.0.1"}}
	}
	return manifest
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

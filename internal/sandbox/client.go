// Package sandbox launches isolated pods and attaches to their stdio.

package sandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrInfrastructure means the sandbox namespace cannot be used.
var ErrInfrastructure = errors.New("sandbox unavailable")

// Client talks to the Kubernetes API for one namespace.
type Client struct {
	base, namespace string
	client          *http.Client
	tls             *tls.Config
	token           func() (string, error)
	poll            time.Duration
}

// InCluster uses the pod's service account to reach the API server.
func InCluster(namespace string) (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if port == "" {
		port = "443"
	}
	if net.ParseIP(host) == nil {
		return nil, fmt.Errorf("%w: in-cluster API configuration is missing", ErrInfrastructure)
	}
	ca, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("%w: Kubernetes API CA unavailable", ErrInfrastructure)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("%w: invalid Kubernetes API CA", ErrInfrastructure)
	}
	tc := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return New("https://"+net.JoinHostPort(host, port), namespace, tc, func() (string, error) {
		data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/token")
		return strings.TrimSpace(string(data)), err
	}), nil
}

// New builds a client. token is read on every request.
func New(base, namespace string, tc *tls.Config, token func() (string, error)) *Client {
	transport := &http.Transport{TLSClientConfig: tc}
	return &Client{base: strings.TrimRight(base, "/"), namespace: namespace, tls: tc, token: token, poll: time.Second,
		client: &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *Client) api(ctx context.Context, method, path string, input, out any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	token, err := c.token()
	if err != nil {
		return ErrInfrastructure
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: Kubernetes API request failed", ErrInfrastructure)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound && method == http.MethodDelete {
		return nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &StatusError{Status: res.StatusCode, err: fmt.Errorf("%w: Kubernetes API HTTP %d", ErrInfrastructure, res.StatusCode)}
	}
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil || json.Unmarshal(data, out) != nil {
		return ErrInfrastructure
	}
	return nil
}

// StatusError is a Kubernetes API response outside 2xx. errors.Is still
// matches ErrInfrastructure.
type StatusError struct {
	Status int
	err    error
}

func (e *StatusError) Error() string { return e.err.Error() }
func (e *StatusError) Unwrap() error { return e.err }

// CreatePod posts a pod manifest and returns its name.
func (c *Client) CreatePod(ctx context.Context, manifest map[string]any) (string, error) {
	var created struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := c.api(ctx, http.MethodPost, "/api/v1/namespaces/"+c.namespace+"/pods", manifest, &created); err != nil {
		return "", err
	}
	if created.Metadata.Name == "" {
		return "", ErrInfrastructure
	}
	return created.Metadata.Name, nil
}

// DeletePod removes a pod. A missing pod is success.
func (c *Client) DeletePod(ctx context.Context, name string) error {
	return c.api(ctx, http.MethodDelete, "/api/v1/namespaces/"+c.namespace+"/pods/"+name, map[string]any{"gracePeriodSeconds": 0}, nil)
}

// PodPhase returns the pod phase, or "" when the pod is gone.
func (c *Client) PodPhase(ctx context.Context, name string) (string, error) {
	var pod struct {
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	err := c.api(ctx, http.MethodGet, "/api/v1/namespaces/"+c.namespace+"/pods/"+name, nil, &pod)
	if err != nil {
		return "", err
	}
	return pod.Status.Phase, nil
}

// ErrImagePull means the sandbox image cannot be pulled, for example because
// the pinned digest is not in the registry. Waiting longer will not help.
var ErrImagePull = errors.New("sandbox image cannot be pulled")

// imagePullFailures are container waiting reasons that will not resolve on
// their own. ErrImagePull alone is not one: the kubelet retries it, and only
// reports ImagePullBackOff once a retry has failed too.
var imagePullFailures = map[string]bool{"ImagePullBackOff": true, "InvalidImageName": true, "ErrImageNeverPull": true}

// WaitRunning polls until the named container is running. It returns
// ErrImagePull as soon as the image is known to be unpullable.
func (c *Client) WaitRunning(ctx context.Context, name, container string) error {
	for {
		var pod struct {
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
					State struct {
						Running *struct{} `json:"running"`
						Waiting *struct {
							Reason  string `json:"reason"`
							Message string `json:"message"`
						} `json:"waiting"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		}
		if err := c.api(ctx, http.MethodGet, "/api/v1/namespaces/"+c.namespace+"/pods/"+name, nil, &pod); err != nil {
			return err
		}
		if pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded" {
			return fmt.Errorf("%w: pod %s", ErrInfrastructure, strings.ToLower(pod.Status.Phase))
		}
		for _, st := range pod.Status.ContainerStatuses {
			if st.Name != container {
				continue
			}
			if st.State.Running != nil {
				return nil
			}
			if w := st.State.Waiting; w != nil && imagePullFailures[w.Reason] {
				return fmt.Errorf("%w: %s %s: %s", ErrImagePull, w.Reason, st.Image, w.Message)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.poll):
		}
	}
}

// Attach opens stdin and stdout for a container. stdinOnce is false: the
// process keeps running after the caller detaches.
func (c *Client) Attach(ctx context.Context, name, container string) (io.ReadWriteCloser, error) {
	u, err := url.Parse(c.base)
	if err != nil {
		return nil, ErrInfrastructure
	}
	q := url.Values{"container": {container}, "stdin": {"true"}, "stdout": {"true"}, "stderr": {"false"}}
	u.Path = "/api/v1/namespaces/" + c.namespace + "/pods/" + name + "/attach"
	u.RawQuery = q.Encode()
	token, err := c.token()
	if err != nil {
		return nil, ErrInfrastructure
	}
	return Dial(ctx, u, c.tls, token)
}

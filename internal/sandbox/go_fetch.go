package sandbox

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	GoFetchTimeout = 5 * time.Minute
	MaxGoManifest  = 1 << 20
	maxGoResponse  = 64 << 20
	maxGoRequests  = 4096
	goProxyHost    = "proxy.golang.org"
	GoFetchEvent   = "go_module_get"
)

type GoManifests struct {
	Mod []byte
	Sum []byte
}

type GoFetchReply struct {
	Status int
	Size   int64
}

var (
	moduleArtifact = regexp.MustCompile(`^/[a-z0-9!._~-]+(?:/[a-z0-9!._~-]+)*/@v/v[0-9][a-zA-Z0-9.!_+~-]*\.(mod|info|zip)$`)
	sumEndpoint    = regexp.MustCompile(`^/sumdb/sum\.golang\.org/(supported|latest|tile/[a-zA-Z0-9._/-]+|lookup/[a-z0-9!._~/-]+@v[0-9][a-zA-Z0-9.!_+~-]*)$`)
	moduleVersion  = regexp.MustCompile(`^[a-zA-Z0-9._~/-]{1,512}@v[0-9][a-zA-Z0-9._+~-]{0,254}$`)
)

func goModulePath(p string) bool {
	return len(p) <= 1024 && path.Clean(p) == p && moduleArtifact.MatchString(p)
}
func validGoFetchPath(p string) bool {
	return goModulePath(p) || len(p) <= 1024 && path.Clean(p) == p && sumEndpoint.MatchString(p)
}
func ValidGoModuleVersion(s string) bool { return moduleVersion.MatchString(s) }

// GoDependencyError contains only a validated module/version, not upstream
// errors, URLs, or output controlled by the checkout.
type GoDependencyError struct{ Module, Problem string }

func (e *GoDependencyError) Error() string {
	if e.Problem != "" {
		return e.Problem
	}
	if ValidGoModuleVersion(e.Module) {
		module, version, _ := strings.Cut(e.Module, "@")
		return "Could not prepare Go module " + module + " at version " + version
	}
	return "Could not prepare pinned Go modules (check go.mod and committed go.sum)"
}

func goUpstream() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 45 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		// The public module proxy redirects large ZIPs to its artifact bucket.
		if len(via) != 1 || via[0].URL.Host != goProxyHost || !goModulePath(via[0].URL.Path) || !strings.HasSuffix(via[0].URL.Path, ".zip") ||
			req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Host != "storage.googleapis.com" ||
			!strings.HasPrefix(req.URL.Path, "/proxy-golang-org-prod/") || path.Clean(req.URL.Path) != req.URL.Path {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

// FetchGoModules runs Go's resolver in a separate sandbox with the same
// deny-all policy. The worker relays only the public Go proxy protocol, and
// builds the cache from upstream responses, never from pod-writable files.
func (c *Client) FetchGoModules(ctx context.Context, pod AgentPod, input GoManifests, dir string, dst io.Writer) error {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	pod.Name, pod.Deadline = "pwm-go-fetch-"+hex.EncodeToString(id[:]), GoFetchTimeout+time.Minute
	manifest := pod.Manifest()
	spec := manifest["spec"].(map[string]any)
	spec["containers"].([]any)[0].(map[string]any)["args"] = []string{"--fetch-go-modules"}
	if _, err := c.CreatePod(ctx, manifest); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := c.DeletePod(cleanup, pod.Name); err != nil {
			slog.WarnContext(cleanup, "Go fetch pod cleanup failed", "pod", pod.Name)
		}
	}()
	if err := c.WaitRunning(ctx, pod.Name, "agent"); err != nil {
		return err
	}
	stream, err := c.Attach(ctx, pod.Name, "agent")
	if err != nil {
		return err
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	wire, err := StartEvents(stream)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(input)
	if err != nil || len(input.Mod) == 0 || len(input.Mod) > MaxGoManifest || len(input.Sum) > MaxGoManifest {
		return errors.New("invalid Go dependency manifests")
	}
	if _, err := stream.Write(append(payload, '\n')); err != nil {
		return err
	}
	httpClient := goUpstream()
	defer httpClient.CloseIdleConnections()
	return relayGoFetch(ctx, stream, wire, httpClient, dir, dst)
}

func relayGoFetch(ctx context.Context, stream io.ReadWriter, wire *EventStream, client *http.Client, dir string, dst io.Writer) error {
	lines := bufio.NewScanner(stream)
	lines.Buffer(make([]byte, 4096), 16<<10)
	tw := tar.NewWriter(dst)
	seen := make(map[string]bool)
	scratch, err := os.CreateTemp(dir, "go-proxy-response-*")
	if err != nil {
		return err
	}
	defer os.Remove(scratch.Name())
	defer scratch.Close()
	var total int64
	for i := 0; i <= maxGoRequests && lines.Scan(); i++ {
		event, err := wire.OpenEvent(lines.Bytes())
		if err != nil {
			return err
		}
		switch event.Type {
		case EventResult:
			if event.Result == nil {
				return errors.New("missing Go fetch result")
			}
			if event.Result.Outcome == OutcomeDone {
				return tw.Close()
			}
			if event.Result.Reason == "local_replace" {
				return &GoDependencyError{Problem: "Local Go module replacements are not supported by the dependency cache"}
			}
			return &GoDependencyError{Module: event.Result.Reason}
		case GoFetchEvent:
			p := event.Msg
			if i == maxGoRequests || !validGoFetchPath(p) {
				return errors.New("invalid or excessive Go module proxy requests")
			}
			if err := scratch.Truncate(0); err != nil {
				return err
			}
			if _, err := scratch.Seek(0, io.SeekStart); err != nil {
				return err
			}
			reply, err := requestGoArtifact(ctx, client, p, scratch, MaxGoBundleBytes-total)
			if err != nil {
				return err
			}
			total += reply.Size
			if reply.Status == http.StatusOK && goModulePath(p) && !seen[p] {
				if err := tw.WriteHeader(&tar.Header{Name: p[1:], Mode: 0444, Size: reply.Size, Typeflag: tar.TypeReg}); err != nil {
					return err
				}
				if _, err := io.Copy(tw, io.NewSectionReader(scratch, 0, reply.Size)); err != nil {
					return err
				}
				seen[p] = true
			}
			if err := json.NewEncoder(stream).Encode(reply); err != nil {
				return err
			}
			if _, err := io.CopyN(stream, io.NewSectionReader(scratch, 0, reply.Size), reply.Size); err != nil {
				return err
			}
		default:
			return errors.New("unexpected Go fetch event")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("Go fetch sandbox exited without a result")
}

func requestGoArtifact(ctx context.Context, client *http.Client, p string, w io.Writer, remaining int64) (GoFetchReply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+goProxyHost+p, nil)
	if err != nil {
		return GoFetchReply{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return GoFetchReply{Status: http.StatusBadGateway}, nil
	}
	defer resp.Body.Close()
	code := resp.StatusCode
	if code != http.StatusOK {
		if code != http.StatusNotFound && code != http.StatusGone {
			code = http.StatusBadGateway
		}
		return GoFetchReply{Status: code}, nil
	}
	limit := min(int64(maxGoResponse), remaining)
	if resp.ContentLength > limit {
		return GoFetchReply{}, errors.New("Go module proxy download exceeds byte budget")
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return GoFetchReply{}, fmt.Errorf("read Go module proxy response: %w", err)
	}
	if n > limit {
		return GoFetchReply{}, errors.New("Go module proxy download exceeds byte budget")
	}
	return GoFetchReply{Status: code, Size: n}, nil
}

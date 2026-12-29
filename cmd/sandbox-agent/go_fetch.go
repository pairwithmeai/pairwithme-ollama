package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

// runGoModuleFetch runs only the pinned Go tool. The loopback GOPROXY uses
// attach to request public module data from the worker; it has no pod egress.
func runGoModuleFetch(ctx context.Context, root string, in *bufio.Reader, out io.Writer, wire *sandbox.EventStream) {
	result := sandbox.Result{Outcome: sandbox.OutcomeFailed}
	var transfer sync.Mutex
	defer func() {
		transfer.Lock()
		defer transfer.Unlock()
		_ = wire.WriteEvent(out, sandbox.Event{Type: sandbox.EventResult, Result: &result})
	}()
	line, err := in.ReadSlice('\n')
	var manifests sandbox.GoManifests
	if err != nil || json.Unmarshal(line, &manifests) != nil || len(manifests.Mod) == 0 || len(manifests.Mod) > sandbox.MaxGoManifest || len(manifests.Sum) > sandbox.MaxGoManifest {
		return
	}
	dir, err := os.MkdirTemp(root, "go-fetch-")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	for name, data := range map[string][]byte{"go.mod": manifests.Mod, "go.sum": manifests.Sum} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		transfer.Lock()
		defer transfer.Unlock()
		if r.Context().Err() != nil {
			return
		}
		if err := wire.WriteEvent(out, sandbox.Event{Type: sandbox.GoFetchEvent, Msg: r.URL.Path}); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		line, err := in.ReadSlice('\n')
		var reply sandbox.GoFetchReply
		if err != nil || json.Unmarshal(line, &reply) != nil || reply.Size < 0 || reply.Size > sandbox.MaxGoBundleBytes || reply.Status < 200 || reply.Status > 599 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(reply.Size, 10))
		w.WriteHeader(reply.Status)
		body := &io.LimitedReader{R: in, N: reply.Size}
		_, _ = io.Copy(w, body)
		// A cancelled HTTP request must not desynchronize the attached stream.
		_, _ = io.Copy(io.Discard, body)
	})}
	stopped := make(chan struct{})
	go func() { _ = server.Serve(listener); close(stopped) }()
	defer func() { _ = server.Close(); <-stopped }()
	// For modern Go modules the root requirements already enumerate the
	// selected build graph. "all" also resolves modules outside that graph
	// and can add unrelated, uncommitted checksums.
	cmd := exec.CommandContext(ctx, "go", "mod", "download", "-json")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GOPATH=" + filepath.Join(dir, "gopath"), "GOCACHE=" + filepath.Join(dir, "build"),
		"GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS=-modcacherw", "GOPROXY=http://" + listener.Addr().String(), "GOSUMDB=sum.golang.org"}
	inspect := exec.CommandContext(ctx, "go", "mod", "edit", "-json")
	inspect.Dir, inspect.Env = cmd.Dir, cmd.Env
	data, err := inspect.Output()
	var mod struct {
		Replace []struct{ New struct{ Version string } }
	}
	if err != nil || json.Unmarshal(data, &mod) != nil {
		return
	}
	for _, replacement := range mod.Replace {
		if replacement.New.Version == "" {
			result.Reason = "local_replace"
			return
		}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return
	}
	dec := json.NewDecoder(stdout)
	failed := false
	for {
		var item struct{ Path, Version, Error string }
		if err := dec.Decode(&item); err != nil {
			if err != io.EOF {
				failed = true
				_, _ = io.Copy(io.Discard, stdout)
			}
			break
		}
		if item.Error != "" {
			failed = true
			if result.Reason == "" && sandbox.ValidGoModuleVersion(item.Path+"@"+item.Version) {
				result.Reason = item.Path + "@" + item.Version
			}
		}
	}
	if cmd.Wait() != nil || failed {
		return
	}
	// The actual offline checkout must be able to verify the same dependencies.
	// Do not silently generate a new, unpublished set of manifests on a miss.
	for name, data := range map[string][]byte{"go.mod": manifests.Mod, "go.sum": manifests.Sum} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got, data) {
			return
		}
	}
	result.Outcome = sandbox.OutcomeDone
}

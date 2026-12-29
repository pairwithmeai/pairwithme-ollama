package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeModuleTar(t *testing.T, files map[string]string, gzipArchive bool) []byte {
	t.Helper()
	var b bytes.Buffer
	var w io.Writer = &b
	gz := gzip.NewWriter(&b)
	if gzipArchive {
		w = gz
	}
	tw := tar.NewWriter(w)
	for name, text := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gzipArchive {
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

type fakeGoStore map[string][]byte

func (s fakeGoStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	if b, ok := s[key]; ok {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
	return nil, ErrGoBundleMiss
}
func (s fakeGoStore) PutIfAbsent(_ context.Context, key string, r io.Reader) error {
	if _, ok := s[key]; ok {
		return errors.New("unexpected duplicate cache write")
	}
	b, err := io.ReadAll(r)
	if err == nil {
		s[key] = b
	}
	return err
}

func TestGoCacheColdWarmAndScoped(t *testing.T) {
	ctx := context.Background()
	store := fakeGoStore{}
	entry := "example.org/lib/@v/v1.0.0.mod"
	artifact := "module example.org/lib\n"
	tarball := makeModuleTar(t, map[string]string{entry: artifact}, false)
	fetches := 0
	cache := NewGoModuleCache(store, "go-image", t.TempDir(), func(_ context.Context, m GoManifests, w io.Writer) error {
		if len(m.Mod) == 0 || !bytes.HasPrefix(m.Mod, []byte("module example.org/root")) {
			t.Fatalf("unexpected input %q", m.Mod)
		}
		fetches++
		_, err := w.Write(tarball)
		return err
	})
	archive := func(version, source string) []byte {
		return makeModuleTar(t, map[string]string{"go.mod": "module example.org/root\nrequire example.org/lib " + version + "\n", "go.sum": "checksum", "main.go": source}, true)
	}
	for _, tc := range []struct {
		install, repo int64
		version, src  string
		want          int
	}{
		{1, 2, "v1.0.0", "first", 1}, {1, 2, "v1.0.0", "second", 1}, {1, 3, "v1.0.0", "second", 2}, {2, 2, "v1.0.0", "second", 3}, {1, 2, "v1.1.0", "first", 4},
	} {
		bundle, err := cache.Prepare(ctx, tc.install, tc.repo, archive(tc.version, tc.src))
		if err != nil || fetches != tc.want {
			t.Fatalf("prepare: %v, fetches=%d want %d", err, fetches, tc.want)
		}
		dest, err := InstallGoBundle(ctx, io.NewSectionReader(bundle.File, 0, bundle.Size), bundle.Size, bundle.SHA256, t.TempDir())
		bundle.Close()
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dest, entry))
		if err != nil || string(got) != artifact {
			t.Fatalf("bundle installed: %q, %v", got, err)
		}
	}
	if b, err := cache.Prepare(ctx, 1, 2, makeModuleTar(t, map[string]string{"README.md": "no go"}, true)); b != nil || err != nil {
		t.Fatalf("non-Go: %v %v", b, err)
	}
	if _, err := cache.Prepare(ctx, 1, 2, makeModuleTar(t, map[string]string{"go.work": "go 1.26"}, true)); err == nil {
		t.Fatal("workspace accepted")
	}
	fail := NewGoModuleCache(store, "other-image", t.TempDir(), func(_ context.Context, _ GoManifests, w io.Writer) error {
		_, _ = w.Write(tarball)
		return &GoDependencyError{Module: "example.org/lib@v1.0.0"}
	})
	if _, err := fail.Prepare(ctx, 1, 2, archive("v1.0.0", "first")); err == nil || len(store) != 4 {
		t.Fatalf("failed fetch saved: %v; %d cache objects", err, len(store))
	}
}

func TestInstallGoBundleRejectsTraversalAndDigest(t *testing.T) {
	for _, entry := range []string{"../test", "example.org/lib/@v/v1.0.0.mod"} {
		t.Run(entry, func(t *testing.T) {
			b := makeModuleTar(t, map[string]string{entry: "contents"}, false)
			bundle, err := NewGoBundle(t.TempDir(), bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			defer bundle.Close()
			root := t.TempDir()
			digest := bundle.SHA256
			if !strings.HasPrefix(entry, "../") {
				digest = strings.Repeat("0", 64)
			}
			if _, err := InstallGoBundle(context.Background(), bytes.NewReader(b), int64(len(b)), digest, root); err == nil {
				t.Fatal("invalid bundle accepted")
			}
			if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
				t.Fatalf("failure left files: %v %v", files, err)
			}
		})
	}
}

type goRoundTrip func(*http.Request) (*http.Response, error)

func (f goRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGoFetchProtocolAndUpstreamRestrictions(t *testing.T) {
	for _, p := range []string{"//example.org/a/@v/v1.2.3.zip", "/example.org/a/../b/@v/v1.2.3.zip", "/example.org/a/@v/list", "/example.org/a/@v/v1.2.3.zip?x=1", "/sumdb/elsewhere/supported", "/example.org/a/@v/%2e.zip"} {
		if validGoFetchPath(p) {
			t.Errorf("accepted %q", p)
		}
	}
	entry := "/example.org/!foo/@v/v1.2.3+incompatible.mod"
	if !validGoFetchPath(entry) || !validGoFetchPath("/sumdb/sum.golang.org/tile/8/0/x001/123") {
		t.Fatal("valid escaped module or checksum path rejected")
	}
	client := goUpstream()
	client.Transport = goRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Host != "proxy.golang.org" || r.URL.Path != entry {
			t.Errorf("bad upstream request: %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: 200, ContentLength: 4, Body: io.NopCloser(strings.NewReader("data"))}, nil
	})
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	_ = a.SetDeadline(time.Now().Add(5 * time.Second))
	_ = b.SetDeadline(time.Now().Add(5 * time.Second))
	type received struct {
		payload string
		err     error
	}
	response := make(chan received, 1)
	go func() {
		w, err := AcceptEvents(b)
		if err != nil {
			response <- received{err: err}
			return
		}
		if err = w.WriteEvent(b, Event{Type: GoFetchEvent, Msg: entry}); err != nil {
			response <- received{err: err}
			return
		}
		var r GoFetchReply
		dec := json.NewDecoder(b)
		if err = dec.Decode(&r); err != nil {
			response <- received{err: err}
			return
		}
		payload := make([]byte, 5)
		_, err = io.ReadFull(io.MultiReader(dec.Buffered(), b), payload)
		if err == nil && (r.Status != 200 || r.Size != 4) {
			err = errors.New("invalid response header")
		}
		if err == nil {
			err = w.WriteEvent(b, Event{Type: EventResult, Result: &Result{Outcome: OutcomeDone}})
		}
		response <- received{string(payload), err}
	}()
	wire, err := StartEvents(a)
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err = relayGoFetch(context.Background(), a, wire, client, t.TempDir(), &data); err != nil {
		t.Fatal(err)
	}
	if got := <-response; got.err != nil || got.payload != "\ndata" {
		t.Fatalf("response: %+v", got)
	}
	tr := tar.NewReader(&data)
	if h, err := tr.Next(); err != nil || h.Name != entry[1:] {
		t.Fatalf("artifact: %v %v", h, err)
	}
	if content, err := io.ReadAll(tr); err != nil || string(content) != "data" {
		t.Fatalf("artifact: %q %v", content, err)
	}
}

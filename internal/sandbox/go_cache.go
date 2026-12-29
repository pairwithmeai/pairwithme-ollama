package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// GoBundleStore supports immutable objects. The worker owns storage credentials.
type GoBundleStore interface {
	Open(context.Context, string) (io.ReadCloser, error)
	PutIfAbsent(context.Context, string, io.Reader) error
}

var ErrGoBundleMiss = errors.New("Go module bundle cache miss")

type GoModuleCache struct {
	Store   GoBundleStore
	Image   string
	Scratch string
	Fetch   func(context.Context, GoManifests, io.Writer) error
	// Limit cold preparation per process; a second delivery checks storage again
	// after taking the slot, rather than launching a duplicate fetch pod.
	cold chan struct{}
}

func NewGoModuleCache(store GoBundleStore, image, scratch string, fetch func(context.Context, GoManifests, io.Writer) error) *GoModuleCache {
	return &GoModuleCache{Store: store, Image: image, Scratch: scratch, Fetch: fetch, cold: make(chan struct{}, 1)}
}

// Prepare returns nil for a checkout without a root Go module. The caller owns
// the returned bundle. Workspace and local replacements are not a cache input.
func (c *GoModuleCache) Prepare(ctx context.Context, installation, repository int64, archive []byte) (*GoBundle, error) {
	if installation <= 0 || repository <= 0 {
		return nil, errors.New("Go module cache requires repository and installation IDs")
	}
	input, err := readGoManifests(archive)
	if err != nil || len(input.Mod) == 0 {
		return nil, err
	}
	key := goCacheKey(installation, repository, c.Image, input)
	hit, err := c.restore(ctx, key)
	if !errors.Is(err, ErrGoBundleMiss) {
		return hit, err
	}
	select {
	case c.cold <- struct{}{}:
		defer func() { <-c.cold }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	hit, err = c.restore(ctx, key)
	if !errors.Is(err, ErrGoBundleMiss) {
		return hit, err
	}
	f, err := os.CreateTemp(c.Scratch, "go-modules-building-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	out := &cappedGoWriter{Writer: f, remaining: MaxGoBundleBytes}
	if err := c.Fetch(ctx, input, out); err != nil {
		return nil, err
	}
	n := MaxGoBundleBytes - out.remaining
	if n < 1024 {
		return nil, errors.New("Go module fetch returned an invalid bundle")
	}
	bundle, err := NewGoBundle(c.Scratch, io.NewSectionReader(f, 0, n))
	if err != nil {
		return nil, err
	}
	if err := c.Store.PutIfAbsent(ctx, key, io.NewSectionReader(bundle.File, 0, bundle.Size)); err != nil {
		bundle.Close()
		return nil, err
	}
	slog.InfoContext(ctx, "Go module cache populated", "bytes", bundle.Size)
	return bundle, nil
}

type cappedGoWriter struct {
	io.Writer
	remaining int64
}

func (w *cappedGoWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("Go module bundle exceeds byte limit")
	}
	n, err := w.Writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (c *GoModuleCache) restore(ctx context.Context, key string) (*GoBundle, error) {
	r, err := c.Store.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	bundle, err := NewGoBundle(c.Scratch, r)
	if err == nil {
		slog.InfoContext(ctx, "Go module cache hit", "bytes", bundle.Size)
	}
	return bundle, err
}

func goCacheKey(installation, repository int64, image string, m GoManifests) string {
	h := sha256.New()
	for _, p := range [][]byte{[]byte(image), m.Mod, m.Sum} {
		_, _ = h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(p))))
		_, _ = h.Write(p)
	}
	return fmt.Sprintf("go-modules/v1/%d/%d/%x.tar", installation, repository, h.Sum(nil))
}

func readGoManifests(archive []byte) (GoManifests, error) {
	var m GoManifests
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return m, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, err
		}
		switch h.Name {
		case "go.mod", "go.sum", "go.work":
			if seen[h.Name] || h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > MaxGoManifest {
				return m, errors.New("invalid Go dependency manifest")
			}
			seen[h.Name] = true
			if h.Name == "go.work" {
				continue
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return m, err
			}
			if h.Name == "go.mod" {
				m.Mod = data
			} else {
				m.Sum = data
			}
		}
	}
	if seen["go.work"] {
		return m, &GoDependencyError{Problem: "Go workspaces are not supported by the dependency cache"}
	}
	if seen["go.mod"] && len(strings.TrimSpace(string(m.Mod))) == 0 {
		return m, &GoDependencyError{}
	}
	return m, nil
}

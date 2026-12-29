package sandbox

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const MaxGoBundleBytes = 256 << 20

// GoBundle is a bounded, temporary Go file-proxy snapshot. The caller owns it.
type GoBundle struct {
	File   *os.File
	Size   int64
	SHA256 string
}

func (b *GoBundle) Close() {
	name := b.File.Name()
	_ = b.File.Close()
	_ = os.Remove(name)
}

func NewGoBundle(dir string, r io.Reader) (*GoBundle, error) {
	f, err := os.CreateTemp(dir, "go-modules-*")
	if err != nil {
		return nil, err
	}
	b := &GoBundle{File: f}
	h := sha256.New()
	b.Size, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(r, MaxGoBundleBytes+1))
	if err == nil && (b.Size == 0 || b.Size > MaxGoBundleBytes) {
		err = errors.New("invalid Go module bundle size")
	}
	if err != nil {
		b.Close()
		return nil, err
	}
	b.SHA256 = hex.EncodeToString(h.Sum(nil))
	return b, nil
}

// InstallGoBundle exposes only regular Go proxy protocol files, and checks the
// transport digest before returning the directory to the implementation agent.
func InstallGoBundle(ctx context.Context, r io.Reader, size int64, digest, root string) (string, error) {
	if size < 1024 || size > MaxGoBundleBytes || len(digest) != 64 {
		return "", errors.New("invalid Go module bundle header")
	}
	dir, err := os.MkdirTemp(root, "go-proxy-")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	h := sha256.New()
	limited := &io.LimitedReader{R: r, N: size}
	hashed := io.TeeReader(limited, h)
	tr := tar.NewReader(hashed)
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		entry, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || i >= maxGoRequests || entry.Typeflag != tar.TypeReg || !goModulePath("/"+entry.Name) || entry.Size < 0 || entry.Size > maxGoResponse {
			return "", errors.New("invalid Go module bundle entry")
		}
		file := filepath.Join(dir, filepath.FromSlash(entry.Name))
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			return "", err
		}
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0444)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(f, tr)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return "", err
		}
	}
	if limited.N != 0 || hex.EncodeToString(h.Sum(nil)) != digest {
		return "", errors.New("Go module bundle digest or size mismatch")
	}
	ok = true
	return dir, nil
}

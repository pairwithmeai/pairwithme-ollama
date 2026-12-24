package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
)

func archiveFixture(t *testing.T, entries ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := io.CopyN(tw, strings.NewReader(strings.Repeat("x", int(h.Size))), h.Size); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImplementationArchiveRepack(t *testing.T) {
	root := tar.Header{Name: "repo-sha/", Typeflag: tar.TypeDir, Mode: 0o755}
	valid := tar.Header{Name: "repo-sha/bin/run", Typeflag: tar.TypeReg, Size: 1, Mode: 0o777}
	archive := archiveFixture(t, tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "github-commit"}}, root, valid,
		tar.Header{Name: "repo-sha/../escape", Typeflag: tar.TypeReg, Size: 1},
		tar.Header{Name: "repo-sha/.GiT/config", Typeflag: tar.TypeReg},
		tar.Header{Name: "repo-sha/symlink", Typeflag: tar.TypeSymlink, Linkname: "/tmp"},
		tar.Header{Name: "repo-sha/hardlink", Typeflag: tar.TypeLink, Linkname: "repo-sha/bin/run"},
		tar.Header{Name: "repo-sha/large", Typeflag: tar.TypeReg, Size: implementationFileBytes + 1},
	)
	got, err := repackImplementationArchive(bytes.NewReader(archive))
	if err != nil || got.Omitted != 5 || len(got.Files) != 1 || got.Files["bin/run"] != (TreeFile{Path: "bin/run", Mode: "100755", Type: "blob", SHA: "c1b0730e0133447badcfd47fd144e254807b06e1"}) {
		t.Fatalf("repack: files=%+v omitted=%d err=%v", got.Files, got.Omitted, err)
	}
	r, err := gzip.NewReader(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil || h.Name != "bin/run" || h.Mode != 0o755 || h.Typeflag != tar.TypeReg {
		t.Fatalf("unexpected repacked header: %+v %v", h, err)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected extra file: %v", err)
	}
	for _, invalid := range [][]byte{archiveFixture(t, root, valid, valid), archiveFixture(t, root, tar.Header{Name: "another/path", Typeflag: tar.TypeReg}), bytes.Clone(archive[:len(archive)-1])} {
		if _, err := repackImplementationArchive(bytes.NewReader(invalid)); !errors.Is(err, ErrImplementationSource) {
			t.Errorf("accepted invalid archive: %v", err)
		}
	}
}

func TestImplementationArchiveRedirectHosts(t *testing.T) {
	api, _ := url.Parse("https://api.github.com")
	for raw, allowed := range map[string]bool{
		"https://codeload.github.com/archive?token=signed": true,
		"https://api.github.com/archive":                   true,
		"https://codeload.github.com.evil.test/repo":       false,
		"https://codeload.github.com:8080/":                false,
		"http://codeload.github.com/":                      false,
		"https://user:pass@codeload.github.com/repo":       false,
		"https://127.0.0.1/no":                             false,
	} {
		u, _ := url.Parse(raw)
		if got := archiveHostAllowed(api, u); got != allowed {
			t.Errorf("host for %q: allowed=%v, want %v", raw, got, allowed)
		}
	}
}

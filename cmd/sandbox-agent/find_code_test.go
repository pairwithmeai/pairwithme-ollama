package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestFindCodeRelayIndexesSkillsAndKeepsChatFraming(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, path := range []string{"cmd/sandbox-agent/skills.go", "cmd/sandbox-agent/run.go", "cmd/sandbox-agent/skills_test.go"} {
		data, err := os.ReadFile(filepath.Join("../..", path))
		if err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	var wire bytes.Buffer
	enc := json.NewEncoder(&wire)
	enc.Encode(sandbox.RepositorySearchReply{CodeArchive: &sandbox.CodeArchiveHeader{
		Revision: sha, Size: int64(archive.Len()), Digest: fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())), Partial: true,
	}})
	wire.Write(archive.Bytes())
	enc.Encode(sandbox.RepositorySearchReply{}) // later query uses the same index
	enc.Encode(sandbox.ChatReply{Data: "chunk"})
	enc.Encode(sandbox.ChatReply{Done: true})
	search := &codeSearch{scratch: t.TempDir()}
	base, closeRelay, err := startRelay(&wire, func([]byte) {}, func(sandbox.RepositorySearchRequest) {}, search)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()
	post := func(route, input string) []byte {
		t.Helper()
		resp, err := http.Post(base+route, "application/json", strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("relay: %s: %v (%s)", resp.Status, err, data)
		}
		return data
	}
	for _, query := range []string{"repositorySkillPaths", "skills"} {
		data := post("/repository-search", fmt.Sprintf(`{"code_query":%q}`, query))
		var reply sandbox.RepositorySearchReply
		if err := json.Unmarshal(data, &reply); err != nil || reply.Error != "" || reply.CodeArchive != nil || reply.Code == nil || reply.Code.Revision != sha || !reply.Code.Partial {
			t.Fatalf("unexpected search reply: %s (%v)", data, err)
		}
		found := map[string]bool{}
		for _, hit := range reply.Code.Matches {
			body, err := os.ReadFile(filepath.Join("../..", hit.Path))
			if err != nil || hit.StartLine <= 0 || hit.EndLine < hit.StartLine {
				t.Fatalf("invalid excerpt: %+v (%v)", hit, err)
			}
			lines := strings.Split(string(body), "\n")
			if got := strings.TrimSuffix(hit.Text, "\n"); got != strings.Join(lines[hit.StartLine-1:hit.EndLine], "\n") {
				t.Fatalf("bad line references: %+v", hit)
			}
			found[hit.Path] = true
		}
		if !found["cmd/sandbox-agent/skills.go"] || !found["cmd/sandbox-agent/run.go"] {
			t.Fatalf("did not find both the skill loader and its call site: %v", found)
		}
	}
	if entries, err := os.ReadDir(search.scratch); err != nil || len(entries) != 0 {
		t.Fatalf("the checkout was not removed: %v %v", entries, err)
	}
	if got := string(post("/chat/completions", `{}`)); got != "data: chunk\n\ndata: [DONE]\n\n" {
		t.Fatalf("archive corrupted subsequent chat framing: %q", got)
	}
}

func TestCodeIndexBounds(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	write("oversize.txt", strings.Repeat("x", maxCodeFile+1)+"OversizeNeedle")
	write("binary.bin", "BinaryNeedle\x00")
	for i := range maxCodeHits + 1 {
		write(fmt.Sprintf("%02d.txt", i), "a\nneedle\nb\nc\nd\n")
	}
	search := codeSearch{revision: strings.Repeat("b", 40)}
	search.index(t.Context(), root)
	result, msg := search.lookup(t.Context(), "needle")
	if msg != "" || !result.Partial || len(result.Matches) != maxCodeHits {
		t.Fatalf("expected partial capped results: %+v %q", result, msg)
	}
	if got := result.Matches[0]; got.Path != "00.txt" || got.StartLine != 2 || got.EndLine != 4 || got.Text != "needle\nb\nc\n" {
		t.Fatalf("unexpected excerpt: %+v", got)
	}
	for _, term := range []string{"oversizeneedle", "binaryneedle"} {
		if got, msg := search.lookup(t.Context(), term); msg != "" || len(got.Matches) != 0 || !got.Partial {
			t.Fatalf("unexpected %q results: %+v %q", term, got, msg)
		}
	}
}

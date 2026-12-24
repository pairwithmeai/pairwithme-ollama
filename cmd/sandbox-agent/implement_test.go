package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestImplementationAgentExportsWorkingTree(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	pi := filepath.Join(root, "pi")
	// Exercise the agent's real intake, local Git base and export against a
	// stand-in for Pi RPC. The script only manipulates disposable test files.
	script := `#!/bin/sh
set -eu
read -r prompt
printf 'updated\n' > tracked
chmod +x tracked
rm removed
printf 'added\n' > new
ln -s tracked symlink
printf '{"summary":"Changed files.","tests":["test passed"]}' > "$PAIRWITHME_WORK/done.json"
printf '{"type":"turn_end"}\n'
`
	if err := os.WriteFile(pi, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var archive, input bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, path := range []string{"tracked", "removed"} {
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: 4}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte("old\n"))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	task := sandbox.Task{RunID: "implement-test", Model: sandbox.Model{ID: "ollama", API: "openai-completions"}, Prompt: "implement test issue", Tools: []string{"read", "bash", "edit", "write", "done", "blocked"}, Export: true, TimeoutSecs: 15,
		ArchiveSize: int64(archive.Len()), ArchiveSHA256: fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))}
	if err := json.NewEncoder(&input).Encode(task); err != nil {
		t.Fatal(err)
	}
	input.Write(archive.Bytes())
	var logs []string
	result := execute(t.Context(), Config{WorkRoot: root, PiPath: pi, GitPath: git, SendChat: func([]byte) { t.Error("fake pi should not call the model") }}, bufio.NewReader(&input), func(log string) { logs = append(logs, log) })
	if result.Outcome != sandbox.OutcomeDone || len(result.Changes) != 3 || len(result.Rejected) != 1 || result.Rejected[0].Path != "symlink" {
		t.Fatalf("unexpected export: %+v; logs %v", result, logs)
	}
	newFile, removed, updated := result.Changes[0], result.Changes[1], result.Changes[2]
	if newFile.Path != "new" || newFile.Mode != "100644" || string(newFile.Content) != "added\n" || removed.Path != "removed" || !removed.Delete || updated.Path != "tracked" || updated.Mode != "100755" || string(updated.Content) != "updated\n" {
		t.Fatalf("bad changes: %+v", result.Changes)
	}
}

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
	"slices"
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
while [ "$#" -gt 0 ] && [ "$1" != '--skill' ]; do shift; done
[ "$#" -eq 2 ] && [ "$2" = './.pairwithmeai/skills/example/SKILL.md' ] && [ -f "$2" ] || exit 1
read -r prompt
printf '{"type":"turn_start"}\n'
printf 'updated\n' > tracked
chmod +x tracked
rm removed
printf 'added\n' > new
ln -s tracked symlink
printf '{"summary":"Changed files.","tests":["test passed"]}' > "$PAIRWITHME_WORK/done.json"
printf '{"type":"turn_end","message":{"role":"assistant","stopReason":"toolUse","usage":{"input":8,"output":4}}}\n'
`
	if err := os.WriteFile(pi, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var archive, input bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for path, content := range map[string]string{
		"tracked":                               "old\n",
		"removed":                               "old\n",
		".pairwithmeai/skills/example/SKILL.md": "---\nname: example\ndescription: Use for this test.\n---\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	task := sandbox.Task{RunID: "implement-test", Model: sandbox.Model{ID: "ollama", API: "openai-completions"}, Prompt: "implement test issue", Tools: []string{"read", "bash", "edit", "write", "done", "blocked"}, Export: true, ReportProgress: true, TimeoutSecs: 15,
		ArchiveSize: int64(archive.Len()), ArchiveSHA256: fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))}
	if err := json.NewEncoder(&input).Encode(task); err != nil {
		t.Fatal(err)
	}
	input.Write(archive.Bytes())
	var logs, phases []string
	result := execute(t.Context(), Config{WorkRoot: root, PiPath: pi, GitPath: git,
		SendChat: func([]byte) { t.Error("fake pi should not call the model") },
		Progress: func(p sandbox.Progress) {
			phases = append(phases, p.Phase)
			if p.Phase == "turn_end" && (p.Turn != 1 || p.OutputTokens != 4 || p.StopReason != "toolUse") {
				t.Errorf("unexpected turn metadata: %+v", p)
			}
		},
	}, bufio.NewReader(&input), func(log string) { logs = append(logs, log) })
	if !slices.Equal(phases, []string{"prepare_start", "prepare_end", "turn_start", "turn_end", "export_start", "export_end"}) {
		t.Errorf("unexpected harness phases: %v", phases)
	}
	if result.Outcome != sandbox.OutcomeDone || len(result.Changes) != 3 || len(result.Rejected) != 1 || result.Rejected[0].Path != "symlink" {
		t.Fatalf("unexpected export: %+v; logs %v", result, logs)
	}
	newFile, removed, updated := result.Changes[0], result.Changes[1], result.Changes[2]
	if newFile.Path != "new" || newFile.Mode != "100644" || string(newFile.Content) != "added\n" || removed.Path != "removed" || !removed.Delete || updated.Path != "tracked" || updated.Mode != "100755" || string(updated.Content) != "updated\n" {
		t.Fatalf("bad changes: %+v", result.Changes)
	}
}

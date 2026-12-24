package sandbox

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestImplementationTask(t *testing.T) {
	archive := []byte("source-archive")
	model := Model{API: "openai-completions", ID: "ollama"}
	task, err := newImplementTask("request-id", `{"request":"external-input"}`, map[string]string{"issue.json": `{}`, "spec.md": "exact spec"}, archive, model, 30*time.Minute, 60)
	if err != nil || !task.Export || task.Model != model || task.TimeoutSecs != 1800 || task.MaxTurns != 60 || task.ArchiveSize != int64(len(archive)) || task.ArchiveSHA256 != fmt.Sprintf("%x", sha256.Sum256(archive)) ||
		!slices.Equal(task.Tools, []string{"read", "bash", "edit", "write", "done", "blocked"}) || strings.Contains(task.Instructions, "external-input") || !strings.Contains(task.Instructions, "requires_decision") || task.Context["spec.md"] != "exact spec" {
		t.Fatalf("unexpected task: %+v, err=%v", task, err)
	}
}

func TestImplementationResultWireLimit(t *testing.T) {
	var wire bytes.Buffer
	reader, err := StartEvents(&wire)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := AcceptEvents(&wire)
	if err != nil {
		t.Fatal(err)
	}
	result := Result{Outcome: OutcomeDone, Changes: []Change{{Path: "build/output", Mode: "100644", Content: make([]byte, MaxExportBytes)}}}
	ev := Event{Type: EventResult, Result: &result}
	if !writer.EventFitsLine(ev) {
		t.Fatal("maximum file content should fit the result line")
	}
	if err := writer.WriteEvent(&wire, ev); err != nil {
		t.Fatal(err)
	}
	if wire.Len() >= MaxEventLineBytes {
		t.Fatal("result exceeded scanner limit")
	}
	got, err := readTaskResult(&wire, reader, nil)
	if err != nil || len(got.Changes) != 1 || len(got.Changes[0].Content) != MaxExportBytes {
		t.Fatalf("read maximum result: %v", err)
	}
	result.Summary = strings.Repeat("a", 1<<20)
	if writer.EventFitsLine(ev) {
		t.Fatal("oversized result must be caught before writing the terminal frame")
	}
}

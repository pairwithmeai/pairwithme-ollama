package main

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestReadTask(t *testing.T) {
	valid := `{"run_id":"r1","prompt":"hello","instructions":"be brief","model":{"base_url":"https://example.com/v1","api":"openai-completions","id":"llama3","token":"tok"},"tools":["done","blocked"],"archive_size":10,"archive_sha256":"abc"}` + "\n"
	task, err := readTask(bufio.NewReader(strings.NewReader(valid)))
	if err != nil {
		t.Fatalf("readTask valid: %v", err)
	}
	if task.RunID != "r1" || task.Model.ID != "llama3" {
		t.Fatalf("unexpected task: %+v", task)
	}

	for _, bad := range []string{
		`{"run_id":"r1","prompt":"","model":{"base_url":"https://example.com/v1","api":"openai-completions","id":"llama3","token":"tok"},"tools":["done"]}` + "\n",
		`{"run_id":"r1","prompt":"hi","model":{"base_url":"","api":"openai-completions","id":"llama3","token":"tok"},"tools":["done"]}` + "\n",
		`{"run_id":"r1","prompt":"hi","model":{"base_url":"https://example.com/v1","api":"openai-completions","id":"llama3","token":"tok"},"tools":[]}` + "\n",
	} {
		if _, err := readTask(bufio.NewReader(strings.NewReader(bad))); err == nil {
			t.Fatalf("expected error for %s", bad)
		}
	}
}

func TestPreparePiDeduplicatesTools(t *testing.T) {
	dir := t.TempDir()
	ext := filepath.Join(dir, "ext.mjs")
	if err := os.WriteFile(ext, []byte("export default function() {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{WorkRoot: dir, Extension: ext}
	cfg.defaults()
	task := sandbox.Task{
		RunID:        "r1",
		Prompt:       "hi",
		Instructions: "answer",
		Model:        sandbox.Model{BaseURL: "https://example.com/v1", API: "openai-completions", ID: "llama3", Token: "tok"},
		Tools:        []string{"done", "blocked"},
	}
	args, err := preparePi(cfg, task)
	if err != nil {
		t.Fatalf("preparePi: %v", err)
	}
	idx := slices.Index(args, "--tools")
	if idx < 0 || idx+1 >= len(args) {
		t.Fatalf("missing --tools in %v", args)
	}
	if args[idx+1] != "done,blocked" {
		t.Fatalf("got --tools %q, want done,blocked", args[idx+1])
	}
}

func TestReadMarkers(t *testing.T) {
	dir := t.TempDir()
	if got := readMarkers(dir); got.Outcome != "" {
		t.Fatalf("expected empty outcome, got %+v", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "blocked.json"), []byte(`{"reason":"requires_decision","detail":"need info"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readMarkers(dir); got.Outcome != sandbox.OutcomeBlocked || got.Reason != "requires_decision" {
		t.Fatalf("unexpected blocked marker: %+v", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "done.json"), []byte(`{"summary":"all good"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readMarkers(dir); got.Outcome != sandbox.OutcomeDone || got.Summary != "all good" {
		t.Fatalf("unexpected done marker: %+v", got)
	}
}

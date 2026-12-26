package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestPreparePiRepositorySkills(t *testing.T) {
	cfg := Config{WorkRoot: t.TempDir()}
	cfg.defaults()
	for _, path := range []string{
		".pairwithmeai/skills/zeta/SKILL.md",
		".pairwithmeai/skills/alpha/SKILL.md",
		".pairwithmeai/skills/standalone.md",
		".pairwithmeai/skills/nested/child/SKILL.md",
		".pairwithmeai/skills/not-a-file/SKILL.md/child.md",
		".pi/skills/project/SKILL.md",
		".agents/skills/project/SKILL.md",
	} {
		full := filepath.Join(cfg.repoDir(), path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(cfg.repoDir(), ".pairwithmeai", "skills")
	if err := os.Symlink("alpha", filepath.Join(root, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../alpha/SKILL.md", filepath.Join(root, "nested", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		export bool
		want   []string
	}{
		{"implementation", true, []string{"./.pairwithmeai/skills/alpha/SKILL.md", "./.pairwithmeai/skills/zeta/SKILL.md"}},
		{"comment-only", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := preparePi(cfg, sandbox.Task{Export: tc.export}, "http://127.0.0.1:1234/v1")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for i, arg := range args {
				if arg == "--skill" {
					got = append(got, args[i+1])
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("skill paths = %v, want %v", got, tc.want)
			}
			for _, flag := range []string{"--offline", "--no-approve", "--no-mcp", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-context-files"} {
				if !slices.Contains(args, flag) {
					t.Errorf("missing isolation flag %s", flag)
				}
			}
		})
	}
}

func TestRepositorySkillPathsMissingOrLinkedRoot(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "skills", "example"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "skills", "example", "SKILL.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	checkEmpty := func() {
		t.Helper()
		if paths, err := repositorySkillPaths(repo); err != nil || len(paths) != 0 {
			t.Fatalf("repositorySkillPaths = %v, %v; want no skills", paths, err)
		}
	}
	checkEmpty()
	project := filepath.Join(repo, ".pairwithmeai")
	if err := os.Symlink(outside, project); err != nil {
		t.Fatal(err)
	}
	checkEmpty()
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "skills"), filepath.Join(project, "skills")); err != nil {
		t.Fatal(err)
	}
	checkEmpty()
}

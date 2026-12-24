package worker

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func TestImplementInputsWithoutSpec(t *testing.T) {
	r := implementationRun{appID: 42, d: events.GitHubCommandDetected{
		DeliveryID: "test", Repository: events.RepositoryRef{ID: 3, FullName: "test/repo"}, Target: events.TargetRef{Number: 19},
		Comment: events.CommentRef{ID: 30, Body: "/implement", CreatedAt: time.Unix(30, 0)},
	}}
	comments := []github.Comment{
		appComment(2, specReplyMarker("spec-1", sandbox.OutcomeDone)+"\n\nplan", 99),
		appComment(3, specReplyMarker("spec-2", sandbox.OutcomeBlocked)+"\n\nplan", 42),
		appComment(4, resultMarkerPrefix("legacy")+"\n\n## Spec", 42),
		appComment(31, specReplyMarker("spec-3", sandbox.OutcomeDone)+"\n\nplan", 42),
	}
	prompt, files, proof := r.inputs(github.Issue{Title: "fix", Body: "use the issue"}, comments)
	if !strings.Contains(prompt, `"spec_selected":false`) || len(files) != 1 || !strings.Contains(files["issue.json"], "use the issue") || !strings.Contains(proof, "built from the issue") {
		t.Fatalf("missing issue fallback: %s %v %s", prompt, files, proof)
	}
}

func TestImplementationChangeFilter(t *testing.T) {
	base := []github.TreeFile{
		{Path: "missing.go", Mode: "100644", Type: "blob", SHA: testBlob},
		{Path: "link", Mode: "120000", Type: "blob", SHA: testBlob},
		{Path: "submodule", Mode: "160000", Type: "commit", SHA: testCommit},
		{Path: "export-subst.go", Mode: "100644", Type: "blob", SHA: testBlob},
		{Path: "dir", Mode: "040000", Type: "tree", SHA: testTree},
	}
	intake := map[string]github.TreeFile{"export-subst.go": {Path: "export-subst.go", Mode: "100644", Type: "blob", SHA: testCommit}}
	result := sandbox.Result{Outcome: sandbox.OutcomeDone}
	for _, path := range []string{"new.go", "dir/new.go", "missing.go", "link/nested", "submodule/go.mod", "export-subst.go", "dir", ".GiTHub/WorkFlows/test.yml", ".GIT/config", "../escape"} {
		result.Changes = append(result.Changes, sandbox.Change{Path: path, Mode: "100644"})
	}
	changes, skipped, err := filterImplementationChanges(result, intake, base)
	if err != nil || len(skipped) != 8 || !slices.EqualFunc(changes, []string{"new.go", "dir/new.go"}, func(a github.FileChange, b string) bool { return a.Path == b }) {
		t.Fatalf("changes=%v skipped=%v err=%v", changes, skipped, err)
	}
	for _, invalid := range [][]sandbox.Change{
		{{Path: "a", Mode: "100644"}, {Path: "a/b", Mode: "100644"}},
		{{Path: "a", Mode: "100644"}, {Path: "a", Mode: "100644"}},
		{{Path: "a", Mode: "100644", Content: make([]byte, sandbox.MaxExportBytes+1)}},
	} {
		if _, _, err := filterImplementationChanges(sandbox.Result{Changes: invalid}, nil, nil); !errors.Is(err, github.ErrImplementationSource) {
			t.Errorf("invalid export was not rejected: %v", err)
		}
	}
}

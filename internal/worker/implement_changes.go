package worker

import (
	"fmt"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func filterImplementationChanges(result sandbox.Result, intake map[string]github.TreeFile, entries []github.TreeFile) ([]github.FileChange, []string, error) {
	if len(result.Changes) > implementationChangeLimit {
		return nil, nil, github.ErrImplementationSource
	}
	base := make(map[string]github.TreeFile, len(entries))
	for _, entry := range entries {
		if _, exists := base[entry.Path]; exists {
			return nil, nil, github.ErrImplementationSource
		}
		base[entry.Path] = entry
	}
	var changes []github.FileChange
	var skipped []string
	for _, f := range result.Rejected[:min(len(result.Rejected), implementationChangeLimit)] {
		skipped = append(skipped, github.Truncate(f.Path, 250)+" (rejected by sandbox)")
	}
	if extra := len(result.Rejected) - implementationChangeLimit; extra > 0 {
		skipped = append(skipped, fmt.Sprintf("%d additional rejected paths", extra))
	}
	var bytes int
	seen, accepted := make(map[string]bool), make(map[string]bool)
	for _, f := range result.Changes {
		bytes += len(f.Content)
		if bytes > sandbox.MaxExportBytes || seen[f.Path] || (f.Delete && len(f.Content) != 0) {
			return nil, nil, github.ErrImplementationSource
		}
		seen[f.Path] = true
		skip := func(reason string) { skipped = append(skipped, github.Truncate(f.Path, 250)+" ("+reason+")") }
		if github.ProtectImplementationPath(f.Path) {
			skip("protected or invalid path")
			continue
		}
		original, tracked := base[f.Path]
		archived, included := intake[f.Path]
		if included != tracked || (tracked && (original != archived || (original.Mode != "100644" && original.Mode != "100755"))) {
			skip("not an exact regular file from the base tree")
			continue
		}
		if ancestorIn(f.Path, func(p string) bool { entry, ok := base[p]; return ok && entry.Type != "tree" }) {
			skip("parent is not a directory in the base tree")
			continue
		}
		mode := f.Mode
		if f.Delete {
			if !tracked {
				skip("cannot delete a path missing from the base tree")
				continue
			}
			mode = original.Mode
		}
		if mode != "100644" && mode != "100755" {
			skip("unsupported file mode")
			continue
		}
		changes = append(changes, github.FileChange{Path: f.Path, Content: f.Content, Mode: mode, Delete: f.Delete})
		accepted[f.Path] = true
	}
	for _, f := range changes {
		if ancestorIn(f.Path, func(p string) bool { return accepted[p] }) {
			return nil, nil, github.ErrImplementationSource
		}
	}
	return changes, skipped, nil
}

func ancestorIn(p string, check func(string) bool) bool {
	for at := strings.LastIndexByte(p, '/'); at >= 0; at = strings.LastIndexByte(p, '/') {
		p = p[:at]
		if check(p) {
			return true
		}
	}
	return false
}

func implementationNarrative(result sandbox.Result, skipped []string) string {
	var sections []string
	if summary := renderSpecMarkdown(result.Summary, 6<<10); summary != "" {
		sections = append(sections, summary)
	}
	if len(result.Tests) > 0 {
		sections = append(sections, "**Reported checks**\n\n"+boundedLiteral(neutralizeReplyText(strings.Join(result.Tests, "\n")), 2<<10))
	} else {
		sections = append(sections, "No test or build results were reported.")
	}
	if !result.IsComplete() {
		var remaining []string
		for _, item := range result.Remaining {
			remaining = append(remaining, item.Item+": "+item.Note)
		}
		if len(remaining) == 0 {
			remaining = append(remaining, "The sandbox did not describe the remaining work.")
		}
		sections = append(sections, "**Remaining work**\n\n"+boundedLiteral(neutralizeReplyText(strings.Join(remaining, "\n")), 2<<10))
	}
	if len(skipped) > 0 {
		sections = append(sections, "**Not published**\n\n"+boundedLiteral(neutralizeReplyText(strings.Join(skipped, "\n")), 2<<10))
	}
	return strings.Join(sections, "\n\n")
}

func implementationFailure(result sandbox.Result) string {
	switch result.Failure {
	case sandbox.FailureExportSize:
		return "The changes exceeded the sandbox export limit. No changes were published."
	case sandbox.FailureModelLimit:
		return "Implementation reached its model call limit. No changes were published."
	}
	if result.Outcome == sandbox.OutcomeBlocked {
		return "**Implementation blocked**\n\n" + boundedLiteral(neutralizeReplyText(replyBody(result)), 4<<10)
	}
	return replyBody(result)
}

func implementationTitle(title, issue string, number int64, incomplete bool) string {
	title = strings.Join(strings.Fields(neutralizeReplyText(title)), " ")
	if title == "" {
		title = fmt.Sprintf("Implement #%d: %s", number, strings.Join(strings.Fields(neutralizeReplyText(issue)), " "))
	}
	if incomplete && !strings.HasPrefix(title, "[Incomplete] ") {
		title = "[Incomplete] " + title
	}
	if len(title) > 200 {
		// Keep the short PR title on a single line even when truncating UTF-8.
		limit := 197
		for title[limit]&0xc0 == 0x80 {
			limit--
		}
		title = title[:limit] + "…"
	}
	return title
}

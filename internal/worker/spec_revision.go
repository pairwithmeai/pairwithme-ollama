package worker

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

const maxSpecRevisionEdits = 64

var errSpecRevisionEdits = errors.New("invalid spec revision edits")

// Apply every edit against the same verified baseline, or apply none. The
// model supplies changes, not a new document that can drop the rest of the spec.
func applySpecRevision(baseline SpecBaseline, summary string) (string, error) {
	if len(summary) > maxSpecMarkdownInput || strings.TrimSpace(baseline.Text) == "" {
		return "", errSpecRevisionEdits
	}
	var patch struct {
		Edits *[]struct {
			Old string  `json:"old"`
			New *string `json:"new"`
		} `json:"edits"`
	}
	dec := json.NewDecoder(strings.NewReader(summary))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&patch); err != nil || patch.Edits == nil || len(*patch.Edits) > maxSpecRevisionEdits || dec.Decode(new(any)) != io.EOF {
		return "", errSpecRevisionEdits
	}
	type replacement struct {
		start, end int
		text       string
	}
	edits := make([]replacement, 0, len(*patch.Edits))
	for _, edit := range *patch.Edits {
		if strings.TrimSpace(edit.Old) == "" || edit.Old == baseline.Text || edit.New == nil {
			return "", errSpecRevisionEdits
		}
		start := strings.Index(baseline.Text, edit.Old)
		if start < 0 || start != strings.LastIndex(baseline.Text, edit.Old) {
			return "", errSpecRevisionEdits
		}
		if baseline.URL != "" && strings.Count(*edit.New, baseline.URL) > strings.Count(edit.Old, baseline.URL) {
			return "", errSpecRevisionEdits
		}
		edits = append(edits, replacement{start, start + len(edit.Old), *edit.New})
	}
	slices.SortFunc(edits, func(a, b replacement) int { return cmp.Compare(a.start, b.start) })
	var revised strings.Builder
	end := 0
	for _, edit := range edits {
		if edit.start < end {
			return "", errSpecRevisionEdits
		}
		revised.WriteString(baseline.Text[end:edit.start])
		revised.WriteString(edit.text)
		end = edit.end
	}
	revised.WriteString(baseline.Text[end:])
	return revised.String(), nil
}

func specMarkdownClipped(markdown string) bool {
	return markdown == specTruncationNotice || strings.HasSuffix(markdown, "\n\n"+specTruncationNotice)
}

// A revision only becomes an implementation candidate when the full document
// fits in the reply. A failed revision leaves the prior spec eligible as-is.
func formatSpecRevisionReply(deliveryID string, baseline SpecBaseline, result sandbox.Result) (string, sandbox.Result) {
	if result.Outcome != sandbox.OutcomeDone || !result.IsComplete() {
		return formatSpecReply(deliveryID, result)
	}
	blocked := func(detail string) (string, sandbox.Result) {
		return formatSpecReply(deliveryID, sandbox.Result{Outcome: sandbox.OutcomeBlocked, Reason: "revision_not_applied", Detail: detail})
	}
	if specMarkdownClipped(baseline.Text) {
		return blocked("The previous spec is truncated. Draft a fresh standalone spec before revising it.")
	}
	revised, err := applySpecRevision(baseline, result.Summary)
	if err != nil {
		return blocked("The proposed edits did not match the previous spec unambiguously. No new spec was published. Retry with more specific revision guidance.")
	}
	header := specReplyMarker(deliveryID, sandbox.OutcomeDone) + "\n\n"
	markdown := renderSpecMarkdown(revised, maxSpecReplyBytes-len(header))
	if specMarkdownClipped(markdown) {
		return blocked("The full revised spec would exceed the reply limit. No new spec was published. Ask for a shorter revision.")
	}
	if markdown == "" {
		return blocked("The proposed edits would leave an empty spec. No new spec was published.")
	}
	result.Summary = markdown
	return header + markdown, result
}

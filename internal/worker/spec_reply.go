package worker

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/invocation"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	maxSpecReplyBytes      = 12 << 10 // includes worker metadata and truncation notice
	maxSpecMarkdownInput   = 128 << 10
	maxSpecDeliveryIDBytes = 128
	specTruncationNotice   = "_(truncated)_"
)

func specReplyMarker(deliveryID, outcome string) string {
	return invocation.SpecReplyMarkerPrefix + "outcome=" + outcome + " delivery=" + deliveryID + " -->"
}

func parseSpecReply(body string) (deliveryID, outcome, markdown string, ok bool) {
	line, rest, found := strings.Cut(body, "\n\n")
	fields, prefix := strings.CutPrefix(line, invocation.SpecReplyMarkerPrefix+"outcome=")
	fields, suffix := strings.CutSuffix(fields, " -->")
	outcome, id, split := strings.Cut(fields, " delivery=")
	if !found || !prefix || !suffix || !split || !validSpecDeliveryID(id) {
		return "", "", "", false
	}
	switch outcome {
	case sandbox.OutcomeDone, sandbox.OutcomeBlocked, sandbox.OutcomeFailed:
		return id, outcome, strings.TrimSpace(rest), true
	default:
		return "", "", "", false
	}
}

func validSpecDeliveryID(id string) bool {
	return len(id) <= maxSpecDeliveryIDBytes && deliveryIDPattern.MatchString(id)
}

func appAuthored(comment github.Comment, appID int64) bool {
	return appID > 0 && comment.User.Type == "Bot" && comment.PerformedViaGitHubApp != nil && comment.PerformedViaGitHubApp.ID == appID
}

func legacyDeliveryID(body string) string {
	line, _, found := strings.Cut(body, "\n\n")
	line = strings.TrimSuffix(line, "\n"+askResearchMarker)
	id, prefix := strings.CutPrefix(line, "<!-- pairwithme-result:")
	id, suffix := strings.CutSuffix(id, " -->")
	if found && prefix && suffix && validSpecDeliveryID(id) {
		return id
	}
	return ""
}

func isSpecDeliveryReply(comment github.Comment, appID int64, deliveryID string) bool {
	if !appAuthored(comment, appID) {
		return false
	}
	if id, _, _, ok := parseSpecReply(comment.Body); ok {
		return id == deliveryID
	}
	return legacyDeliveryID(comment.Body) == deliveryID
}

func isWorkerReply(comment github.Comment, appID int64) bool {
	if !appAuthored(comment, appID) {
		return false
	}
	_, _, _, typed := parseSpecReply(comment.Body)
	return typed || legacyDeliveryID(comment.Body) != "" || strings.HasPrefix(comment.Body, invocation.ImplementReplyMarkerPrefix)
}

func askResearchSource(comment github.Comment, invocation github.Comment, appID int64) (SpecSource, bool) {
	if !appAuthored(comment, appID) || comment.ID <= 0 || comment.ID == invocation.ID ||
		comment.CreatedAt.IsZero() || invocation.CreatedAt.IsZero() ||
		compareComments(comment, invocation) >= 0 || comment.HTMLURL == "" || legacyDeliveryID(comment.Body) == "" {
		return SpecSource{}, false
	}
	header, body, _ := strings.Cut(comment.Body, "\n\n")
	body = strings.TrimSpace(body)
	if !strings.HasSuffix(header, "\n"+askResearchMarker) || body == "" {
		return SpecSource{}, false
	}
	return SpecSource{Author: comment.User.Login, URL: comment.HTMLURL, Text: github.Truncate(body, 2<<10)}, true
}

func selectSpecBaseline(comments []github.Comment, invocation github.Comment, appID int64) *SpecBaseline {
	if invocation.CreatedAt.IsZero() || invocation.ID <= 0 {
		return nil
	}
	var latest github.Comment
	var baseline *SpecBaseline
	for _, comment := range comments {
		if comment.ID <= 0 || comment.ID == invocation.ID || comment.CreatedAt.IsZero() || comment.HTMLURL == "" ||
			!appAuthored(comment, appID) || compareComments(comment, invocation) >= 0 ||
			(baseline != nil && compareComments(comment, latest) <= 0) || len(comment.Body) > maxSpecReplyBytes {
			continue
		}
		if _, outcome, markdown, ok := parseSpecReply(comment.Body); ok && outcome == sandbox.OutcomeDone && markdown != "" {
			latest = comment
			baseline = &SpecBaseline{URL: comment.HTMLURL, Text: markdown}
		}
	}
	return baseline
}

func formatSpecReply(deliveryID string, result sandbox.Result) (string, sandbox.Result) {
	if result.Outcome == sandbox.OutcomeDone && result.IsComplete() {
		header := specReplyMarker(deliveryID, sandbox.OutcomeDone) + "\n\n"
		if markdown := renderSpecMarkdown(result.Summary, maxSpecReplyBytes-len(header)); markdown != "" {
			return header + markdown, result
		}
	}
	if result.Outcome != sandbox.OutcomeBlocked {
		result = sandbox.Result{Outcome: sandbox.OutcomeFailed, Failure: result.Failure}
	}
	header := specReplyMarker(deliveryID, result.Outcome) + "\n\n"
	// A worker-generated heading keeps terminal replies recognizable; no model
	// text can escape the literal block (including hostile fence delimiters).
	label := "**Spec failed**\n\n"
	if result.Outcome == sandbox.OutcomeBlocked {
		label = "**Spec blocked**\n\n"
	}
	literal := neutralizeReplyText(replyBody(result))
	budget := maxSpecReplyBytes - len(header) - len(label)
	return header + label + boundedLiteral(literal, budget), result
}

// renderSpecMarkdown emits a conservative subset of Markdown from a parsed
// document, not rendered HTML or slices of untrusted Markdown. Keep whole
// blocks at the output boundary so truncation cannot reopen markup.
func renderSpecMarkdown(summary string, budget int) string {
	summary = strings.TrimSpace(cleanReplyText(summary))
	inputClipped := len(summary) > maxSpecMarkdownInput
	if inputClipped {
		summary = github.Truncate(summary, maxSpecMarkdownInput)
	}
	source := []byte(summary)
	doc := referenceMarkdown.Parser().Parse(text.NewReader(source))
	var blocks []string
	used := 0
	clipped := inputClipped
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		block := specBlock(n, source, 0)
		if block == "" {
			continue
		}
		if used+len(block)+len(specTruncationNotice)+2 > budget {
			if len(blocks) == 0 {
				// An oversized first block still gets an inert, bounded preview.
				blocks = append(blocks, boundedLiteral(neutralizeReplyText(summary), budget-len(specTruncationNotice)-2))
			}
			clipped = true
			break
		}
		blocks = append(blocks, block)
		used += len(block) + 2
	}
	if len(blocks) == 0 {
		return ""
	}
	if clipped {
		blocks = append(blocks, specTruncationNotice)
	}
	return strings.Join(blocks, "\n\n")
}

func specBlock(n ast.Node, source []byte, depth int) string {
	if depth >= 24 {
		return ""
	}
	switch v := n.(type) {
	case *ast.Heading:
		if title := specInlines(n, source, depth+1); title != "" {
			return strings.Repeat("#", v.Level) + " " + title
		}
	case *ast.Paragraph, *ast.TextBlock:
		return specInlines(n, source, depth+1)
	case *ast.ThematicBreak:
		return "---"
	case *ast.FencedCodeBlock, *ast.CodeBlock:
		var code strings.Builder
		for i := 0; i < n.Lines().Len(); i++ {
			seg := n.Lines().At(i)
			code.Write(seg.Value(source))
		}
		return fencedLiteral(neutralizeReplyText(code.String()))
	case *ast.Blockquote, *ast.ListItem:
		var blocks []string
		for child := n.FirstChild(); child != nil; child = child.NextSibling() {
			if block := specBlock(child, source, depth+1); block != "" {
				blocks = append(blocks, block)
			}
		}
		if len(blocks) != 0 {
			body := strings.Join(blocks, "\n\n")
			if _, quote := n.(*ast.Blockquote); quote {
				return "> " + strings.ReplaceAll(body, "\n", "\n> ")
			}
			return body
		}
	case *ast.List:
		var items []string
		for item := n.FirstChild(); item != nil; item = item.NextSibling() {
			if block := specBlock(item, source, depth+1); block != "" {
				marker := "- "
				if v.IsOrdered() {
					marker = strconv.Itoa(clampListNumber(v.Start+len(items))) + ". "
				}
				items = append(items, marker+strings.ReplaceAll(block, "\n", "\n"+strings.Repeat(" ", len(marker))))
			}
		}
		return strings.Join(items, "\n")
	}
	// Raw HTML blocks (including model-supplied metadata) are not emitted.
	return ""
}

func clampListNumber(n int) int { return max(0, min(n, 999_999_999)) }

func specInlines(parent ast.Node, source []byte, depth int) string {
	if depth >= 24 {
		return ""
	}
	var out strings.Builder
	writeLiteral := func(value string) {
		if out.Len() > 0 && strings.HasSuffix(out.String(), "`") && value != "" {
			out.WriteByte(' ') // Keep adjacent code spans from merging fences.
		}
		out.WriteString(value)
	}
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		switch n := child.(type) {
		case *ast.Text:
			out.WriteString(specPlainText(n.Value(source)))
			if n.SoftLineBreak() || n.HardLineBreak() {
				out.WriteByte(' ')
			}
		case *ast.String:
			out.WriteString(specPlainText(n.Value))
		case *ast.CodeSpan:
			var code strings.Builder
			for part := n.FirstChild(); part != nil; part = part.NextSibling() {
				code.Write(part.(*ast.Text).Value(source))
			}
			writeLiteral(inlineLiteral(code.String()))
		case *ast.Emphasis:
			if body := specInlines(n, source, depth+1); body != "" {
				marker := strings.Repeat("*", n.Level)
				out.WriteString(marker + body + marker)
			}
		case *ast.Link:
			label := specInlines(n, source, depth+1)
			if dest := citationDestination(n.Destination); dest != "" && label != "" {
				out.WriteString("[" + label + "](<" + dest + ">)")
			} else {
				out.WriteString(label)
			}
		case *ast.AutoLink:
			if dest := citationDestination(n.URL(source)); n.AutoLinkType == ast.AutoLinkURL && dest != "" {
				out.WriteString("[" + specPlainText(n.Label(source)) + "](<" + dest + ">)")
			} else {
				writeLiteral(inlineLiteral(string(n.Label(source))))
			}
		case *ast.Image:
			// Do not emit a destination or a nested link from image alt text.
			writeLiteral(inlineLiteral(string(n.Text(source))))
		}
	}
	return strings.TrimSpace(out.String())
}

func decodeMarkdownText(raw []byte) []byte {
	return util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(raw)))
}

func specPlainText(raw []byte) string {
	var out strings.Builder
	for _, r := range neutralizeReplyText(string(decodeMarkdownText(raw))) {
		if r == '\n' || r == '\t' {
			r = ' '
		}
		// Escape punctuation, including GFM autolink and mention syntax, so
		// interpolated text cannot create new blocks, links, or HTML.
		if r < 128 && ((r >= '!' && r <= '/') || (r >= ':' && r <= '@') || (r >= '[' && r <= '`') || (r >= '{' && r <= '~')) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

func citationDestination(raw []byte) string {
	dest := string(decodeMarkdownText(raw))
	if link, reason := parseReference(dest); link.kind == "" || reason != "" {
		return ""
	}
	u, err := url.Parse(dest)
	if err != nil {
		return ""
	}
	return strings.ReplaceAll(u.String(), "@", "%40")
}

func inlineLiteral(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(neutralizeReplyText(s), "\n", " "))
	if s == "" {
		return ""
	}
	fence := strings.Repeat("`", longestRun(s, '`')+1)
	return fence + " " + s + " " + fence
}

func fencedLiteral(s string) string {
	char := byte('`')
	run := longestRun(s, char)
	if tilde := longestRun(s, '~'); tilde < run {
		char, run = '~', tilde
	}
	fence := strings.Repeat(string(char), max(3, run+1))
	return fence + "\n" + strings.TrimSuffix(s, "\n") + "\n" + fence
}

func longestRun(s string, char byte) int {
	var longest, run int
	for i := range len(s) {
		if s[i] == char {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

func boundedLiteral(s string, budget int) string {
	// Even if the text contains both kinds of fence, three copies of its
	// byte length plus the minimum fences bound the serialized size.
	s = github.Truncate(s, budget-8)
	if literal := fencedLiteral(s); len(literal) <= budget {
		return literal
	}
	return fencedLiteral(github.Truncate(s, (budget-8)/3))
}

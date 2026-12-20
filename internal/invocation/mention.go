// Package invocation recognizes requests addressed to Pair With Me.
package invocation

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var mention = regexp.MustCompile(`(?i)(^|[^\pL\pN_@])@pairwithmeai`)
var command = regexp.MustCompile(`(?i)(^|[^\pL\pN_@])@pairwithmeai[\t\r\n ]+/(ask|spec|review|implement|cancel|status)($|[^\pL\pN_/-])`)
var retiredCommand = regexp.MustCompile(`(?i)(^|[^\pL\pN_@])@pairwithmeai[\t\r\n ]+/plan($|[^\pL\pN_/-])`)

// RequestText removes complete mentions and preserves the surrounding request.
// Result comments cannot initiate another invocation.
func RequestText(body string) (string, bool) {
	if strings.HasPrefix(body, "<!-- pairwithme-result:") {
		return body, false
	}
	var out strings.Builder
	last, found := 0, false
	for _, loc := range mention.FindAllStringIndex(body, -1) {
		end := loc[1]
		if end < len(body) {
			r, _ := utf8.DecodeRuneInString(body[end:])
			if unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("_-@/", r) {
				continue
			}
		}
		start := end - len("@pairwithmeai")
		out.WriteString(body[last:start])
		last, found = end, true
	}
	if !found {
		return body, false
	}
	out.WriteString(body[last:])
	return strings.TrimSpace(out.String()), true
}

// Command returns the explicit slash command, or /ask for any other
// nonempty request. The request itself remains natural language task data.
func Command(body string) string {
	if strings.TrimSpace(body) == "/cancel" {
		return "/cancel"
	}
	request, found := RequestText(body)
	if !found || request == "" {
		return ""
	}
	// Do not turn the removed shortcut into an ordinary ask request.
	if retiredCommand.MatchString(body) {
		return ""
	}
	if explicit := ExplicitCommand(body); explicit != "" {
		return explicit
	}
	return "/ask"
}

// ExplicitCommand distinguishes workflow shortcuts from natural conversation.
func ExplicitCommand(body string) string {
	if _, found := RequestText(body); !found {
		return ""
	}
	if match := command.FindStringSubmatch(body); match != nil {
		return "/" + strings.ToLower(match[2])
	}
	return ""
}

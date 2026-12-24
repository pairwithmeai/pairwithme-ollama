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
var specToken = regexp.MustCompile(`(?i)(^|[^\pL\pN_/-])(/spec)($|[^\pL\pN_/-])`)
var implementToken = regexp.MustCompile(`(?i)(^|[^\pL\pN_/-])(/implement)($|[^\pL\pN_/-])`)
var retiredCommand = regexp.MustCompile(`(?i)(^|[^\pL\pN_@])@pairwithmeai[\t\r\n ]+/plan($|[^\pL\pN_/-])`)

// SpecReplyMarkerPrefix is shared by the worker encoder and invocation guard.
const SpecReplyMarkerPrefix = "<!-- pairwithme-spec:v1 "
const ImplementReplyMarkerPrefix = "<!-- pairwithme-implement:v1 "

// RequestText removes complete mentions and preserves the surrounding request.
// Result comments cannot initiate another invocation.
func RequestText(body string) (string, bool) {
	if strings.HasPrefix(body, "<!-- pairwithme-result:") || strings.HasPrefix(body, SpecReplyMarkerPrefix) || strings.HasPrefix(body, ImplementReplyMarkerPrefix) {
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

// SpecGuidance removes the command from a /spec event's request text. The
// webhook normally sends mention-stripped text; also accept a full invocation.
func SpecGuidance(body string) string {
	return guidance(body, "spec", specToken)
}

// ImplementGuidance handles both full invocations and canonical event text.
func ImplementGuidance(body string) string { return guidance(body, "implement", implementToken) }

func guidance(body, name string, token *regexp.Regexp) string {
	if loc := command.FindStringSubmatchIndex(body); loc != nil && strings.EqualFold(body[loc[4]:loc[5]], name) {
		guidance, _ := RequestText(body[:loc[4]-1] + body[loc[5]:])
		return strings.TrimSpace(guidance)
	}
	if loc := token.FindStringSubmatchIndex(body); loc != nil {
		body = body[:loc[4]] + body[loc[5]:]
	}
	return strings.TrimSpace(body)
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

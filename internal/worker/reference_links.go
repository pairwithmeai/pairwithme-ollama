package worker

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const maxReferenceURL = 2048

var referenceMarkdown = goldmark.New(goldmark.WithExtensions(extension.Linkify))

var (
	lineAnchor         = regexp.MustCompile(`^L([1-9][0-9]{0,8})(?:-L([1-9][0-9]{0,8}))?$`)
	positiveNumber     = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	conversationAnchor = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

type referenceLink struct {
	kind, repo, target string
	number             int64
	parts              []string
	first, last        int // zero means no anchor
}

func (l referenceLink) key() string {
	if l.number != 0 {
		// GitHub can show a PR using its issue number as well.
		return l.repo + "/conversation/" + strconv.FormatInt(l.number, 10)
	}
	return l.target
}

// markdownLinks emits destinations in document order, never image destinations,
// code samples or display text from a link with a different destination.
func markdownLinks(source string, visit func(string)) {
	data := []byte(source)
	doc := referenceMarkdown.Parser().Parse(text.NewReader(data))
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Image, *ast.CodeSpan, *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock:
			return ast.WalkSkipChildren, nil
		case *ast.Link:
			// Decode Markdown syntax, but don't repair malformed URL escapes.
			destination := util.UnescapePunctuations(n.Destination)
			destination = util.ResolveEntityNames(util.ResolveNumericReferences(destination))
			visit(string(destination))
			return ast.WalkSkipChildren, nil
		case *ast.AutoLink:
			if n.AutoLinkType == ast.AutoLinkURL {
				visit(string(n.URL(data)))
			}
		}
		return ast.WalkContinue, nil
	})
}

// parseReference distinguishes an inert URL from a GitHub URL the resolver
// recognized but cannot read. Only fields parsed here may select API routes.
func parseReference(raw string) (link referenceLink, reason string) {
	if len(raw) > maxReferenceURL || strings.ContainsAny(raw, "\t\r\n\\") {
		return link, ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		const githubPrefix = "https://github.com/"
		if len(raw) >= len(githubPrefix) && strings.EqualFold(raw[:len(githubPrefix)], githubPrefix) {
			return link, "invalid_url"
		}
		return link, ""
	}
	if u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.Opaque != "" {
		return link, ""
	}
	// For a skipped GitHub URL, identify its location without echoing a
	// query string or treating the invalid URL as a request destination.
	link.target = "https://github.com" + u.EscapedPath()
	path := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(path) < 4 {
		return link, "unsupported_url"
	}
	for i, segment := range path {
		s, err := url.PathUnescape(segment)
		if err != nil || s == "" || s == "." || s == ".." || !utf8.ValidString(s) ||
			strings.ContainsAny(s, "/\\") || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return link, "invalid_path"
		}
		path[i] = s
	}
	link.repo = strings.ToLower(path[0] + "/" + path[1])
	if !github.ValidReferenceRepository(link.repo) {
		return link, "invalid_repository"
	}
	switch path[2] {
	case "issues", "pull":
		if len(path) != 4 || !positiveNumber.MatchString(path[3]) || u.RawQuery != "" || u.ForceQuery ||
			(u.Fragment != "" && !conversationAnchor.MatchString(u.Fragment)) {
			return link, "unsupported_url"
		}
		link.number, err = strconv.ParseInt(path[3], 10, 64)
		if err != nil {
			return link, "invalid_number"
		}
		link.kind = path[2]
		link.target = conversationURL(link.repo, link.kind, link.number)
	case "blob":
		if len(path) < 5 || u.ForceQuery || (u.RawQuery != "" && u.RawQuery != "plain=1") {
			return link, "unsupported_url"
		}
		if u.Fragment != "" {
			match := lineAnchor.FindStringSubmatch(u.Fragment)
			if match == nil {
				return link, "invalid_anchor"
			}
			link.first, _ = strconv.Atoi(match[1])
			link.last = link.first
			if match[2] != "" {
				link.last, _ = strconv.Atoi(match[2])
			}
			if link.last < link.first {
				return link, "invalid_anchor"
			}
		}
		link.kind, link.parts = "blob", path[3:]
		link.target = fileURL(link.repo, link.parts, link.first, link.last)
	default:
		return link, "unsupported_url"
	}
	return link, ""
}

func conversationURL(repo, kind string, number int64) string {
	return "https://github.com/" + repo + "/" + kind + "/" + strconv.FormatInt(number, 10)
}

func fileURL(repo string, parts []string, first, last int) string {
	u := url.URL{Scheme: "https", Host: "github.com", Path: "/" + repo + "/blob/" + strings.Join(parts, "/")}
	if first > 0 {
		u.Fragment = "L" + strconv.Itoa(first)
		if first != last {
			u.Fragment += "-L" + strconv.Itoa(last)
		}
	}
	return u.String()
}

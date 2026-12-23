package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jbrisbin/pairwithme/internal/github"
)

const (
	maxReferences        = 8
	maxReferenceRequests = 32
	maxReferenceBytes    = 2 << 20
	maxReferenceResponse = 512 << 10
	maxReferenceContext  = 16 << 10
	maxExcerptBytes      = 4 << 10
	maxLinkedDiscussion  = 5
	maxLinkedPullFiles   = 5
)

// ReferenceContext is additional, untrusted evidence for /spec inference.
// Omitted counts unique candidates not included after a global limit was hit.
type ReferenceContext struct {
	Sources []ReferenceSource `json:"sources,omitempty"`
	Omitted int               `json:"omitted,omitempty"`
	Limit   string            `json:"limit,omitempty"`
}

type ReferenceSource struct {
	Origin    string             `json:"origin"`
	OriginURL string             `json:"origin_url,omitempty"`
	URL       string             `json:"url,omitempty"`
	Kind      string             `json:"kind,omitempty"`
	Status    string             `json:"status"`
	Notes     []string           `json:"notes,omitempty"`
	Commit    string             `json:"commit,omitempty"`
	Excerpts  []ReferenceExcerpt `json:"excerpts,omitempty"`
}

type ReferenceExcerpt struct {
	Kind      string `json:"kind"`
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Author    string `json:"author,omitempty"`
	State     string `json:"state,omitempty"`
	Path      string `json:"path,omitempty"`
	FirstLine int    `json:"first_line,omitempty"`
	LastLine  int    `json:"last_line,omitempty"`
	Text      string `json:"text,omitempty"`
}

// ParseReferenceAllowlist parses operator-approved owner/repo=ID entries. A
// grant covers disclosure to this worker's target thread and result consumers.
func ParseReferenceAllowlist(entries []string) (map[string]int64, error) {
	allowed := make(map[string]int64, len(entries))
	for _, entry := range entries {
		repo, idText, ok := strings.Cut(strings.TrimSpace(entry), "=")
		id, err := strconv.ParseInt(idText, 10, 64)
		if !ok || !github.ValidReferenceRepository(repo) || !positiveNumber.MatchString(idText) || err != nil {
			return nil, errors.New("expected owner/repo=positive-repository-id")
		}
		repo = strings.ToLower(repo)
		if previous, exists := allowed[repo]; exists && previous != id {
			return nil, fmt.Errorf("conflicting repository IDs for %s", repo)
		}
		allowed[repo] = id
	}
	return allowed, nil
}

type ReferenceResolver struct {
	GitHub           *github.Client
	Timeout          time.Duration
	AllowedCrossRepo map[string]int64
}

type candidateReference struct {
	link   referenceLink
	source ReferenceSource
}

func collectReferences(ctx context.Context, input SpecInput) (refs []candidateReference) {
	seen := make(map[string]bool)
	scan := func(origin string, source SpecSource, clipped bool) {
		if ctx.Err() != nil {
			return
		}
		body := source.Text
		if clipped {
			// Do not resolve a URL whose final path, number, or anchor may
			// have been cut off by the pre-existing thread text limit.
			body = strings.TrimSuffix(body, "\n\n_(truncated)_")
			if cut := strings.LastIndexFunc(body, unicode.IsSpace); cut >= 0 {
				body = body[:cut]
			} else {
				body = ""
			}
		}
		markdownLinks(body, func(raw string) {
			if ctx.Err() != nil {
				return
			}
			link, reason := parseReference(raw)
			key := link.key()
			if reason != "" {
				key = "unsupported:" + raw
			}
			if key == "" || seen[key] {
				return
			}
			seen[key] = true
			entry := ReferenceSource{Origin: origin, OriginURL: github.Truncate(source.URL, 512), URL: link.target, Kind: link.kind}
			if reason != "" {
				entry.Status, entry.Notes = "skipped", []string{reason}
			}
			refs = append(refs, candidateReference{link, entry})
		})
	}
	scan("description", input.Description, input.descriptionClipped)
	for i, c := range input.Comments {
		scan("comment:"+strconv.Itoa(i+1), c, input.lastCommentClipped && i == len(input.Comments)-1)
	}
	scan("request", input.Request, false)
	return refs
}

type resolvedRef struct {
	commit string
	path   []string
	err    error
}

type resolvedFile struct {
	text string
	err  error
}

type referenceRun struct {
	readers map[string]*github.ReferenceReader
	refs    map[string]resolvedRef
	files   map[string]resolvedFile
}

func (r ReferenceResolver) Resolve(ctx context.Context, input SpecInput) *ReferenceContext {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	ctx = github.WithReferenceBudget(ctx, maxReferenceRequests, maxReferenceBytes, maxReferenceResponse)
	refs := collectReferences(ctx, input)
	out := &ReferenceContext{}
	run := referenceRun{make(map[string]*github.ReferenceReader), make(map[string]resolvedRef), make(map[string]resolvedFile)}
	for i, ref := range refs {
		switch {
		case ctx.Err() != nil:
			out.Limit = "deadline"
		case i >= maxReferences:
			out.Limit = "reference_count"
		}
		if out.Limit != "" {
			break
		}
		source, err := r.resolveOne(ctx, input, ref, &run)
		out.Sources = append(out.Sources, source)
		encoded, _ := json.Marshal(out)
		// Leave space for the fixed envelope and a limit/omission summary.
		if len(encoded) > maxReferenceContext-256 {
			out.Sources = out.Sources[:len(out.Sources)-1]
			out.Limit = "context_bytes"
			break
		}
		if errors.Is(err, github.ErrReferenceBudget) {
			out.Limit = "fetch_budget"
			break
		}
	}
	out.Omitted = len(refs) - len(out.Sources)
	if out.Limit == "" && ctx.Err() != nil {
		out.Limit = "deadline"
	}
	if len(out.Sources) == 0 && out.Limit == "" {
		return nil
	}
	return out
}

func (r ReferenceResolver) resolveOne(ctx context.Context, input SpecInput, ref candidateReference, run *referenceRun) (ReferenceSource, error) {
	link, entry := ref.link, ref.source
	if entry.Status != "" {
		return entry, nil
	}
	crossRepo := !strings.EqualFold(link.repo, input.Repository.FullName)
	id := input.Repository.ID
	if crossRepo {
		id = r.AllowedCrossRepo[link.repo]
		if id == 0 || link.kind == "blob" {
			entry.Status, entry.Notes = "denied", []string{"cross_repo_policy"}
			return entry, nil
		}
	} else if link.number != 0 && link.number == input.Target.Number {
		entry.Status, entry.Notes = "skipped", []string{"current_conversation"}
		return entry, nil
	}
	reader := run.readers[link.repo]
	if reader == nil {
		var err error
		reader, err = r.GitHub.ReferenceReader(input.InstallationID, id, link.repo, crossRepo)
		if err != nil {
			entry.fail(err)
			return entry, err
		}
		run.readers[link.repo] = reader
	}
	entry.Status = "resolved"
	var err error
	if link.kind == "blob" {
		err = run.file(ctx, reader, link, &entry)
	} else {
		err = conversation(ctx, reader, link, &entry)
	}
	if err != nil {
		entry.fail(err)
	}
	return entry, err
}

func (s *ReferenceSource) partial(note string) {
	s.Status = "partial"
	for _, existing := range s.Notes {
		if existing == note {
			return
		}
	}
	s.Notes = append(s.Notes, note)
}

func (s *ReferenceSource) fail(err error) {
	note := "github_unavailable"
	var api *github.Error
	switch {
	case errors.Is(err, github.ErrReferenceDenied):
		note = "repository_identity"
	case errors.Is(err, github.ErrReferenceFile):
		note = "file_or_ref_unavailable"
	case errors.Is(err, github.ErrReferenceSize):
		note = "response_size"
	case errors.Is(err, github.ErrReferenceBudget):
		note = "fetch_budget"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		note = "deadline"
	case errors.As(err, &api):
		switch {
		case api.Status >= 300 && api.Status < 400:
			note = "redirect_refused"
		case api.Status == http.StatusUnauthorized || api.Status == http.StatusForbidden || api.Status == http.StatusNotFound:
			note = "inaccessible"
		}
	}
	s.partial(note)
	if len(s.Excerpts) == 0 {
		s.Status = "unavailable"
		if errors.Is(err, github.ErrReferenceDenied) {
			s.Status = "denied"
		}
	}
}

func (r *referenceRun) file(ctx context.Context, reader *github.ReferenceReader, link referenceLink, source *ReferenceSource) error {
	refKey := link.repo + "/" + strings.Join(link.parts, "/")
	ref, ok := r.refs[refKey]
	if !ok {
		ref.commit, ref.path, ref.err = reader.FileRef(ctx, link.parts)
		r.refs[refKey] = ref
	}
	if ref.err != nil {
		return ref.err
	}
	source.Commit = ref.commit
	pinned := append([]string{ref.commit}, ref.path...)
	key := link.repo + "/" + strings.Join(pinned, "/")
	file, ok := r.files[key]
	if !ok {
		file.text, file.err = reader.TextFile(ctx, ref.commit, ref.path)
		r.files[key] = file
	}
	if file.err != nil {
		return file.err
	}
	lines := strings.Split(strings.TrimSuffix(file.text, "\n"), "\n")
	first, last := link.first, link.last
	if first > len(lines) || (first > 0 && file.text == "") {
		source.Status, source.Notes = "unavailable", []string{"line_out_of_range"}
		return nil
	}
	if first == 0 {
		first, last = 1, len(lines)
	}
	if last > len(lines) {
		last = len(lines)
		source.partial("line_out_of_range")
	}
	if last > first+79 {
		last = first + 79
		source.partial("line_limit")
	}
	text := strings.Join(lines[first-1:last], "\n")
	if len(text) > maxExcerptBytes {
		text = clipExcerpt(text, maxExcerptBytes)
		last = first + strings.Count(strings.TrimSuffix(text, "\n"), "\n")
		source.partial("excerpt_bytes")
	}
	source.Excerpts = []ReferenceExcerpt{{Kind: "file", URL: fileURL(link.repo, pinned, first, last), FirstLine: first, LastLine: last, Text: text}}
	return nil
}

func clipExcerpt(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && text[limit]&0xc0 == 0x80 {
		limit--
	}
	return text[:limit]
}

func conversation(ctx context.Context, reader *github.ReferenceReader, link referenceLink, source *ReferenceSource) error {
	pull := link.kind == "pull"
	item, err := reader.Conversation(ctx, link.number, pull)
	if err != nil {
		return err
	}
	if item.PullRequest != nil {
		pull = true
		source.Kind, source.URL = "pull", conversationURL(link.repo, "pull", link.number)
	}
	remaining := maxExcerptBytes
	appendText := func(excerpt ReferenceExcerpt, limit int) {
		body := clipExcerpt(excerpt.Text, min(remaining, limit))
		if len(body) < len(excerpt.Text) {
			source.partial("excerpt_bytes")
		}
		excerpt.Text = body
		remaining -= len(body)
		source.Excerpts = append(source.Excerpts, excerpt)
	}
	appendText(ReferenceExcerpt{Kind: "description", URL: source.URL, Title: clipExcerpt(item.Title, 512), Author: clipExcerpt(item.User.Login, 128), State: clipExcerpt(item.State, 32), Text: item.Body}, 1400)
	comments, discussionErr := reader.Discussion(ctx, link.number, pull, item.CommentCount, maxLinkedDiscussion)
	if item.CommentCount > len(comments) {
		source.partial("discussion_limit")
	}
	for _, comment := range comments {
		citation := source.URL
		if comment.ID > 0 {
			citation += "#issuecomment-" + strconv.FormatInt(comment.ID, 10)
		}
		appendText(ReferenceExcerpt{Kind: "comment", URL: citation, Author: clipExcerpt(comment.User.Login, 128), Text: comment.Body}, 240)
	}
	if discussionErr != nil {
		source.partial("discussion_unavailable")
		if errors.Is(discussionErr, github.ErrReferenceBudget) || ctx.Err() != nil {
			return discussionErr
		}
		source.fail(discussionErr)
	}
	if !pull {
		return nil
	}
	files, more, err := reader.PullFiles(ctx, link.number, maxLinkedPullFiles)
	if err != nil {
		source.partial("changes_unavailable")
		return err
	}
	if more {
		source.partial("changed_file_limit")
	}
	for _, file := range files {
		if file.Patch == "" {
			source.partial("patch_unavailable")
		}
		appendText(ReferenceExcerpt{Kind: "change", URL: source.URL + "/files", Path: clipExcerpt(file.Filename, 512), State: clipExcerpt(file.Status, 32), Text: file.Patch}, 280)
	}
	return nil
}

package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const FindCodeTool = "find_code"

const findCodeInstructions = ` For current-code questions, if an initial browse_repository find/list or issue/PR search yields no useful leads, call find_code before concluding there is insufficient evidence. If the results include plausible leads, inspect them first; use find_code if they turn out not to answer the question. Search with one to four short words or identifiers, not a full question. find_code searches paths and text in a limited index of the pinned default-branch snapshot, not past commits. Read the matching implementation and related tests or call sites with browse_repository read at the returned line numbers (omit commit for the same snapshot). Verify what the code does before answering. Cite paths, line ranges and the revision. An empty or partial index result does not establish absence.`

// CodeTerms accepts literal words or identifiers, not a regex or shell command.
func CodeTerms(query string) []string {
	if len(query) > 120 || !utf8.ValidString(query) || strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return nil
	}
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 || len(terms) > 4 {
		return nil
	}
	unique := terms[:0]
	for _, term := range terms {
		if strings.IndexFunc(term, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && !strings.ContainsRune("_-.", r)
		}) >= 0 || strings.IndexFunc(term, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0 {
			return nil
		}
		if !slices.Contains(unique, term) {
			unique = append(unique, term)
		}
	}
	return unique
}

// CodeArchiveHeader is attach-only. The header line is immediately followed
// by Size raw bytes; neither is forwarded to the model.
type CodeArchiveHeader struct {
	Revision string `json:"revision"`
	Size     int64  `json:"size"`
	Digest   string `json:"sha256"`
	Partial  bool   `json:"partial,omitempty"`
}

type CodeResult struct {
	Revision string        `json:"revision"`
	Matches  []CodeExcerpt `json:"matches"`
	Partial  bool          `json:"partial"`
}

type CodeExcerpt struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Text      string `json:"text,omitempty"`
}

type CodeSource func(context.Context) (data []byte, revision string, partial bool, err error)

func sendCodeArchive(ctx context.Context, w io.Writer, source CodeSource) (sent bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	data, revision, partial, err := source(ctx)
	if err != nil || len(data) == 0 || len(data) > MaxArchiveBytes || ctx.Err() != nil {
		return false, json.NewEncoder(w).Encode(RepositorySearchReply{Error: "Code search source is unavailable or exceeds checkout limits."})
	}
	digest := sha256.Sum256(data)
	header := &CodeArchiveHeader{Revision: revision, Size: int64(len(data)), Digest: hex.EncodeToString(digest[:]), Partial: partial}
	if err := json.NewEncoder(w).Encode(RepositorySearchReply{CodeArchive: header}); err != nil {
		return false, err
	}
	// CopyN uses bounded writes rather than bytes.Reader.WriteTo's single
	// write, since each attach-stream write becomes a WebSocket frame.
	_, err = io.CopyN(w, bytes.NewReader(data), int64(len(data)))
	return err == nil, err
}

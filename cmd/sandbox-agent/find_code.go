package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jbrisbin/pairwithme/internal/repository"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

const (
	maxCodeFile   = 256 << 10
	maxCodeIndex  = 24 << 20 // original and case-folded paths and text combined
	maxCodeHits   = 10
	maxCodeLines  = 3
	maxCodeLine   = 320
	codeIndexTime = 3 * time.Second
)

// codeSearch is used serially by one relay. The temporary intake is separate
// from Pi's cwd, contains only non-executable read-only files, and is removed
// before any excerpt is returned. Only the index stays for subsequent queries.
type codeSearch struct {
	scratch  string
	revision string
	partial  bool
	files    []codeFile
}

type codeFile struct {
	path, lowerPath string
	text, lowerText string
}

func (s *codeSearch) load(r io.Reader, header sandbox.CodeArchiveHeader) {
	if len(header.Revision) != 40 {
		return
	}
	if _, err := hex.DecodeString(header.Revision); err != nil {
		return
	}
	work, err := os.MkdirTemp(s.scratch, "code-search-")
	if err != nil {
		return
	}
	defer os.RemoveAll(work)
	root := filepath.Join(work, "source")
	if err := receiveArchiveMode(r, header.Size, header.Digest, work, root, true); err != nil {
		return
	}
	s.revision, s.partial = header.Revision, header.Partial
	ctx, cancel := context.WithTimeout(context.Background(), codeIndexTime)
	defer cancel()
	s.index(ctx, root)
}

func (s *codeSearch) index(ctx context.Context, root string) {
	var used int
	err := filepath.WalkDir(root, func(full string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			s.partial = true
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, full)
		path := filepath.ToSlash(rel)
		if err != nil || !entry.Type().IsRegular() || !repository.ValidPath(path) {
			s.partial = true
			return nil
		}
		file := codeFile{path: path, lowerPath: strings.ToLower(path)}
		used += len(file.path) + len(file.lowerPath)
		if used > maxCodeIndex {
			return fs.SkipAll
		}
		if data, err := readLimited(full, maxCodeFile); err != nil {
			s.partial = true
		} else if isCodeText(data) {
			original := string(data)
			lower := strings.ToLower(original)
			if bytes := len(original) + len(lower); bytes <= maxCodeIndex-used {
				file.text, file.lowerText = original, lower
				used += bytes
			} else {
				s.partial = true
			}
		}
		s.files = append(s.files, file)
		return nil
	})
	s.partial = s.partial || err != nil || used > maxCodeIndex
}

func isCodeText(data []byte) bool {
	return utf8.Valid(data) && strings.IndexFunc(string(data), func(r rune) bool {
		return unicode.IsControl(r) && !strings.ContainsRune("\t\r\n\f", r)
	}) < 0
}

type codeCandidate struct {
	file, score, line, offset int
}

func (s *codeSearch) lookup(ctx context.Context, query string) (*sandbox.CodeResult, string) {
	if s.revision == "" {
		return nil, "The code checkout could not be indexed."
	}
	terms := sandbox.CodeTerms(query)
	if len(terms) == 0 {
		return nil, "Use one to four short code search terms."
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out := &sandbox.CodeResult{Revision: s.revision, Partial: s.partial, Matches: []sandbox.CodeExcerpt{}}
	var matches []codeCandidate
	for i, file := range s.files {
		if ctx.Err() != nil {
			out.Partial = true
			break
		}
		pathScore := codeScore(file.lowerPath, terms)
		best := codeCandidate{file: i, score: pathScore}
		var line, offset int
		lowerText := file.lowerText
		for raw := range strings.Lines(file.text) {
			var lower string
			lower, lowerText, _ = strings.Cut(lowerText, "\n")
			line++
			if score := 2*codeScore(lower, terms) + pathScore; score > best.score {
				best.score, best.line, best.offset = score, line, offset
				if score == 2*len(terms)+pathScore {
					break
				}
			}
			offset += len(raw)
		}
		if best.score > 0 {
			matches = append(matches, best)
		}
	}
	slices.SortStableFunc(matches, func(a, b codeCandidate) int { return cmp.Compare(b.score, a.score) })
	out.Partial = out.Partial || len(matches) > maxCodeHits
	for _, hit := range matches[:min(maxCodeHits, len(matches))] {
		file := s.files[hit.file]
		excerpt := sandbox.CodeExcerpt{Path: file.path}
		// A path-only hit can still provide the start of the file for context.
		if file.text != "" {
			excerpt.StartLine = max(1, hit.line)
			excerpt.EndLine = excerpt.StartLine - 1
			var snippet strings.Builder
			for line := range strings.Lines(file.text[hit.offset:]) {
				line = strings.TrimRight(line, "\r\n")
				if len(line) > maxCodeLine {
					cut := maxCodeLine
					for !utf8.RuneStart(line[cut]) {
						cut--
					}
					line = line[:cut]
					out.Partial = true
				}
				snippet.WriteString(line)
				snippet.WriteByte('\n')
				excerpt.EndLine++
				if excerpt.EndLine-excerpt.StartLine+1 == maxCodeLines {
					break
				}
			}
			excerpt.Text = snippet.String()
		}
		out.Matches = append(out.Matches, excerpt)
	}
	return out, ""
}

func codeScore(text string, terms []string) (score int) {
	for _, term := range terms {
		if strings.Contains(text, term) {
			score++
		}
	}
	return score
}

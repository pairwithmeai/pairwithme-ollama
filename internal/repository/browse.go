// Package repository defines the bounded /ask repository browse protocol.
package repository

import (
	"encoding/hex"
	"strings"
	"unicode"
	"unicode/utf8"
)

const Tool = "browse_repository"

// Request never selects a repository, ref name, URL, or tree/blob ID. Commit
// can select only a commit already returned by this run's history lookup.
type Request struct {
	Action    string `json:"action"`
	Path      string `json:"path,omitempty"`
	Keyword   string `json:"keyword,omitempty"`
	Commit    string `json:"commit,omitempty"`
	Page      int    `json:"page,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
}

func (r Request) Valid() bool {
	if r.Commit != "" {
		if len(r.Commit) != 40 {
			return false
		}
		if _, err := hex.DecodeString(r.Commit); err != nil {
			return false
		}
	}
	if r.Path != "" && !ValidPath(r.Path) {
		return false
	}
	if r.Action == "find" {
		return r.Path == "" && r.Page >= 0 && r.Page <= 10 && r.StartLine == 0 && validKeyword(r.Keyword)
	}
	if r.Keyword != "" {
		return false
	}
	switch r.Action {
	case "list", "history":
		return r.Page >= 0 && r.Page <= 10 && r.StartLine == 0
	case "read":
		return r.Path != "" && r.Page == 0 && r.StartLine >= 0 && r.StartLine <= 262144
	default:
		return false
	}
}

// ValidPath accepts only bounded, nonempty, repository-relative paths.
func ValidPath(path string) bool {
	if len(path) == 0 || len(path) > 512 || !utf8.ValidString(path) || strings.ContainsAny(path, "\\") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) > 12 {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return false
		}
	}
	return true
}

func validKeyword(s string) bool {
	return s != "" && len(s) <= 80 && strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && !strings.ContainsRune("._-", r)
	}) < 0 && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsNumber(r)
	}) >= 0
}

type Entry struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type Commit struct {
	SHA     string `json:"sha"`
	Date    string `json:"date,omitempty"`
	Message string `json:"message"`
}

// Navigation outcomes describe only the requested path, not the answer to the question.
const (
	PathNotFound  = "path_not_found"
	NotADirectory = "not_a_directory"
	NotAFile      = "not_a_file"
)

// Snapshot identifies the revision behind each piece of evidence. Partial
// indicates evidence was omitted, including when no further page can be read.
type Snapshot struct {
	// On a navigation miss, Entries lists the nearest confirmed Directory
	// (the empty string denotes the root), not the requested Path.
	Outcome   string   `json:"outcome,omitempty"`
	Directory *string  `json:"directory,omitempty"`
	Action    string   `json:"action"`
	Path      string   `json:"path,omitempty"`
	Revision  string   `json:"revision"`
	Entries   []Entry  `json:"entries,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	Commits   []Commit `json:"commits,omitempty"`
	Text      string   `json:"text,omitempty"`
	StartLine int      `json:"start_line,omitempty"`
	NextLine  int      `json:"next_line,omitempty"`
	NextPage  int      `json:"next_page,omitempty"`
	Partial   bool     `json:"partial,omitempty"`
}

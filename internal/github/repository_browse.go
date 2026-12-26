package github

import (
	"context"
	"errors"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jbrisbin/pairwithme/internal/repository"
)

var ErrBrowseCommit = errors.New("commit was not returned by this run's repository history")

// RepositoryBrowser pins the default branch on first use and keeps a run-wide
// API budget. The attach relay calls it sequentially, with a deadline per call.
type RepositoryBrowser struct {
	reader *ReferenceReader
	budget *ReferenceBudget
	head   string
	seen   map[string]bool
}

func (c *Client) RepositoryBrowser(inst, id int64, repo string) (*RepositoryBrowser, error) {
	r, err := c.ReferenceReader(inst, id, repo, false)
	if err != nil {
		return nil, err
	}
	return &RepositoryBrowser{reader: r, budget: &ReferenceBudget{64, 12 << 20, 2 << 20}, seen: make(map[string]bool)}, nil
}

type browseCommit struct {
	SHA    string
	Commit struct {
		Message   string
		Committer struct{ Date string }
	}
}

// pinDefault uses the caller's budget, so an exhausted browse budget cannot
// prevent a separately budgeted fallback from pinning its first snapshot.
func (b *RepositoryBrowser) pinDefault(ctx context.Context) error {
	if b.head == "" {
		// Omitting sha on GitHub's commits API selects the default branch.
		var head []browseCommit
		if err := b.reader.get(ctx, "contents", "/commits?per_page=1", &head); err != nil {
			return err
		}
		if len(head) != 1 || !commitID.MatchString(head[0].SHA) {
			return ErrReferenceFile
		}
		b.head = strings.ToLower(head[0].SHA)
		b.seen[b.head] = true
	}
	return nil
}

// CodeSearchArchive loads source for the default-branch snapshot only. Check
// the archive against the Git tree: export-ignore can omit paths, and modified
// archive blobs (for example export-subst) are not evidence of tracked content.
func (b *RepositoryBrowser) CodeSearchArchive(ctx context.Context) (archive ImplementationArchive, revision string, partial bool, err error) {
	ctx = context.WithValue(ctx, referenceBudgetKey{}, &ReferenceBudget{8, 20 << 20, 16 << 20})
	if err = b.pinDefault(ctx); err != nil {
		return
	}
	tree, err := b.reader.commitTree(ctx, b.head)
	if err != nil {
		return archive, "", false, err
	}
	files, err := b.reader.client.implementationTree(ctx, b.reader.inst, b.reader.path, tree)
	if err != nil {
		return archive, "", false, err
	}
	archive, err = b.reader.client.implementationArchive(ctx, b.reader.inst, b.reader.path, b.head)
	if err != nil {
		return
	}
	verified := make(map[string]struct{}, len(archive.Files))
	partial = archive.Omitted > 0
	for _, file := range files {
		if file.Type == "tree" {
			continue
		}
		if got, ok := archive.Files[file.Path]; ok && got == file {
			verified[file.Path] = struct{}{}
		} else {
			partial = true
		}
	}
	if len(verified) != len(archive.Files) {
		return ImplementationArchive{}, "", false, ErrImplementationSource
	}
	return archive, b.head, partial, nil
}

func (b *RepositoryBrowser) Lookup(ctx context.Context, req repository.Request) (*repository.Snapshot, error) {
	if !req.Valid() {
		return nil, ErrReferenceFile
	}
	ctx = context.WithValue(ctx, referenceBudgetKey{}, b.budget)
	sha := strings.ToLower(req.Commit)
	if sha != "" && !b.seen[sha] {
		return nil, ErrBrowseCommit
	}
	if err := b.pinDefault(ctx); err != nil {
		return nil, err
	}
	if sha == "" {
		sha = b.head
	}
	out := &repository.Snapshot{Action: req.Action, Path: req.Path, Revision: sha}
	page := max(1, req.Page)
	var parts []string
	if req.Path != "" {
		parts = strings.Split(req.Path, "/")
	}
	switch req.Action {
	case "list", "read":
		dirs := parts
		if req.Action == "read" {
			dirs = parts[:len(parts)-1]
		}
		entries, depth, err := b.reader.walkTree(ctx, sha, dirs)
		if err != nil {
			return nil, err
		}
		if depth < len(dirs) {
			out.Outcome = repository.PathNotFound
			if _, ok := findTreeEntry(entries, dirs[depth]); ok {
				out.Outcome = repository.NotADirectory
			}
		} else if req.Action == "read" {
			entry, ok := findTreeEntry(entries, parts[len(parts)-1])
			switch {
			case !ok:
				out.Outcome = repository.PathNotFound
			case !entry.regular():
				out.Outcome = repository.NotAFile
			default:
				text, err := b.reader.readTreeFile(ctx, entry)
				if err != nil {
					return nil, err
				}
				out.StartLine = max(1, req.StartLine)
				out.Text, out.NextLine, out.Partial = browseExcerpt(text, out.StartLine)
				return out, nil
			}
		}
		directory := strings.Join(dirs[:depth], "/")
		if out.Outcome != "" {
			out.Directory = &directory
			page = 1 // Page numbers for a missing path don't apply to its parent.
		}
		browseList(out, directory, entries, page)
	case "find":
		if err := b.findPaths(ctx, out, req.Keyword, page); err != nil {
			return nil, err
		}
	case "history":
		const size = 10
		q := url.Values{"sha": {sha}, "page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(size)}}
		if req.Path != "" {
			q.Set("path", req.Path)
		}
		var commits []browseCommit
		if err := b.reader.get(ctx, "contents", "/commits?"+q.Encode(), &commits); err != nil {
			return nil, err
		}
		for _, c := range commits[:min(size, len(commits))] {
			if !commitID.MatchString(c.SHA) {
				out.Partial = true
				continue
			}
			id := strings.ToLower(c.SHA)
			b.seen[id] = true
			out.Partial = out.Partial || len(c.Commit.Message) > 512
			out.Commits = append(out.Commits, repository.Commit{SHA: id, Message: Truncate(c.Commit.Message, 512), Date: Truncate(c.Commit.Committer.Date, 40)})
		}
		// A full page may have more results; never claim it is exhaustive.
		browseMorePages(out, page, len(commits) >= size)
	}
	return out, nil
}

// findPaths searches only names in the pinned Git tree, never blob contents.
// The existing API response/request budgets cap the recursive tree load.
func (b *RepositoryBrowser) findPaths(ctx context.Context, out *repository.Snapshot, keyword string, page int) error {
	sha, err := b.reader.commitTree(ctx, out.Revision)
	if err != nil {
		return err
	}
	var tree struct {
		Truncated bool
		Tree      []referenceTreeEntry
	}
	if err := b.reader.get(ctx, "contents", "/git/trees/"+sha+"?recursive=1", &tree); err != nil {
		return err
	}
	if tree.Tree == nil {
		return ErrReferenceFile
	}
	out.Partial = tree.Truncated
	keyword = strings.ToLower(keyword)
	var names, nested []string
	for _, e := range tree.Tree {
		if !e.regular() || !strings.Contains(strings.ToLower(e.Path), keyword) {
			continue
		}
		if !repository.ValidPath(e.Path) || !commitID.MatchString(e.SHA) {
			out.Partial = true
			continue
		}
		if strings.Contains(strings.ToLower(path.Base(e.Path)), keyword) {
			names = append(names, e.Path)
		} else {
			nested = append(nested, e.Path)
		}
	}
	slices.Sort(names)
	slices.Sort(nested)
	paths := append(names, nested...)
	const size = 20
	start := min((page-1)*size, len(paths))
	end := min(start+size, len(paths))
	out.Paths = paths[start:end]
	browseMorePages(out, page, end < len(paths))
	return nil
}

func browseList(out *repository.Snapshot, directory string, entries []referenceTreeEntry, page int) {
	const size = 50
	start := min((page-1)*size, len(entries))
	end := min(start+size, len(entries))
	for _, e := range entries[start:end] {
		if !validPathPart(e.Path) || len(e.Path)+len(directory)+1 > 512 {
			out.Partial = true
			continue
		}
		switch {
		case e.Type == "tree":
			out.Entries = append(out.Entries, repository.Entry{Name: e.Path, Kind: "directory"})
		case e.regular():
			out.Entries = append(out.Entries, repository.Entry{Name: e.Path, Kind: "file"})
		default:
			out.Partial = true // No symlinks, submodules or other special entries.
		}
	}
	browseMorePages(out, page, end < len(entries))
}

func browseMorePages(out *repository.Snapshot, page int, more bool) {
	if more {
		out.Partial = true
		if page < 10 {
			out.NextPage = page + 1
		}
	}
}

func browseExcerpt(text string, start int) (excerpt string, next int, partial bool) {
	const maxBytes, maxLines = 12 << 10, 120
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var out strings.Builder
	for i := start - 1; i < len(lines); i++ {
		line := lines[i]
		if i >= start-1+maxLines || (out.Len() > 0 && out.Len()+len(line) > maxBytes) {
			return out.String(), i + 1, true
		}
		if len(line) > maxBytes {
			if i+1 < len(lines) {
				next = i + 2
			}
			cut := maxBytes
			for !utf8.RuneStart(line[cut]) {
				cut--
			}
			return line[:cut], next, true
		}
		out.WriteString(line)
	}
	return out.String(), 0, false
}

package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

// exportResult is the changed tree against the base commit.
type exportResult struct {
	BaseCommit string
	Changes    []sandbox.Change
	Rejected   []sandbox.Rejected
}

// maxExportBytes bounds the file contents one export reads.
const maxExportBytes = sandbox.MaxExportBytes

var errExportTooLarge = errors.New("changed file contents exceed the export limit")

type baseEntry struct {
	mode, sha string
}

// exportChanges compares the work tree with base.
//
// It seeds a private index (g.index) with base, so pi's index is never
// touched, and asks git only for the base listing and for untracked files
// that .gitignore does not exclude. File contents are read and hashed here,
// so the result is the exact bytes on disk whatever the attributes, filters
// or git version. Renames are a delete plus an add; symlinks, nested
// repositories (every path under them, base files included) and files over
// 4 MiB are rejected; paths under .git (any case) are never reported. Changes
// and rejections are sorted by path. New files under generated dependency,
// build and coverage directories are rejected; base-tracked files are exempt.
//
// Contents past the maxExportBytes budget fail the export, unless
// omitOverBudget is set (snapshots), when those files move to rejected as
// omitted instead.
func exportChanges(ctx context.Context, g gitRunner, base string, omitOverBudget bool) (exportResult, error) {
	res := exportResult{BaseCommit: base, Changes: []sandbox.Change{}}
	if g.index == "" {
		return res, errors.New("export needs a private index")
	}
	for _, f := range []string{g.index, g.index + ".lock"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return res, err
		}
	}
	if _, err := g.run(ctx, nil, "read-tree", base); err != nil {
		return res, err
	}
	out, err := g.run(ctx, nil, "ls-files", "-s", "-z")
	if err != nil {
		return res, err
	}
	baseFiles := map[string]baseEntry{}
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// "<mode> <sha> <stage>\t<path>"
		meta, p, ok := strings.Cut(string(rec), "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return res, fmt.Errorf("unexpected ls-files record %q", rec)
		}
		baseFiles[p] = baseEntry{mode: f[0], sha: f[1]}
	}
	out, err = g.run(ctx, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return res, err
	}

	nested := map[string]bool{}
	nestedCache := map[string]bool{}
	paths := make([]string, 0, len(baseFiles))
	for p := range baseFiles {
		if underGit(p) {
			continue
		}
		// The whole nested directory is rejected, base files included.
		if d := nestedAncestor(g.repo, p, nestedCache); d != "" {
			nested[d] = true
			continue
		}
		paths = append(paths, p)
	}
	for _, rec := range bytes.Split(out, []byte{0}) {
		p := string(rec)
		switch {
		case p == "" || underGit(p):
			continue
		case strings.HasSuffix(p, "/"):
			// ls-files lists a nested repository as its directory.
			nested[strings.TrimSuffix(p, "/")] = true
			continue
		}
		if _, ok := baseFiles[p]; ok {
			continue
		}
		if d := nestedAncestor(g.repo, p, nestedCache); d != "" {
			nested[d] = true
			continue
		}
		paths = append(paths, p)
	}
	// A directory ls-files reported as a nested repository also covers base
	// files under it.
	kept := paths[:0]
	for _, p := range paths {
		if !underNested(p, nested) {
			kept = append(kept, p)
		}
	}
	paths = kept
	sort.Strings(paths)

	var total int64
	for _, p := range paths {
		be, inBase := baseFiles[p]
		if !inBase && underGenerated(p) {
			res.Rejected = append(res.Rejected, sandbox.Rejected{Path: p, Kind: "generated"})
			continue
		}
		fi, err := lstatInRepo(g.repo, p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotInTree) {
				if inBase {
					res.Changes = append(res.Changes, sandbox.Change{Path: p, Delete: true})
				}
				continue
			}
			return res, err
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			res.Rejected = append(res.Rejected, sandbox.Rejected{Path: p, Kind: "symlink"})
			continue
		case !fi.Mode().IsRegular():
			// A directory or special file where a file was: git would not
			// track it, so the file is gone.
			if inBase {
				res.Changes = append(res.Changes, sandbox.Change{Path: p, Delete: true})
			}
			continue
		case fi.Size() > maxFileBytes:
			res.Rejected = append(res.Rejected, sandbox.Rejected{Path: p, Kind: "too_large"})
			continue
		}
		mode := "100644"
		if fi.Mode().Perm()&0o100 != 0 {
			mode = "100755"
		}
		content, err := readLimited(filepath.Join(g.repo, filepath.FromSlash(p)), maxFileBytes)
		if errors.Is(err, errFileTooLarge) {
			res.Rejected = append(res.Rejected, sandbox.Rejected{Path: p, Kind: "too_large"})
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			if inBase {
				res.Changes = append(res.Changes, sandbox.Change{Path: p, Delete: true})
			}
			continue
		}
		if err != nil {
			return res, err
		}
		if inBase && be.mode == mode && be.sha == blobSHA(content) {
			continue
		}
		if total+int64(len(content)) > maxExportBytes {
			if !omitOverBudget {
				return res, fmt.Errorf("%w (%d bytes)", errExportTooLarge, maxExportBytes)
			}
			res.Rejected = append(res.Rejected, sandbox.Rejected{Path: p, Kind: "omitted"})
			continue
		}
		total += int64(len(content))
		res.Changes = append(res.Changes, sandbox.Change{Path: p, Content: content, Mode: mode})
	}
	for d := range nested {
		res.Rejected = append(res.Rejected, sandbox.Rejected{Path: d, Kind: "nested_repo"})
	}
	sort.Slice(res.Rejected, func(i, j int) bool { return res.Rejected[i].Path < res.Rejected[j].Path })
	return res, nil
}

// underGenerated matches directory components only, at any repository depth.
// Base-tracked files are exempt so intentional edits and deletions survive.
func underGenerated(p string) bool {
	for _, part := range strings.Split(path.Dir(p), "/") {
		switch part {
		case "node_modules", "dist", "build", "coverage":
			return true
		}
	}
	return false
}

// underGit reports a path with a .git component in any case. Git refuses such
// paths case-insensitively, and on a case-insensitive file system they are
// the repository itself.
func underGit(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

// underNested reports whether p is inside one of the nested directories.
func underNested(p string, nested map[string]bool) bool {
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if nested[d] {
			return true
		}
	}
	return false
}

// nestedAncestor returns the outermost directory above p (not the repository
// root) that has its own .git entry, or "". Symlinks in the path are not
// followed.
func nestedAncestor(repo, p string, cache map[string]bool) string {
	found := ""
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		has, ok := cache[d]
		if !ok {
			_, err := lstatInRepo(repo, d+"/.git")
			has = err == nil
			cache[d] = has
		}
		if has {
			found = d
		}
	}
	return found
}

var errNotInTree = errors.New("a parent directory is not a directory")

// lstatInRepo stats p without following symlinks in p or its parents, so a
// directory replaced by a symlink cannot make export read outside the tree.
func lstatInRepo(repo, p string) (fs.FileInfo, error) {
	parts := strings.Split(p, "/")
	cur := repo
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, errNotInTree
		}
	}
	return os.Lstat(filepath.Join(cur, parts[len(parts)-1]))
}

var errFileTooLarge = errors.New("file too large")

// readLimited reads a regular file of at most max bytes without following a
// final symlink.
func readLimited(name string, max int64) ([]byte, error) {
	f, err := openNoFollow(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errFileTooLarge
	}
	if b == nil {
		b = []byte{}
	}
	return b, nil
}

// openNoFollow opens name read-only, failing on a final symlink and not
// blocking if it was swapped for a FIFO.
func openNoFollow(name string) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fs.ErrNotExist
	}
	return f, err
}

// blobSHA is git's SHA-1 object id for a blob with content b.
func blobSHA(b []byte) string {
	h := sha1.New()
	io.WriteString(h, "blob "+strconv.Itoa(len(b))+"\x00")
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

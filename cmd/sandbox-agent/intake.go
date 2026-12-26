package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

// Workspace limits applied to intake.
const (
	maxIntakeFiles   = 20000
	maxIntakeBytes   = 128 << 20 // file contents
	maxFileBytes     = 4 << 20
	maxIntakeArchive = sandbox.MaxArchiveBytes // compressed stream, allowing tar overhead
)

// The local base commit.
const (
	baseCommitAuthor  = "pairwithme"
	baseCommitEmail   = "agent@pairwithme.invalid"
	baseCommitDate    = "2000-01-01T00:00:00+0000"
	baseCommitUnix    = 946684800 // baseCommitDate
	baseCommitMessage = "base"
)

var errUnsafeArchive = errors.New("unsafe source archive")

// receiveArchive copies exactly size bytes from r to a file, checks the
// digest and unpacks it into repo, which it recreates.
func receiveArchive(r io.Reader, size int64, digest, scratch, repo string) error {
	return receiveArchiveMode(r, size, digest, scratch, repo, false)
}

func receiveArchiveMode(r io.Reader, size int64, digest, scratch, repo string, readOnly bool) error {
	if size <= 0 || size > maxIntakeArchive {
		return fmt.Errorf("archive size %d out of range", size)
	}
	f, err := os.Create(filepath.Join(scratch, "intake.tar.gz"))
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, size)); err != nil || n != size {
		return fmt.Errorf("archive: received %d of %d bytes: %v", n, size, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, digest) {
		return errors.New("archive digest does not match")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := os.RemoveAll(repo); err != nil {
		return err
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return err
	}
	_, _, err = unpackArchiveMode(f, repo, readOnly)
	return err
}

// validPath reports whether p is a clean, relative, slash-separated path with
// no traversal, backslashes, control characters or .git component.
func validPath(p string) bool {
	if p == "" || p != path.Clean(p) || path.IsAbs(p) || strings.ContainsAny(p, "\\:") || p == ".." || strings.HasPrefix(p, "../") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return !underGit(p)
}

// unpackArchive extracts a gzip tar into dst (which must exist and be empty).
// Directories are skipped; anything else that is not a regular file with a
// valid path, or any limit exceeded, fails the whole archive. Executable bits
// are kept.
func unpackArchive(r io.Reader, dst string) (files int, total int64, err error) {
	return unpackArchiveMode(r, dst, false)
}

func unpackArchiveMode(r io.Reader, dst string, readOnly bool) (files int, total int64, err error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: %v", errUnsafeArchive, err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files, total, nil
		}
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %v", errUnsafeArchive, err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		switch {
		case h.Typeflag != tar.TypeReg:
			return 0, 0, fmt.Errorf("%w: %q is not a regular file", errUnsafeArchive, h.Name)
		case !validPath(h.Name):
			return 0, 0, fmt.Errorf("%w: invalid path %q", errUnsafeArchive, h.Name)
		case h.Size < 0 || h.Size > maxFileBytes:
			return 0, 0, fmt.Errorf("%w: %q exceeds %d bytes", errUnsafeArchive, h.Name, maxFileBytes)
		case files+1 > maxIntakeFiles:
			return 0, 0, fmt.Errorf("%w: more than %d files", errUnsafeArchive, maxIntakeFiles)
		case total+h.Size > maxIntakeBytes:
			return 0, 0, fmt.Errorf("%w: contents exceed %d bytes", errUnsafeArchive, maxIntakeBytes)
		}
		files++
		total += h.Size
		mode := os.FileMode(0o644)
		if readOnly {
			mode = 0o400
		} else if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		target := filepath.Join(dst, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return 0, 0, fmt.Errorf("%w: %q: %v", errUnsafeArchive, h.Name, err)
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %q: %v", errUnsafeArchive, h.Name, err)
		}
		n, err := io.Copy(f, io.LimitReader(tr, h.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil && n != h.Size {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %q: %v", errUnsafeArchive, h.Name, err)
		}
		if err := os.Chmod(target, mode); err != nil {
			return 0, 0, err
		}
	}
}

// commitBase initializes repo as a git repository and commits its regular
// files with a fixed author and date, returning the commit.
//
// The commit is written with git fast-import from the bytes on disk, so git
// attributes in the tree (text=auto, filters) cannot change the base. The
// repository's own index is then set to the base for pi.
func commitBase(ctx context.Context, g gitRunner) (string, error) {
	if _, err := g.run(ctx, nil, "init", "-q"); err != nil {
		return "", err
	}
	var files []string
	err := filepath.WalkDir(g.repo, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(g.repo, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && !underGit(rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeFastImport(pw, g.repo, files)) }()
	if _, err := g.run(ctx, pr, "fast-import", "--quiet"); err != nil {
		return "", err
	}
	if _, err := g.run(ctx, nil, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	out, err := g.run(ctx, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// writeFastImport writes a fast-import stream with one commit of files on
// refs/heads/main (HEAD after git init with init.defaultBranch=main).
func writeFastImport(w io.Writer, repo string, files []string) error {
	bw := bufio.NewWriterSize(w, 256<<10)
	who := fmt.Sprintf("%s <%s> %d +0000", baseCommitAuthor, baseCommitEmail, baseCommitUnix)
	fmt.Fprintf(bw, "feature done\ncommit refs/heads/main\nauthor %s\ncommitter %s\ndata %d\n%s\n", who, who, len(baseCommitMessage), baseCommitMessage)
	for _, rel := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		content, err := readLimited(full, maxFileBytes)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		fi, err := os.Lstat(full)
		if err != nil {
			return err
		}
		mode := "100644"
		if fi.Mode().Perm()&0o100 != 0 {
			mode = "100755"
		}
		fmt.Fprintf(bw, "M %s inline %s\ndata %d\n", mode, fastImportPath(rel), len(content))
		bw.Write(content)
		bw.WriteByte('\n')
	}
	bw.WriteString("done\n")
	return bw.Flush()
}

// fastImportPath quotes a path that starts with a double quote, which
// fast-import would otherwise read as C-style quoted. Intake paths contain no
// control characters, so only backslash and double quote need escaping.
func fastImportPath(p string) string {
	if !strings.HasPrefix(p, `"`) {
		return p
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p) + `"`
}

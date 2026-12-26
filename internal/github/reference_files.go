package github

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxRefComponents = 8
	maxBlobBytes     = 256 << 10
)

func validPathPart(s string) bool {
	return s != "" && s != "." && s != ".." && utf8.ValidString(s) &&
		!strings.ContainsAny(s, "/\\") && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validRef(parts []string) bool {
	for _, s := range parts {
		if !validPathPart(s) || s == "@" || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".lock") ||
			strings.Contains(s, "..") || strings.Contains(s, "@{") || strings.ContainsAny(s, " ~^:?*[") {
			return false
		}
	}
	return !strings.HasSuffix(parts[len(parts)-1], ".")
}

type gitObject struct {
	SHA  string
	Type string
}

// FileRef finds the longest supported ref prefix; a branch wins over a tag
// with the same name. The remainder is the file path, not an API route.
func (r *ReferenceReader) FileRef(ctx context.Context, parts []string) (string, []string, error) {
	if len(parts) < 2 || r.crossRepo {
		return "", nil, ErrReferenceFile
	}
	for _, s := range parts {
		if !validPathPart(s) {
			return "", nil, ErrReferenceFile
		}
	}
	if commitID.MatchString(parts[0]) {
		return strings.ToLower(parts[0]), parts[1:], nil
	}
	for i := min(len(parts)-1, maxRefComponents); i > 0; i-- {
		if !validRef(parts[:i]) {
			continue
		}
		encoded := make([]string, i)
		for j, s := range parts[:i] {
			encoded[j] = url.PathEscape(s)
		}
		for _, kind := range []string{"heads", "tags"} {
			var ref struct {
				Ref    string
				Object gitObject
			}
			err := r.get(ctx, "contents", "/git/ref/"+kind+"/"+strings.Join(encoded, "/"), &ref)
			if err != nil {
				var apiErr *Error
				if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
					continue
				}
				return "", nil, err
			}
			if ref.Ref != "refs/"+kind+"/"+strings.Join(parts[:i], "/") {
				return "", nil, ErrReferenceFile
			}
			obj := ref.Object
			for depth := 0; depth < 4 && obj.Type == "tag" && commitID.MatchString(obj.SHA); depth++ {
				var tag struct{ Object gitObject }
				if err := r.get(ctx, "contents", "/git/tags/"+obj.SHA, &tag); err != nil {
					return "", nil, err
				}
				obj = tag.Object
			}
			if obj.Type != "commit" || !commitID.MatchString(obj.SHA) {
				return "", nil, ErrReferenceFile
			}
			return strings.ToLower(obj.SHA), parts[i:], nil
		}
	}
	return "", nil, ErrReferenceFile
}

type referenceTreeEntry struct {
	Path, Type, Mode, SHA string
	Size                  int64
}

func (e referenceTreeEntry) regular() bool {
	return e.Type == "blob" && (e.Mode == "100644" || e.Mode == "100755")
}

func (r *ReferenceReader) commitTree(ctx context.Context, commit string) (string, error) {
	if !commitID.MatchString(commit) || r.crossRepo {
		return "", ErrReferenceFile
	}
	var revision struct {
		SHA  string
		Tree gitObject
	}
	if err := r.get(ctx, "contents", "/git/commits/"+commit, &revision); err != nil {
		return "", err
	}
	if !strings.EqualFold(revision.SHA, commit) || !commitID.MatchString(revision.Tree.SHA) {
		return "", ErrReferenceFile
	}
	return revision.Tree.SHA, nil
}

// walkTree returns the nearest confirmed directory and the number of path
// components resolved. A missing directory is not a failed GitHub request.
func (r *ReferenceReader) walkTree(ctx context.Context, commit string, dirs []string) ([]referenceTreeEntry, int, error) {
	sha, err := r.commitTree(ctx, commit)
	if err != nil {
		return nil, 0, err
	}
	for depth := 0; ; depth++ {
		var tree struct {
			Truncated bool
			Tree      []referenceTreeEntry
		}
		if err := r.get(ctx, "contents", "/git/trees/"+sha, &tree); err != nil {
			return nil, 0, err
		}
		if tree.Truncated {
			return nil, 0, ErrReferenceSize
		}
		if tree.Tree == nil {
			return nil, 0, ErrReferenceFile
		}
		if depth == len(dirs) {
			return tree.Tree, depth, nil
		}
		sha = ""
		for _, e := range tree.Tree {
			if e.Path == dirs[depth] && e.Type == "tree" {
				if !commitID.MatchString(e.SHA) {
					return nil, 0, ErrReferenceFile
				}
				sha = e.SHA
				break
			}
		}
		if sha == "" {
			return tree.Tree, depth, nil
		}
	}
}

// TextFile walks non-recursive Git trees at a pinned commit. Reading a blob
// directly prevents the Contents API from dereferencing symlinks or submodules.
func (r *ReferenceReader) TextFile(ctx context.Context, commit string, path []string) (string, error) {
	if len(path) == 0 {
		return "", ErrReferenceFile
	}
	dirs := path[:len(path)-1]
	entries, depth, err := r.walkTree(ctx, commit, dirs)
	if err != nil {
		return "", err
	}
	if entry, ok := findTreeEntry(entries, path[len(path)-1]); depth == len(dirs) && ok {
		return r.readTreeFile(ctx, entry)
	}
	return "", ErrReferenceFile
}

func findTreeEntry(entries []referenceTreeEntry, name string) (referenceTreeEntry, bool) {
	for _, e := range entries {
		if e.Path == name {
			return e, true
		}
	}
	return referenceTreeEntry{}, false
}

func (r *ReferenceReader) readTreeFile(ctx context.Context, e referenceTreeEntry) (string, error) {
	if !e.regular() || !commitID.MatchString(e.SHA) {
		return "", ErrReferenceFile
	}
	if e.Size > maxBlobBytes {
		return "", ErrReferenceSize
	}
	return r.textBlob(ctx, e.SHA)
}

func (r *ReferenceReader) textBlob(ctx context.Context, sha string) (string, error) {
	var blob struct {
		Content, Encoding string
		Size              int
	}
	if err := r.get(ctx, "contents", "/git/blobs/"+sha, &blob); err != nil {
		return "", err
	}
	if blob.Encoding != "base64" {
		return "", ErrReferenceFile
	}
	data, err := base64.StdEncoding.DecodeString(blob.Content)
	if err != nil || len(data) != blob.Size || len(data) > maxBlobBytes || !utf8.Valid(data) ||
		strings.IndexFunc(string(data), func(r rune) bool { return r != '\n' && r != '\r' && r != '\t' && unicode.IsControl(r) }) >= 0 ||
		strings.HasPrefix(string(data), "version https://git-lfs.github.com/spec/v1\n") {
		return "", ErrReferenceFile
	}
	return string(data), nil
}

package github

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Issue is an issue or pull request conversation.
type Issue struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	PullRequest *struct{} `json:"pull_request"`
}

// Comment is one issue comment.
type Comment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	CreatedAt time.Time `json:"created_at"`
}

// Issue returns an issue or pull request conversation header.
func (c *Client) Issue(ctx context.Context, inst int64, repo string, number int64) (Issue, error) {
	var i Issue
	p, err := repoPath(repo)
	if err != nil {
		return i, err
	}
	_, _, err = c.request(ctx, inst, http.MethodGet, p+"/issues/"+strconv.FormatInt(number, 10), "", nil, &i)
	return i, err
}

// Comments returns up to max comments, oldest first.
func (c *Client) Comments(ctx context.Context, inst int64, repo string, number int64, max int) ([]Comment, error) {
	p, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	var all []Comment
	for page := 1; len(all) < max; page++ {
		var batch []Comment
		path := fmt.Sprintf("%s/issues/%d/comments?per_page=100&page=%d", p, number, page)
		if _, _, err := c.request(ctx, inst, http.MethodGet, path, "", nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	if len(all) > max {
		all = all[len(all)-max:]
	}
	return all, nil
}

// MaxCommentBytes is GitHub's comment body limit, with room for a marker.
const MaxCommentBytes = 65000

// CreateComment posts a comment and returns its id.
func (c *Client) CreateComment(ctx context.Context, inst int64, repo string, number int64, body string) (int64, error) {
	p, err := repoPath(repo)
	if err != nil {
		return 0, err
	}
	var out Comment
	_, _, err = c.request(ctx, inst, http.MethodPost, p+"/issues/"+strconv.FormatInt(number, 10)+"/comments", "", map[string]string{"body": Truncate(body, MaxCommentBytes)}, &out)
	return out.ID, err
}

// Truncate cuts s to at most n bytes on a rune boundary, with a note.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	note := "\n\n_(truncated)_"
	if n < 2*len(note) {
		note = ""
	}
	cut := max(n-len(note), 0)
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + note
}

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
	Number       int64  `json:"number"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	State        string `json:"state"`
	HTMLURL      string `json:"html_url"`
	CommentCount int    `json:"comments"`
	User         struct {
		Login string `json:"login"`
	} `json:"user"`
	PullRequest *struct{} `json:"pull_request"`
}

// Comment is one issue comment.
type Comment struct {
	ID      int64  `json:"id"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	User    struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	PerformedViaGitHubApp *CommentApp `json:"performed_via_github_app"`
	CreatedAt             time.Time   `json:"created_at"`
}

// CommentApp is GitHub's attribution for a comment made through an App.
type CommentApp struct {
	ID int64 `json:"id"`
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
		batch, err := c.commentPage(ctx, inst, p, number, page)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < commentPageSize {
			break
		}
	}
	if len(all) > max {
		all = all[len(all)-max:]
	}
	return all, nil
}

const commentPageSize = 100

func (c *Client) commentPage(ctx context.Context, inst int64, repoPath string, number int64, page int) ([]Comment, error) {
	var batch []Comment
	path := fmt.Sprintf("%s/issues/%d/comments?per_page=%d&page=%d", repoPath, number, commentPageSize, page)
	_, _, err := c.request(ctx, inst, http.MethodGet, path, "", nil, &batch)
	return batch, err
}

// RecentComments reads the tail of the issue conversation using the comment
// count from Issue. It constructs page requests locally and reads at most two
// pages. This keeps recent replies visible to deduplication on long threads.
func (c *Client) RecentComments(ctx context.Context, inst int64, repo string, number int64, count, limit int) ([]Comment, error) {
	p, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	page := 1
	if count > 0 {
		page += (count - 1) / commentPageSize
	}
	all, err := c.commentPage(ctx, inst, p, number, page)
	if err != nil {
		return nil, err
	}
	if len(all) < limit && page > 1 {
		prev, err := c.commentPage(ctx, inst, p, number, page-1)
		if err != nil {
			return nil, err
		}
		all = append(prev, all...)
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all, nil
}

// UpdateComment updates a worker reply identified from this issue's comments.
func (c *Client) UpdateComment(ctx context.Context, inst int64, repo string, id int64, body string) error {
	p, err := repoPath(repo)
	if err != nil {
		return err
	}
	_, _, err = c.request(ctx, inst, http.MethodPatch, p+"/issues/comments/"+strconv.FormatInt(id, 10), "", map[string]string{"body": Truncate(body, MaxCommentBytes)}, nil)
	return err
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

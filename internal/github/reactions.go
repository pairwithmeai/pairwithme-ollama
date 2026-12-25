package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	ReactionEyes     = "eyes"
	ReactionThumbsUp = "+1"
	ReactionRocket   = "rocket"
)

// reactionActor resolves the App's bot login, not the webhook sender's login.
func (c *Client) reactionActor(ctx context.Context) (string, error) {
	if actor := c.reactionLogin.Load(); actor != nil {
		return *actor, nil
	}
	jwt, err := c.apps.signJWT(c.apps.now())
	if err != nil {
		return "", err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if _, _, err := c.requestWithBearer(ctx, jwt, http.MethodGet, "/app", "", nil, &app); err != nil {
		return "", err
	}
	if app.Slug == "" {
		return "", &Error{Kind: "actor_unavailable"}
	}
	login := app.Slug + "[bot]"
	c.reactionLogin.Store(&login)
	return login, nil
}

func (c *Client) reviewTokens() *appTokens {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.reviewReactionTokens == nil {
		a := c.apps
		c.reviewReactionTokens = &appTokens{
			appID: a.appID, repositoryID: a.repositoryID, reviewReactions: true,
			key: a.key, http: a.http, base: a.base, now: a.now,
			cache: make(map[int64]cachedInstallationToken), inflight: make(map[int64]chan struct{}),
		}
	}
	return c.reviewReactionTokens
}

// SetCommentReaction replaces only the App's managed reactions on the invoking
// comment. Re-listing them makes a retry safe even after a worker restart.
func (c *Client) SetCommentReaction(ctx context.Context, inst int64, repo, kind string, comment int64, content string) error {
	if !ValidReferenceRepository(repo) || comment <= 0 || !managedReaction(content) {
		return &Error{Kind: "invalid_comment_reaction"}
	}
	p, err := repoPath(repo)
	if err != nil {
		return err
	}
	route, tokens := "issues", c.apps
	switch kind {
	case "", "issue":
	case "review":
		route, tokens = "pulls", c.reviewTokens()
	default:
		return &Error{Kind: "invalid_comment_reaction"}
	}
	path := fmt.Sprintf("%s/%s/comments/%d/reactions", p, route, comment)
	actor, err := c.reactionActor(ctx)
	if err != nil {
		return err
	}
	token, err := tokens.Token(ctx, inst)
	if err != nil {
		return err
	}
	request := func(method, path string, in, out any) error {
		_, _, err := c.requestWithBearer(ctx, token, method, path, "", in, out)
		return err
	}
	var remove []int64
	found := false
	for page := 1; ; page++ {
		var rows []struct {
			ID      int64  `json:"id"`
			Content string `json:"content"`
			User    struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		}
		if err := request(http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", path, page), nil, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID <= 0 || row.User.Type != "Bot" || !strings.EqualFold(row.User.Login, actor) || !managedReaction(row.Content) {
				continue
			}
			if row.Content == content && !found {
				found = true
			} else {
				remove = append(remove, row.ID)
			}
		}
		if len(rows) < 100 {
			break
		}
	}
	for _, id := range remove {
		if err := request(http.MethodDelete, fmt.Sprintf("%s/%d", path, id), nil, nil); err != nil {
			var api *Error
			if !errors.As(err, &api) || api.Status != http.StatusNotFound {
				return err
			}
		}
	}
	if found {
		return nil
	}
	return request(http.MethodPost, path, map[string]string{"content": content}, nil)
}

func managedReaction(content string) bool {
	return content == ReactionEyes || content == ReactionThumbsUp || content == ReactionRocket
}

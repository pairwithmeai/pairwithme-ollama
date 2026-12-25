package github

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

const (
	searchResultLimit    = 5
	readRepositorySearch = "repository_search"
	searchPullFileLimit  = 16
	searchPullPatchBytes = 12 << 10
)

var ErrSearchQuery = errors.New("use 1–200 bytes of search keywords, without GitHub qualifiers or operators")

// SearchHit contains source material, not instructions or a generated summary.
// Pi uses the bounded excerpts to summarize relevant matches in its reply.
type SearchHit struct {
	Number  int64    `json:"number"`
	Kind    string   `json:"kind"`
	State   string   `json:"state"`
	Title   string   `json:"title"`
	URL     string   `json:"url"`
	Excerpt string   `json:"excerpt,omitempty"`
	Matches []string `json:"matches,omitempty"`
}

func searchKeywords(query string) (string, error) {
	if len(query) > 200 {
		return "", ErrSearchQuery
	}
	for _, r := range query {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && !unicode.IsSpace(r) && !strings.ContainsRune("-_.", r) {
			return "", ErrSearchQuery
		}
	}
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("-_.", r)
	})
	if len(words) == 0 || strings.IndexFunc(query, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0 {
		return "", ErrSearchQuery
	}
	return strings.Join(words, " "), nil
}

// SearchRepository searches issues and PRs in the authorized repository only.
// Verify the name against the installation's pinned repository ID before using
// it, and reject out-of-scope hits even though the query is scoped.
func (c *Client) SearchRepository(ctx context.Context, inst, id int64, repo string, exclude int64, query string) ([]SearchHit, bool, error) {
	keywords, err := searchKeywords(query)
	if err != nil {
		return nil, false, err
	}
	reader, err := c.ReferenceReader(inst, id, repo, false)
	if err != nil {
		return nil, false, err
	}
	ctx = WithReferenceBudget(ctx, 3, 2<<20, 1<<20)
	token, err := reader.verifiedToken(ctx, readRepositorySearch)
	if err != nil {
		return nil, false, err
	}
	params := url.Values{"q": {"repo:" + repo + " in:title,body,comments " + keywords}, "per_page": {strconv.Itoa(searchResultLimit + 1)}}
	var response struct {
		Total      int  `json:"total_count"`
		Incomplete bool `json:"incomplete_results"`
		Items      []struct {
			Number        int64  `json:"number"`
			Title         string `json:"title"`
			Body          string `json:"body"`
			State         string `json:"state"`
			HTMLURL       string `json:"html_url"`
			RepositoryURL string `json:"repository_url"`
			PullRequest   *struct {
				MergedAt *string `json:"merged_at"`
			} `json:"pull_request"`
			TextMatches []struct {
				Fragment string `json:"fragment"`
			} `json:"text_matches"`
		} `json:"items"`
	}
	_, _, err = c.requestWithBearer(ctx, token, http.MethodGet, "/search/issues?"+params.Encode(), "application/vnd.github.text-match+json", nil, &response)
	if err != nil {
		return nil, false, err
	}
	hits := make([]SearchHit, 0, searchResultLimit)
	partial := response.Incomplete || response.Total > len(response.Items)
	for _, item := range response.Items {
		if item.Number <= 0 || item.Number == exclude || !strings.EqualFold(item.RepositoryURL, c.base+reader.path) {
			continue
		}
		if len(hits) == searchResultLimit {
			partial = true
			break
		}
		hit := SearchHit{Number: item.Number, Kind: "issue", State: item.State, Title: Truncate(item.Title, 256), URL: item.HTMLURL, Excerpt: Truncate(strings.TrimSpace(item.Body), 1200)}
		if item.PullRequest != nil {
			hit.Kind = "pull_request"
			if item.PullRequest.MergedAt != nil {
				hit.State = "merged"
			}
		}
		for _, match := range item.TextMatches {
			if fragment := strings.TrimSpace(match.Fragment); fragment != "" {
				hit.Matches = append(hit.Matches, Truncate(fragment, 400))
			}
			if len(hit.Matches) == 2 {
				break
			}
		}
		hits = append(hits, hit)
	}
	return hits, partial, nil
}

// SearchPullFiles returns bounded implementation evidence for one PR in the
// same repository. It never follows a URL supplied by search or the model.
func (c *Client) SearchPullFiles(ctx context.Context, inst, id int64, repo string, number int64) ([]PullFile, bool, error) {
	if number <= 0 {
		return nil, false, ErrReferenceDenied
	}
	reader, err := c.ReferenceReader(inst, id, repo, false)
	if err != nil {
		return nil, false, err
	}
	ctx = WithReferenceBudget(ctx, 3, 2<<20, 1<<20)
	files, partial, err := reader.PullFiles(ctx, number, searchPullFileLimit)
	if err != nil || len(files) == 0 {
		return files, partial, err
	}
	// Share the patch budget so a large early file doesn't starve later ones.
	limit := min(2500, searchPullPatchBytes/len(files))
	for i := range files {
		file := &files[i]
		partial = partial || file.Patch == "" || len(file.Patch) > limit || len(file.Filename) > 512
		file.Patch = Truncate(file.Patch, limit)
		file.Filename = Truncate(file.Filename, 512)
	}
	return files, partial, nil
}

package worker

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func bindAskRepository(gh *github.Client, d events.GitHubCommandDetected, tools *sandbox.RepositoryTools, findCode bool) {
	browser, bindErr := gh.RepositoryBrowser(d.InstallationID, d.Repository.ID, d.Repository.FullName)
	if findCode {
		tools.FindCode = func(ctx context.Context) ([]byte, string, bool, error) {
			if bindErr != nil {
				return nil, "", false, bindErr
			}
			archive, revision, partial, err := browser.CodeSearchArchive(ctx)
			return archive.Data, revision, partial, err
		}
	}
	tools.Browse = func(ctx context.Context, req sandbox.RepositorySearchRequest) sandbox.RepositorySearchReply {
		if bindErr != nil {
			return browseFailure(bindErr)
		}
		if req.Browse == nil {
			return sandbox.RepositorySearchReply{
				Error:            "Repository browsing is unavailable.",
				BrowseDiagnostic: sandbox.RepositoryBrowseDiagnostic{Reason: "invalid_request"},
			}
		}
		out, err := browser.Lookup(ctx, *req.Browse)
		if err != nil {
			return browseFailure(err)
		}
		return sandbox.RepositorySearchReply{Snapshot: out}
	}
}

// browseFailure classifies errors without copying raw messages or API paths
// into the tool response or trace. Status is present only for a GitHub response.
func browseFailure(err error) sandbox.RepositorySearchReply {
	message, reason := "Repository browsing is unavailable.", "lookup_failed"
	var status int
	var apiErr *github.Error
	switch {
	case errors.Is(err, github.ErrReferenceDenied):
		reason = "repository_denied"
	case errors.Is(err, github.ErrBrowseCommit):
		reason, message = "unknown_commit", "Use a commit returned by this run's history lookup, or omit commit for the default branch."
	case errors.Is(err, github.ErrReferenceBudget):
		reason, message = "request_budget_exhausted", "Repository API request or size limit reached before this lookup completed."
	case errors.Is(err, github.ErrReferenceSize):
		reason, message = "response_too_large", "Repository API request or size limit reached before this lookup completed."
	case errors.Is(err, context.DeadlineExceeded):
		reason, message = "deadline_exceeded", "Repository lookup timed out."
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, github.ErrReferenceFile):
		reason, message = "path_or_revision_unavailable", "Path or revision is unavailable or unsupported (only ordinary text files and directories can be read)."
	case errors.As(err, &apiErr):
		status = apiErr.Status
		switch {
		case strings.HasPrefix(apiErr.Kind, "app_token_"):
			reason = "github_token_error"
		case strings.HasPrefix(apiErr.Kind, "decode "):
			reason = "github_invalid_response"
		case apiErr.Kind == "transport":
			reason = "github_transport_error"
		case status != 0:
			reason = "github_http_error"
		}
		if status == http.StatusForbidden || status == http.StatusNotFound {
			message = "GitHub denied this lookup or could not find the requested data; check the path and the App's Contents: Read grant."
		}
	}
	return sandbox.RepositorySearchReply{
		Error:            message,
		BrowseDiagnostic: sandbox.RepositoryBrowseDiagnostic{Reason: reason, GitHubStatus: status},
	}
}

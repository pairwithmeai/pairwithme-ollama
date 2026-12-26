package worker

import (
	"context"
	"errors"
	"net/http"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func askRepositoryBrowse(gh *github.Client, d events.GitHubCommandDetected) sandbox.RepositorySearch {
	browser, bindErr := gh.RepositoryBrowser(d.InstallationID, d.Repository.ID, d.Repository.FullName)
	return func(ctx context.Context, req sandbox.RepositorySearchRequest) sandbox.RepositorySearchReply {
		if bindErr != nil || req.Browse == nil {
			return sandbox.RepositorySearchReply{Error: "Repository browsing is unavailable."}
		}
		out, err := browser.Lookup(ctx, *req.Browse)
		var apiErr *github.Error
		switch {
		case err == nil:
			return sandbox.RepositorySearchReply{Snapshot: out}
		case errors.Is(err, github.ErrBrowseCommit):
			return sandbox.RepositorySearchReply{Error: "Use a commit returned by this run's history lookup, or omit commit for the default branch."}
		case errors.Is(err, github.ErrReferenceBudget), errors.Is(err, github.ErrReferenceSize):
			return sandbox.RepositorySearchReply{Error: "Repository API request or size limit reached before this lookup completed."}
		case errors.Is(err, context.DeadlineExceeded):
			return sandbox.RepositorySearchReply{Error: "Repository lookup timed out."}
		case errors.Is(err, github.ErrReferenceFile):
			return sandbox.RepositorySearchReply{Error: "Path or revision is unavailable or unsupported (only ordinary text files and directories can be read)."}
		case errors.As(err, &apiErr) && (apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusNotFound):
			return sandbox.RepositorySearchReply{Error: "GitHub denied this lookup or could not find the requested data; check the path and the App's Contents: Read grant."}
		default:
			return sandbox.RepositorySearchReply{Error: "Repository browsing is unavailable."}
		}
	}
}

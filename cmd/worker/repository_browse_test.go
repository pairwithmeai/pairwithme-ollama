package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/github"
)

func TestBrowseFailureDiagnostic(t *testing.T) {
	const private = "private/file.go?token=secret"
	for _, tt := range []struct {
		err    error
		reason string
		status int
	}{
		{github.ErrReferenceDenied, "repository_denied", 0},
		{github.ErrBrowseCommit, "unknown_commit", 0},
		{github.ErrReferenceBudget, "request_budget_exhausted", 0},
		{github.ErrReferenceSize, "response_too_large", 0},
		{github.ErrReferenceFile, "path_or_revision_unavailable", 0},
		{context.DeadlineExceeded, "deadline_exceeded", 0},
		{context.Canceled, "canceled", 0},
		{&github.Error{Kind: "app_token_http", Status: http.StatusUnprocessableEntity}, "github_token_error", http.StatusUnprocessableEntity},
		{&github.Error{Kind: "get " + private, Status: http.StatusForbidden}, "github_http_error", http.StatusForbidden},
		{&github.Error{Kind: "get " + private, Status: http.StatusNotFound}, "github_http_error", http.StatusNotFound},
		{&github.Error{Kind: "decode " + private, Status: http.StatusOK}, "github_invalid_response", http.StatusOK},
		{&github.Error{Kind: "transport"}, "github_transport_error", 0},
		{errors.New(private), "lookup_failed", 0},
	} {
		t.Run(tt.reason+fmt.Sprint(tt.status), func(t *testing.T) {
			reply := browseFailure(fmt.Errorf("%s: %w", private, tt.err))
			diag := reply.BrowseDiagnostic
			if diag.Reason != tt.reason || diag.GitHubStatus != tt.status || reply.Error == "" || strings.Contains(reply.Error, private) {
				t.Fatalf("unexpected diagnostic: %+v", reply)
			}
			body, err := json.Marshal(reply)
			if err != nil || strings.Contains(string(body), private) || strings.Contains(string(body), tt.reason) {
				t.Fatalf("diagnostics escaped onto the tool wire: %s, err=%v", body, err)
			}
		})
	}
}

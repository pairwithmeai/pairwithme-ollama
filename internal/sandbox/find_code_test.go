package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/internal/repository"
)

func TestFindCodeFallbackIsLazyAndSendsArchiveOnce(t *testing.T) {
	var wire bytes.Buffer
	var research bool
	archive := []byte("fake archive")
	sha := strings.Repeat("a", 40)
	sources := 0
	handle := repositorySearchRelay(t.Context(), &wire, RepositoryTools{
		Browse: func(_ context.Context, req RepositorySearchRequest) RepositorySearchReply {
			return RepositorySearchReply{Snapshot: &repository.Snapshot{Revision: sha, Action: req.Browse.Action}}
		},
		FindCode: func(ctx context.Context) ([]byte, string, bool, error) {
			sources++
			if _, ok := ctx.Deadline(); !ok {
				t.Error("source preparation has no deadline")
			}
			return archive, sha, true, nil
		},
	}, &research)

	for _, tc := range []struct {
		req     RepositorySearchRequest
		failure string
		payload bool
	}{
		{req: RepositorySearchRequest{CodeQuery: "skills"}, failure: "lookup"},
		{req: RepositorySearchRequest{Browse: &repository.Request{Action: "history"}}},
		{req: RepositorySearchRequest{CodeQuery: "skills"}, failure: "lookup"},
		{req: RepositorySearchRequest{Browse: &repository.Request{Action: "find", Keyword: "skills"}}},
		{req: RepositorySearchRequest{CodeQuery: "skills", Query: "mixed"}, failure: "terms"},
		{req: RepositorySearchRequest{CodeQuery: "skills"}, payload: true},
		{req: RepositorySearchRequest{CodeQuery: "repositorySkillPaths"}},
		{req: RepositorySearchRequest{CodeQuery: "skills"}},
		{req: RepositorySearchRequest{CodeQuery: "skills"}, failure: "limit"},
	} {
		before := sources
		if err := handle(tc.req); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(&wire)
		line, err := r.ReadBytes('\n')
		var reply RepositorySearchReply
		if err != nil || json.Unmarshal(line, &reply) != nil || !strings.Contains(reply.Error, tc.failure) || (tc.failure == "" && reply.Error != "") {
			t.Fatalf("request %+v: unexpected response %s (%v)", tc.req, line, err)
		}
		body, _ := io.ReadAll(r)
		if tc.payload {
			h := reply.CodeArchive
			if sources != before+1 || h == nil || h.Revision != sha || h.Size != int64(len(body)) || !h.Partial || !bytes.Equal(archive, body) {
				t.Fatalf("unexpected archive frame: %+v; %q", h, body)
			}
		} else if sources != before || reply.CodeArchive != nil || len(body) != 0 {
			t.Fatalf("unexpected archive load for %+v", tc.req)
		}
	}
	if research {
		t.Fatal("code search should not mark the reply as issue/PR research")
	}
}

func TestFindCodeTerms(t *testing.T) {
	for _, q := range []string{"", " \t", "skills .*", "foo/bar", "foo\nbar", "one two three four five", strings.Repeat("a", 121)} {
		if CodeTerms(q) != nil {
			t.Errorf("accepted invalid query %q", q)
		}
	}
	if got := strings.Join(CodeTerms("Skills repositorySkillPaths"), ","); got != "skills,repositoryskillpaths" {
		t.Fatalf("unexpected code terms: %q", got)
	}
}

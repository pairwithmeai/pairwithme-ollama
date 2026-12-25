package github

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSetCommentReaction(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, route, permission string }{
		{"", "issues", "issues"}, {"review", "pulls", "pull_requests"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			const bot = "test-app[bot]"
			path := "/repos/org/repo/" + tc.route + "/comments/17/reactions"
			type row struct {
				ID      int               `json:"id"`
				Content string            `json:"content"`
				User    map[string]string `json:"user"`
			}
			botUser := map[string]string{"login": bot, "type": "Bot"}
			var actions []string
			actorRequests := 0
			rows := []row{
				{1, ReactionEyes, map[string]string{"login": "alice", "type": "User"}},
				{2, ReactionEyes, botUser},
				{3, "heart", botUser},
				{4, ReactionThumbsUp, map[string]string{"login": "another[bot]", "type": "Bot"}},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				switch r.URL.Path {
				case "/app", "/app/installations/7/access_tokens":
					if !strings.HasPrefix(auth, "Bearer ") || strings.Count(auth, ".") != 2 {
						t.Error("App endpoint did not receive a JWT")
					}
					if r.URL.Path == "/app" {
						actorRequests++
						_, _ = io.WriteString(w, `{"slug":"test-app"}`)
						return
					}
					var scope struct {
						IDs         []int64           `json:"repository_ids"`
						Permissions map[string]string `json:"permissions"`
					}
					if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&scope) != nil ||
						!reflect.DeepEqual(scope.IDs, []int64{42}) || !reflect.DeepEqual(scope.Permissions, map[string]string{tc.permission: "write"}) {
						t.Errorf("unexpected token scope: %+v", scope)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "install-token", "expires_at": time.Now().Add(time.Hour)})
					return
				}
				if auth != "Bearer install-token" {
					t.Error("reaction endpoint did not receive the installation token")
				}
				switch {
				case r.URL.Path == path && r.Method == http.MethodGet:
					_ = json.NewEncoder(w).Encode(rows)
				case r.URL.Path == path && r.Method == http.MethodPost:
					var in map[string]string
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						t.Errorf("decode reaction: %v", err)
					}
					id := 5 + len(actions)
					rows = append(rows, row{id, in["content"], botUser})
					actions = append(actions, "add "+in["content"])
					w.WriteHeader(http.StatusCreated)
				case strings.HasPrefix(r.URL.Path, path+"/") && r.Method == http.MethodDelete:
					for i, row := range rows {
						if r.URL.Path == fmt.Sprintf("%s/%d", path, row.ID) {
							rows = append(rows[:i], rows[i+1:]...)
							actions = append(actions, "delete "+row.Content)
							w.WriteHeader(http.StatusNoContent)
							return
						}
					}
					w.WriteHeader(http.StatusNotFound)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			c := &Client{base: srv.URL, http: srv.Client(), apps: &appTokens{
				appID: 1, repositoryID: 42, key: key, now: time.Now, base: srv.URL, http: srv.Client(),
				cache: make(map[int64]cachedInstallationToken), inflight: make(map[int64]chan struct{}),
			}}
			for _, desired := range []string{ReactionEyes, ReactionThumbsUp, ReactionRocket, ReactionRocket} {
				if err := c.SetCommentReaction(t.Context(), 7, "org/repo", tc.kind, 17, desired); err != nil {
					t.Fatal(err)
				}
			}
			if want := []string{"delete eyes", "add +1", "delete +1", "add rocket"}; !reflect.DeepEqual(actions, want) || actorRequests != 1 {
				t.Errorf("actions=%v actor requests=%d", actions, actorRequests)
			}
			if len(rows) != 4 || rows[0].ID != 1 || rows[1].ID != 3 || rows[2].ID != 4 || rows[3].Content != ReactionRocket {
				t.Errorf("unrelated reactions changed or rocket missing: %+v", rows)
			}
		})
	}
}

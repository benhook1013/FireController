package reviewprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Routing a finding replies on and resolves exactly its own open thread; an
// already resolved thread, a missing thread or a closed PR writes nothing.
func TestResolveCommentThreadRepliesAndResolvesOnlyItsOpenThread(t *testing.T) {
	for name, c := range map[string]struct {
		state, resolved string
		comment         int64
		reply           string
		want            bool
		writes          []string
	}{
		"open thread": {"OPEN", "false", 77, "Routed by FireController to #9.", true, []string{"reply", "resolve"}},
		// No reply text resolves without a comment: each CodeRabbit thread
		// reply counts against the hourly CodeRabbit chat allowance.
		"resolve only":   {"OPEN", "false", 77, "", true, []string{"resolve"}},
		"already done":   {"OPEN", "true", 77, "x", false, nil},
		"no such thread": {"OPEN", "false", 78, "x", false, nil},
		"merged pull":    {"MERGED", "false", 77, "x", false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var writes []string
			var reply string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch {
				case r.URL.Path == "/repos/owner/repo/pulls/7/comments/77/replies":
					var in struct{ Body string }
					_ = json.Unmarshal(body, &in)
					reply = in.Body
					writes = append(writes, "reply")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":901}`))
				case r.URL.Path == "/graphql" && strings.Contains(string(body), "resolveReviewThread"):
					if !strings.Contains(string(body), `"thread":"PRRT_77"`) {
						t.Errorf("resolve body %s", body)
					}
					writes = append(writes, "resolve")
					_, _ = w.Write([]byte(`{"data":{"resolveReviewThread":{"thread":{"isResolved":true}}}}`))
				case r.URL.Path == "/graphql":
					_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"state":"` + c.state + `","reviewThreads":{"nodes":[{"id":"PRRT_12","isResolved":false,"comments":{"nodes":[{"databaseId":12}]}},{"id":"PRRT_77","isResolved":` + c.resolved + `,"comments":{"nodes":[{"databaseId":77}]}}],"pageInfo":{"hasNextPage":false,"endCursor":"c1"}}}}}}`))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer s.Close()
			got, err := testGitHub(s, "synthetic-secret").ResolveCommentThread(t.Context(), "owner/repo", 7, c.comment, c.reply)
			if err != nil || got != c.want || strings.Join(writes, ",") != strings.Join(c.writes, ",") {
				t.Fatal(got, err, writes)
			}
			if reply != c.reply && c.want {
				t.Fatal(reply)
			}
		})
	}
}

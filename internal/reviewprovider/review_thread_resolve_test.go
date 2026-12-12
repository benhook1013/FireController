package reviewprovider

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Resolving a finding's conversation resolves exactly its own open thread
// and never posts in it (a CodeRabbit thread reply costs a chat message); an
// already resolved thread, a missing thread or a closed PR writes nothing.
func TestResolveCommentThreadResolvesOnlyItsOpenThreadWithoutReplying(t *testing.T) {
	for name, c := range map[string]struct {
		state, resolved string
		comment         int64
		want            bool
		writes          []string
	}{
		"open thread":    {"OPEN", "false", 77, true, []string{"resolve"}},
		"already done":   {"OPEN", "true", 77, false, nil},
		"no such thread": {"OPEN", "false", 78, false, nil},
		"merged pull":    {"MERGED", "false", 77, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var writes []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch {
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
			got, err := testGitHub(s, "synthetic-secret").ResolveCommentThread(t.Context(), "owner/repo", 7, c.comment)
			if err != nil || got != c.want || strings.Join(writes, ",") != strings.Join(c.writes, ",") {
				t.Fatal(got, err, writes)
			}
		})
	}
}

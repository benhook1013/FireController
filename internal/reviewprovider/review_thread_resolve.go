package reviewprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

const reviewThreadRootsQuery = `query FireControllerReviewThreadRoots($owner: String!, $name: String!, $number: Int!, $after: String) {
 repository(owner: $owner, name: $name) {
  pullRequest(number: $number) {
   state
   reviewThreads(first: 100, after: $after) {
    nodes { id isResolved comments(first: 1) { nodes { databaseId } } }
    pageInfo { hasNextPage endCursor }
   }
  }
 }
}`

const resolveReviewThreadMutation = `mutation FireControllerResolveReviewThread($thread: ID!) {
 resolveReviewThread(input: {threadId: $thread}) { thread { isResolved } }
}`

type reviewThreadRootsResponse struct {
	Data struct {
		Repository struct {
			Pull struct {
				State   string `json:"state"`
				Threads struct {
					Nodes []struct {
						ID       string `json:"id"`
						Resolved bool   `json:"isResolved"`
						Comments struct {
							Nodes []struct {
								DatabaseID int64 `json:"databaseId"`
							} `json:"nodes"`
						} `json:"comments"`
					} `json:"nodes"`
					PageInfo struct {
						Next   bool    `json:"hasNextPage"`
						Cursor *string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"reviewThreads"`
			} `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
	Errors []json.RawMessage `json:"errors"`
}

// ResolveCommentThread resolves the unresolved review thread whose first
// comment is commentID on an open PR, replying first only when reply is not
// empty: every reply in a CodeRabbit thread counts against the account's
// hourly CodeRabbit chat allowance. It reports false, with no
// write, when the PR is not open or no such unresolved thread exists, so a
// repeat call is harmless.
func (g *GitHub) ResolveCommentThread(ctx context.Context, repository string, number, commentID int64, reply string) (bool, error) {
	if ctx == nil || !validRepositorySelector(repository) || !validPullNumber(number) || commentID <= 0 || reply != "" && !validBody(reply) {
		return false, invalidSelector()
	}
	if g == nil || g.httpClient == nil || !validBaseURL(g.baseURL) {
		return false, providerError("provider_unavailable", "The provider adapter is unavailable.", 0, 0, false)
	}
	parts := strings.Split(repository, "/")
	thread := ""
	var cursor *string
	for page := 0; thread == ""; page++ {
		if page >= githubMaxPages {
			return false, invalidResponse(false, http.StatusOK)
		}
		var vars = map[string]any{"owner": parts[0], "name": parts[1], "number": number, "after": cursor}
		var response reviewThreadRootsResponse
		if err := g.graphQL(ctx, reviewThreadRootsQuery, vars, &response); err != nil {
			return false, err
		}
		if response.Data.Repository.Pull.State != "OPEN" {
			return false, nil
		}
		threads := response.Data.Repository.Pull.Threads
		for _, node := range threads.Nodes {
			if len(node.Comments.Nodes) == 1 && node.Comments.Nodes[0].DatabaseID == commentID {
				if node.Resolved {
					return false, nil
				}
				if !validIdentifierText(node.ID, 256) {
					return false, invalidResponse(false, http.StatusOK)
				}
				thread = node.ID
			}
		}
		if thread != "" {
			break
		}
		if !threads.PageInfo.Next || threads.PageInfo.Cursor == nil {
			return false, nil
		}
		cursor = threads.PageInfo.Cursor
	}
	if reply != "" {
		encoded, err := json.Marshal(struct {
			Body string `json:"body"`
		}{reply})
		if err != nil {
			return false, invalidSelector()
		}
		path := "/repos/" + repository + "/pulls/" + strconv.FormatInt(number, 10) + "/comments/" + strconv.FormatInt(commentID, 10) + "/replies"
		var posted struct {
			ID int64 `json:"id"`
		}
		if err := g.requestJSON(ctx, http.MethodPost, path, nil, encoded, http.StatusCreated, &posted); err != nil {
			return false, err
		}
	}
	var resolved struct {
		Data struct {
			Resolve struct {
				Thread struct {
					Resolved bool `json:"isResolved"`
				} `json:"thread"`
			} `json:"resolveReviewThread"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := g.graphQL(ctx, resolveReviewThreadMutation, map[string]any{"thread": thread}, &resolved); err != nil {
		return false, err
	}
	if !resolved.Data.Resolve.Thread.Resolved {
		return false, invalidResponse(true, http.StatusOK)
	}
	return true, nil
}

// graphQL sends one bounded GraphQL request and refuses a response with errors.
func (g *GitHub) graphQL(ctx context.Context, query string, variables map[string]any, dst any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return invalidSelector()
	}
	data, headers, status, err := g.pullReviewPage(ctx, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return statusError(&http.Response{StatusCode: status, Header: headers}, false)
	}
	var errs struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if len(data) > githubMaxAggregate || json.Unmarshal(data, &errs) != nil || len(errs.Errors) != 0 || json.Unmarshal(data, dst) != nil {
		return invalidResponse(false, status)
	}
	return nil
}

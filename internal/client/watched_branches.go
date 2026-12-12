package client

import (
	"context"
	"net/http"
	"strings"
	"unicode"
)

// WatchedBranches is a project's list of branches whose head CI the instance
// health monitor watches. Revision 0 means never set.
type WatchedBranches struct {
	ProjectID string   `json:"project_id"`
	Branches  []string `json:"branches"`
	Revision  int64    `json:"revision"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

type ReplaceWatchedBranchesRequest struct {
	ExpectedRevision int64    `json:"expected_revision"`
	Branches         []string `json:"branches"`
}

// ValidWatchedBranch mirrors the service's plain branch name check.
func ValidWatchedBranch(value string) bool {
	if value == "" || len(value) > 200 || strings.HasPrefix(value, "-") || strings.HasPrefix(value, "refs/") || strings.HasSuffix(value, ".") || strings.Contains(value, "..") || strings.Contains(value, "@{") || value == "@" {
		return false
	}
	if strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune("~^:?*[\\", r)
	}) >= 0 {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// ValidWatchedBranches accepts zero to ten distinct names.
func ValidWatchedBranches(branches []string) bool {
	if len(branches) > 10 {
		return false
	}
	seen := map[string]bool{}
	for _, b := range branches {
		if !ValidWatchedBranch(b) || seen[b] {
			return false
		}
		seen[b] = true
	}
	return true
}

func (c *Client) WatchedBranches(ctx context.Context) (WatchedBranches, error) {
	var result WatchedBranches
	if err := c.get(ctx, c.projectPath("watched-branches"), nil, true, &result); err != nil {
		return WatchedBranches{}, err
	}
	if result.Branches == nil {
		return WatchedBranches{}, invalidResponse()
	}
	return result, nil
}

// ReplaceWatchedBranches sets the project's watched branches under the
// current revision; an empty list watches nothing.
func (c *Client) ReplaceWatchedBranches(ctx context.Context, key string, request ReplaceWatchedBranchesRequest) (WatchedBranches, error) {
	if !validMutationKey(key) || request.ExpectedRevision < 0 || !ValidWatchedBranches(request.Branches) {
		return WatchedBranches{}, mutationValidation()
	}
	if request.Branches == nil {
		request.Branches = []string{}
	}
	var result WatchedBranches
	if err := c.mutate(ctx, http.MethodPut, c.projectPath("watched-branches"), key, request, http.StatusOK, &result); err != nil {
		return WatchedBranches{}, err
	}
	if result.Revision != request.ExpectedRevision+1 || len(result.Branches) != len(request.Branches) {
		return WatchedBranches{}, unknownMutation("invalid_response", "The service returned invalid watched branches; the outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

package reviewprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// MergedParentPull finds the merged same-repository pull whose head was
// baseRef: the parent of a stacked PR that has since merged. It reads one
// bounded page of closed pulls and returns false when none merged.
func (g *GitHub) MergedParentPull(ctx context.Context, repository, baseRef string) (Pull, bool, error) {
	if !validRepositorySelector(repository) || !validRequiredBranch(baseRef) {
		return Pull{}, false, invalidSelector()
	}
	owner := strings.SplitN(repository, "/", 2)[0]
	query := url.Values{"state": {"closed"}, "head": {owner + ":" + baseRef}, "per_page": {"5"}, "page": {"1"}}
	body, headers, status, err := g.requestBytes(ctx, http.MethodGet, "/repos/"+repository+"/pulls", query, nil)
	if err != nil {
		return Pull{}, false, err
	}
	if status != http.StatusOK {
		return Pull{}, false, statusError(&http.Response{StatusCode: status, Header: headers}, false)
	}
	var candidates []struct {
		Number   int64   `json:"number"`
		MergedAt *string `json:"merged_at"`
	}
	if json.Unmarshal(body, &candidates) != nil {
		return Pull{}, false, invalidResponse(false, status)
	}
	for _, candidate := range candidates {
		if candidate.MergedAt == nil || !validPullNumber(candidate.Number) {
			continue
		}
		pull, raw, err := g.pullWithIdentity(ctx, repository, candidate.Number)
		if err != nil {
			return Pull{}, false, err
		}
		if !pull.Merged || pull.HeadRef != baseRef || raw.Head.Repo == nil || raw.Head.Repo.ID != pull.RepositoryID {
			continue
		}
		return pull, true, nil
	}
	return Pull{}, false, nil
}

// RetargetPull sets an open PR's base branch, as after its parent merged.
// It changes PR metadata only: no commit, merge or push.
func (g *GitHub) RetargetPull(ctx context.Context, repository string, number int64, baseRef string) (Pull, error) {
	if !validRepositorySelector(repository) || !validPullNumber(number) || !validRequiredBranch(baseRef) {
		return Pull{}, invalidSelector()
	}
	encoded, err := json.Marshal(struct {
		Base string `json:"base"`
	}{Base: baseRef})
	if err != nil {
		return Pull{}, invalidSelector()
	}
	var raw githubPull
	if err := g.requestJSON(ctx, http.MethodPatch, "/repos/"+repository+"/pulls/"+strconv.FormatInt(number, 10), nil, encoded, http.StatusOK, &raw); err != nil {
		return Pull{}, err
	}
	pull, err := normalizePull(raw, number)
	if err != nil {
		return Pull{}, invalidResponse(true, http.StatusOK)
	}
	return pull, nil
}

// BranchHead reads one branch's current commit.
func (g *GitHub) BranchHead(ctx context.Context, repository, branch string) (string, error) {
	if !validRepositorySelector(repository) || !validRequiredBranch(branch) {
		return "", invalidSelector()
	}
	var raw struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := g.getJSON(ctx, "/repos/"+repository+"/branches/"+url.PathEscape(branch), nil, &raw); err != nil {
		return "", err
	}
	if raw.Name != branch || !validSHA(raw.Commit.SHA) {
		return "", invalidResponse(false, http.StatusOK)
	}
	return raw.Commit.SHA, nil
}

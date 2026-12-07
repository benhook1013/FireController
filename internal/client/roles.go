package client

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
)

// ProjectRole is one named responsibility pointing at one worker. State is
// held, vacant or vacant_holder_retired. See docs/project-roles.md.
type ProjectRole struct {
	Role      string `json:"role"`
	WorkerID  string `json:"worker_id"`
	State     string `json:"state"`
	Revision  int64  `json:"revision"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type ProjectRoles struct {
	ProjectID string        `json:"project_id"`
	Items     []ProjectRole `json:"items"`
}

type SetProjectRoleRequest struct {
	ExpectedRevision int64  `json:"expected_revision"`
	WorkerID         string `json:"worker_id"`
}

type ProjectRoleChange struct {
	Revision    int64  `json:"revision"`
	WorkerID    string `json:"worker_id"`
	ActorID     string `json:"actor_id"`
	ActorWorker string `json:"actor_worker_id"`
	CreatedAt   string `json:"created_at"`
}

type ProjectRoleHistory struct {
	Role    string              `json:"role"`
	Items   []ProjectRoleChange `json:"items"`
	Cursor  string              `json:"cursor"`
	HasMore bool                `json:"has_more"`
}

var roleNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ValidRoleName is the local role-name check.
func ValidRoleName(name string) bool { return roleNamePattern.MatchString(name) }

func validRole(r ProjectRole) bool {
	switch r.State {
	case "vacant":
		return r.WorkerID == "" && r.Revision >= 0
	case "held", "vacant_holder_retired":
		return validID(r.WorkerID) && r.Revision > 0
	}
	return false
}

func (c *Client) ProjectRoles(ctx context.Context) (ProjectRoles, error) {
	var value ProjectRoles
	if err := c.request(ctx, http.MethodGet, c.projectPath("roles"), nil, true, "", nil, http.StatusOK, false, &value); err != nil {
		return ProjectRoles{}, err
	}
	if value.ProjectID != c.identity.ProjectID || len(value.Items) > 64 {
		return ProjectRoles{}, invalidResponse()
	}
	for _, role := range value.Items {
		if !ValidRoleName(role.Role) || !validRole(role) {
			return ProjectRoles{}, invalidResponse()
		}
	}
	return value, nil
}

func (c *Client) SetProjectRole(ctx context.Context, key, role string, request SetProjectRoleRequest) (ProjectRole, error) {
	if !validMutationKey(key) || !ValidRoleName(role) || request.ExpectedRevision < 0 || request.WorkerID != "" && !validID(request.WorkerID) {
		return ProjectRole{}, mutationValidation()
	}
	var value ProjectRole
	if err := c.mutate(ctx, http.MethodPut, c.projectPath("roles", role), key, request, http.StatusOK, &value); err != nil {
		return ProjectRole{}, err
	}
	if value.Role != role || !validRole(value) || value.WorkerID != request.WorkerID || value.Revision != request.ExpectedRevision && value.Revision != request.ExpectedRevision+1 {
		return ProjectRole{}, unknownMutation("invalid_response", "The service returned an invalid role receipt; its outcome is unknown.", http.StatusOK)
	}
	return value, nil
}

func (c *Client) ProjectRoleHistory(ctx context.Context, role string, options PageOptions) (ProjectRoleHistory, error) {
	if !ValidRoleName(role) {
		return ProjectRoleHistory{}, mutationValidation()
	}
	query, err := pageQuery(options)
	if err != nil {
		return ProjectRoleHistory{}, err
	}
	if query == nil {
		query = url.Values{}
	}
	var value ProjectRoleHistory
	if err := c.request(ctx, http.MethodGet, c.projectPath("roles", role, "history"), query, true, "", nil, http.StatusOK, false, &value); err != nil {
		return ProjectRoleHistory{}, err
	}
	if value.Role != role {
		return ProjectRoleHistory{}, invalidResponse()
	}
	if value.Cursor != "" {
		if _, err := strconv.ParseInt(value.Cursor, 10, 64); err != nil {
			return ProjectRoleHistory{}, invalidResponse()
		}
	}
	return value, nil
}

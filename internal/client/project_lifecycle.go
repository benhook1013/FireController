package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Manager-run project lifecycle. See docs/project-lifecycle.md.

var (
	repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	handlePattern     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

type CreateProjectRequest struct {
	Name       string `json:"name"`
	Repository string `json:"repository"`
	Handle     string `json:"handle,omitempty"`
	WorkerName string `json:"worker_name,omitempty"`
	// WatchedBranches are the branches whose head CI the instance health
	// monitor watches, typically main and develop. Optional; none by default.
	WatchedBranches []string `json:"watched_branches,omitempty"`
}

type ProjectCreateReceipt struct {
	ID                  string `json:"id"`
	Handle              string `json:"handle"`
	Revision            int64  `json:"revision"`
	Outcome             string `json:"outcome"`
	ManagerCredentialID string `json:"manager_credential_id,omitempty"`
	WorkerID            string `json:"worker_id,omitempty"`
}

type ProjectSummary struct {
	ID           string `json:"id"`
	Handle       string `json:"handle"`
	Name         string `json:"name"`
	RepositoryID int64  `json:"github_repository_id"`
	Repository   string `json:"repository"`
	ArchivedAt   string `json:"archived_at,omitempty"`
}

type ProjectList struct {
	Items   []ProjectSummary `json:"items"`
	Cursor  string           `json:"cursor,omitempty"`
	HasMore bool             `json:"has_more"`
}

// ProjectRepositoryReceipt records a project following its repository's
// transfer or rename on GitHub.
type ProjectRepositoryReceipt struct {
	ID                 string `json:"id"`
	Outcome            string `json:"outcome"`
	Repository         string `json:"repository"`
	PreviousRepository string `json:"previous_repository"`
}

type ProjectArchiveReceipt struct {
	ID         string `json:"id"`
	Outcome    string `json:"outcome"`
	Archived   bool   `json:"archived"`
	ArchivedAt string `json:"archived_at,omitempty"`
}

type ProjectDeleteReceipt struct {
	ID          string `json:"id"`
	Handle      string `json:"handle"`
	Outcome     string `json:"outcome"`
	RowsRemoved int64  `json:"rows_removed"`
	Snapshot    string `json:"snapshot"`
}

type ProjectCredential struct {
	ID            string   `json:"id"`
	Label         string   `json:"label,omitempty"`
	Kind          string   `json:"kind"`
	Permissions   []string `json:"permissions"`
	WorkerIDs     []string `json:"worker_ids,omitempty"`
	OAuthClient   string   `json:"oauth_client,omitempty"`
	Yours         bool     `json:"yours,omitempty"`
	OtherProjects []string `json:"other_projects,omitempty"`
}

type ProjectCredentialList struct {
	Items []ProjectCredential `json:"items"`
}

type AddProjectCredentialRequest struct {
	Permissions []string `json:"permissions"`
	WorkerIDs   []string `json:"worker_ids,omitempty"`
}

type AddProjectCredentialReceipt struct {
	ID          string   `json:"id"`
	ProjectID   string   `json:"project_id"`
	Outcome     string   `json:"outcome"`
	Permissions []string `json:"permissions"`
	WorkerIDs   []string `json:"worker_ids,omitempty"`
}

type SimpleReceipt struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision,omitempty"`
	Outcome  string `json:"outcome"`
}

// ForProject addresses another project with the same credential and no
// acting worker, for a manager's setup calls in a project it just created or
// also manages. The service still checks that the credential may act there.
func (c *Client) ForProject(project string) (*Client, error) {
	if !validID(project) {
		return nil, validation()
	}
	copy := *c
	copy.identity.ProjectID = project
	copy.identity.WorkerID = ""
	return &copy, nil
}

func ValidateCreateProject(r CreateProjectRequest) error {
	if !ownerText(r.Name, 200, false) || !repositoryPattern.MatchString(r.Repository) || r.Handle != "" && !handlePattern.MatchString(r.Handle) || r.WorkerName != "" && !ownerText(r.WorkerName, 200, false) || !ValidWatchedBranches(r.WatchedBranches) {
		return validation()
	}
	return nil
}

func (c *Client) CreateProject(ctx context.Context, key string, r CreateProjectRequest) (ProjectCreateReceipt, error) {
	var v ProjectCreateReceipt
	if !validMutationKey(key) || ValidateCreateProject(r) != nil {
		return v, mutationValidation()
	}
	if err := c.mutateUnscoped(ctx, http.MethodPost, []string{"api", "v1", "projects"}, key, r, &v); err != nil {
		return v, err
	}
	if !validID(v.ID) || v.Handle == "" || v.Outcome != "created" || (r.WorkerName != "") != (v.WorkerID != "") {
		return ProjectCreateReceipt{}, unknownMutation("invalid_response", "The project receipt was invalid; retain the request and key.", 200)
	}
	return v, nil
}

func (c *Client) ListProjects(ctx context.Context, includeArchived bool, options PageOptions) (ProjectList, error) {
	query, err := pageQuery(options)
	if err != nil {
		return ProjectList{}, err
	}
	if includeArchived {
		query.Set("include_archived", "true")
	}
	var v ProjectList
	if err := c.get(ctx, []string{"api", "v1", "projects"}, query, false, &v); err != nil {
		return ProjectList{}, err
	}
	for _, p := range v.Items {
		if !validID(p.ID) || p.Handle == "" {
			return ProjectList{}, invalidResponse()
		}
	}
	return v, nil
}

func (c *Client) setArchived(ctx context.Context, key string, archive bool) (ProjectArchiveReceipt, error) {
	var v ProjectArchiveReceipt
	if !validMutationKey(key) {
		return v, mutationValidation()
	}
	action := "restore"
	if archive {
		action = "archive"
	}
	if err := c.mutate(ctx, http.MethodPost, c.projectPath(action), key, struct{}{}, http.StatusOK, &v); err != nil {
		return v, err
	}
	if v.ID != c.identity.ProjectID || v.Archived != archive {
		return ProjectArchiveReceipt{}, unknownMutation("invalid_response", "The archive receipt was invalid; retain the key.", 200)
	}
	return v, nil
}

// FollowProjectRepository records the repository's new OWNER/NAME after a
// GitHub transfer or rename; the server checks it is the same repository ID.
func (c *Client) FollowProjectRepository(ctx context.Context, key, repository string) (ProjectRepositoryReceipt, error) {
	var v ProjectRepositoryReceipt
	if !validMutationKey(key) || !repositoryPattern.MatchString(repository) {
		return v, mutationValidation()
	}
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("repository"), key, map[string]string{"repository": repository}, http.StatusOK, &v); err != nil {
		return v, err
	}
	if v.ID != c.identity.ProjectID || !repositoryPattern.MatchString(v.Repository) || v.Outcome != "updated" && v.Outcome != "unchanged" {
		return ProjectRepositoryReceipt{}, unknownMutation("invalid_response", "The repository receipt was invalid; retain the key.", 200)
	}
	return v, nil
}

func (c *Client) ArchiveProject(ctx context.Context, key string) (ProjectArchiveReceipt, error) {
	return c.setArchived(ctx, key, true)
}

func (c *Client) RestoreProject(ctx context.Context, key string) (ProjectArchiveReceipt, error) {
	return c.setArchived(ctx, key, false)
}

func (c *Client) DeleteProject(ctx context.Context, key, confirmHandle string) (ProjectDeleteReceipt, error) {
	var v ProjectDeleteReceipt
	if !validMutationKey(key) || !handlePattern.MatchString(confirmHandle) {
		return v, mutationValidation()
	}
	body := struct {
		ConfirmHandle string `json:"confirm_handle"`
	}{confirmHandle}
	encoded, err := json.Marshal(body)
	if err != nil {
		return v, mutationValidation()
	}
	// Deletion snapshots the whole database first, so it may take minutes.
	if err := c.requestWithTimeout(ctx, http.MethodDelete, c.projectPath(), nil, true, key, encoded, http.StatusOK, true, &v, maxResponseBytes, decodeResponse, nil, 10*time.Minute); err != nil {
		return v, err
	}
	if v.ID != c.identity.ProjectID || v.Outcome != "deleted" || !strings.HasPrefix(v.Snapshot, "project-deletions/") {
		return ProjectDeleteReceipt{}, unknownMutation("invalid_response", "The deletion receipt was invalid; retain the key and check the project list.", 200)
	}
	return v, nil
}

func (c *Client) ProjectCredentials(ctx context.Context) (ProjectCredentialList, error) {
	var v ProjectCredentialList
	if err := c.get(ctx, c.projectPath("credentials"), nil, true, &v); err != nil {
		return ProjectCredentialList{}, err
	}
	for _, item := range v.Items {
		if !validID(item.ID) || item.Kind != "personal" && item.Kind != "connector" {
			return ProjectCredentialList{}, invalidResponse()
		}
	}
	return v, nil
}

func ValidateAddProjectCredential(id string, r AddProjectCredentialRequest) error {
	if !validID(id) || len(normalizedPermissions(r.Permissions)) == 0 || len(r.WorkerIDs) > 16 {
		return validation()
	}
	for _, w := range r.WorkerIDs {
		if w != "*" && !validID(w) {
			return validation()
		}
	}
	return nil
}

func (c *Client) AddProjectCredential(ctx context.Context, key, id string, r AddProjectCredentialRequest) (AddProjectCredentialReceipt, error) {
	var v AddProjectCredentialReceipt
	if !validMutationKey(key) || ValidateAddProjectCredential(id, r) != nil {
		return v, mutationValidation()
	}
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("credentials", id), key, r, http.StatusOK, &v); err != nil {
		return v, err
	}
	if v.ID != id || v.ProjectID != c.identity.ProjectID || v.Outcome != "added" {
		return AddProjectCredentialReceipt{}, unknownMutation("invalid_response", "The credential receipt was invalid; retain the credential ID, permissions and key.", 200)
	}
	return v, nil
}

func (c *Client) RestoreWorker(ctx context.Context, key, worker string) (SimpleReceipt, error) {
	var v SimpleReceipt
	if !validMutationKey(key) || !validID(worker) {
		return v, mutationValidation()
	}
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("workers", worker, "restore"), key, struct{}{}, http.StatusOK, &v); err != nil {
		return v, err
	}
	if v.ID != worker || v.Outcome != "restored" && v.Outcome != "unchanged" {
		return SimpleReceipt{}, unknownMutation("invalid_response", "The worker restore receipt was invalid; retain the worker ID and key.", 200)
	}
	return v, nil
}

func (c *Client) ClearWakeLocation(ctx context.Context, key string, selectedWorker ...string) (SimpleReceipt, error) {
	worker, err := c.selectedWorker(selectedWorker)
	if err != nil {
		return SimpleReceipt{}, err
	}
	var v SimpleReceipt
	if !validMutationKey(key) {
		return v, mutationValidation()
	}
	if err := c.mutate(ctx, http.MethodDelete, c.wakeLocationPath(worker), key, struct{}{}, http.StatusOK, &v); err != nil {
		return v, err
	}
	if v.ID != worker || v.Outcome != "cleared" && v.Outcome != "unchanged" {
		return SimpleReceipt{}, unknownMutation("invalid_response", "The wake clear receipt was invalid; retain the key.", 200)
	}
	return v, nil
}

func (c *Client) mutateUnscoped(ctx context.Context, method string, segments []string, key string, request any, receipt any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return mutationValidation()
	}
	return c.request(ctx, method, segments, url.Values(nil), false, key, body, http.StatusOK, true, receipt)
}

type CredentialLabelReceipt struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Label   string `json:"label,omitempty"`
}

// ValidateCredentialLabel accepts 1-80 characters without surrounding spaces,
// or an empty label to clear it.
func ValidateCredentialLabel(id, label string) error {
	if !validID(id) || label != "" && !ownerText(label, 80, false) {
		return validation()
	}
	return nil
}

func (c *Client) LabelProjectCredential(ctx context.Context, key, id, label string) (CredentialLabelReceipt, error) {
	var v CredentialLabelReceipt
	if !validMutationKey(key) || ValidateCredentialLabel(id, label) != nil {
		return v, mutationValidation()
	}
	body := struct {
		Label string `json:"label"`
	}{label}
	if err := c.mutate(ctx, http.MethodPut, c.projectPath("credentials", id, "label"), key, body, http.StatusOK, &v); err != nil {
		return v, err
	}
	if v.ID != id || v.Outcome != "labeled" && v.Outcome != "cleared" {
		return CredentialLabelReceipt{}, unknownMutation("invalid_response", "The label receipt was invalid; retain the credential ID, label and key.", 200)
	}
	return v, nil
}

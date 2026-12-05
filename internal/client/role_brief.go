package client

import (
	"context"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxRoleBriefBytes mirrors the service bound.
const MaxRoleBriefBytes = 8 << 10

// RoleBrief is a worker's standing "who I am and how I work" text.
// Revision 0 means none has been written yet.
type RoleBrief struct {
	WorkerID  string `json:"worker_id"`
	Revision  int64  `json:"revision"`
	Body      string `json:"body"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type ReplaceRoleBriefRequest struct {
	ExpectedRevision int64  `json:"expected_revision"`
	Body             string `json:"body"`
}

func validRoleBrief(body string) bool {
	return len(body) <= MaxRoleBriefBytes && utf8.ValidString(body) && strings.IndexFunc(body, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) < 0
}

// ValidateRoleBriefRequest is local only.
func ValidateRoleBriefRequest(request ReplaceRoleBriefRequest) error {
	if request.ExpectedRevision < 0 || !validRoleBrief(request.Body) {
		return mutationValidation()
	}
	return nil
}

func (c *Client) roleBriefPath(worker string) []string {
	return c.projectPath("workers", worker, "role-brief")
}

func (c *Client) RoleBrief(ctx context.Context, selectedWorker ...string) (RoleBrief, error) {
	worker, err := c.selectedWorker(selectedWorker)
	if err != nil {
		return RoleBrief{}, err
	}
	var value RoleBrief
	// An 8 KiB body may expand sixfold in canonical escaped JSON.
	if err := c.requestBounded(ctx, http.MethodGet, c.roleBriefPath(worker), nil, true, "", nil, http.StatusOK, false, &value, 64<<10, decodeResponse); err != nil {
		return RoleBrief{}, err
	}
	if value.WorkerID != worker || value.Revision < 0 || !validRoleBrief(value.Body) {
		return RoleBrief{}, invalidResponse()
	}
	return value, nil
}

func (c *Client) ReplaceRoleBrief(ctx context.Context, key string, request ReplaceRoleBriefRequest, selectedWorker ...string) (WorkerPauseReceipt, error) {
	worker, err := c.selectedWorker(selectedWorker)
	if err != nil {
		return WorkerPauseReceipt{}, err
	}
	if !validMutationKey(key) {
		return WorkerPauseReceipt{}, mutationValidation()
	}
	if err := ValidateRoleBriefRequest(request); err != nil {
		return WorkerPauseReceipt{}, err
	}
	var value WorkerPauseReceipt
	if err := c.mutate(ctx, http.MethodPut, c.roleBriefPath(worker), key, request, http.StatusOK, &value); err != nil {
		return WorkerPauseReceipt{}, err
	}
	if value.ID != worker || !(value.Outcome == "updated" && value.Revision == request.ExpectedRevision+1 || value.Outcome == "unchanged" && value.Revision == request.ExpectedRevision) {
		return WorkerPauseReceipt{}, unknownMutation("invalid_response", "The service returned an invalid role-brief receipt; its outcome is unknown.", http.StatusOK)
	}
	return value, nil
}

// DoctorRoleBrief returns the bound worker's role brief for doctor, or nil
// when it cannot be read (an older service, for example).
func (c *Client) DoctorRoleBrief(ctx context.Context) *RoleBrief {
	brief, err := c.RoleBrief(ctx)
	if err != nil {
		return nil
	}
	return &brief
}

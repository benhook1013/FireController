package client

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"
)

func validMutationKey(key string) bool {
	if key == "" || len(key) > 128 || strings.TrimSpace(key) != key {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// ValidMutationKey checks the canonical explicit-key rules before transport I/O.
func ValidMutationKey(key string) bool { return validMutationKey(key) }

// ValidStatus admits the current job states without normalization or defaults.
func ValidStatus(status string) bool { return validStatus(status) }

func mutationValidation() error {
	return fail("validation_failed", "The mutation requires valid bounded fields and an explicit idempotency key.", "Correct the request and provide one printable ASCII key of at most 128 bytes.", 400)
}

func (c *Client) mutate(ctx context.Context, method string, segments []string, key string, request any, status int, receipt any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return mutationValidation()
	}
	return c.request(ctx, method, segments, nil, true, key, body, status, true, receipt)
}

func (c *Client) CreateJob(ctx context.Context, key string, request CreateJobRequest) (JobReceipt, error) {
	if !validMutationKey(key) {
		return JobReceipt{}, mutationValidation()
	}
	request.Title = strings.TrimSpace(request.Title)
	request.WorkerID = strings.TrimSpace(request.WorkerID)
	if request.Status == "" {
		request.Status = "active"
	}
	if !utf8.ValidString(request.Title) || !utf8.ValidString(request.Brief) || request.Title == "" || len(request.Title) > 240 || len(request.Brief) > 32<<10 || request.WorkerID != "" && !validID(request.WorkerID) || !validStatus(request.Status) {
		return JobReceipt{}, mutationValidation()
	}
	var result JobReceipt
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("jobs"), key, request, http.StatusCreated, &result); err != nil {
		return JobReceipt{}, err
	}
	if !validID(result.ID) || result.Revision != 1 || result.Outcome != "created" {
		return JobReceipt{}, unknownMutation("invalid_response", "The service returned an invalid job receipt; its outcome is unknown.", http.StatusCreated)
	}
	return result, nil
}

func (c *Client) UpdateJob(ctx context.Context, key, id string, request UpdateJobRequest) (JobReceipt, error) {
	if !validMutationKey(key) || !validID(id) {
		return JobReceipt{}, mutationValidation()
	}
	var err error
	request, err = normalizeJobPatch(request)
	if err != nil {
		return JobReceipt{}, err
	}
	var result JobReceipt
	if err = c.mutate(ctx, http.MethodPatch, c.projectPath("jobs", id), key, request, http.StatusOK, &result); err != nil {
		return JobReceipt{}, err
	}
	if result.ID != id || !(result.Outcome == "updated" && result.Revision == request.ExpectedRevision+1 || result.Outcome == "unchanged" && result.Revision == request.ExpectedRevision) {
		return JobReceipt{}, unknownMutation("invalid_response", "The service returned an invalid job receipt; its outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

func (c *Client) SendMessage(ctx context.Context, key string, request SendMessageRequest) (MessageReceipt, error) {
	if !validMutationKey(key) || !validID(request.RecipientWorkerID) || request.ReplyToMessageID != "" && !validID(request.ReplyToMessageID) || !utf8.ValidString(request.Body) || strings.TrimSpace(request.Body) == "" || len(request.Body) > 16<<10 {
		return MessageReceipt{}, mutationValidation()
	}
	var result MessageReceipt
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("messages"), key, request, http.StatusCreated, &result); err != nil {
		return MessageReceipt{}, err
	}
	if !validID(result.ID) || !validID(result.ConversationID) || result.Outcome != "sent" {
		return MessageReceipt{}, unknownMutation("invalid_response", "The service returned an invalid message receipt; its outcome is unknown.", http.StatusCreated)
	}
	return result, nil
}

func (c *Client) MarkSeen(ctx context.Context, key, id string) (MessageReceipt, error) {
	return c.transition(ctx, key, id, "seen")
}

func (c *Client) Acknowledge(ctx context.Context, key, id string, selectedWorker ...string) (MessageReceipt, error) {
	if _, err := c.selectedWorker(selectedWorker); err != nil {
		return MessageReceipt{}, err
	}
	return c.transition(ctx, key, id, "ack", selectedWorker...)
}

func (c *Client) transition(ctx context.Context, key, id, action string, selectedWorker ...string) (MessageReceipt, error) {
	if !validMutationKey(key) || !validID(id) {
		return MessageReceipt{}, mutationValidation()
	}
	var result MessageReceipt
	path := c.projectPath("messages", id, action)
	var input struct {
		WorkerID string `json:"worker_id,omitempty"`
	}
	if len(selectedWorker) == 1 {
		input.WorkerID = selectedWorker[0]
	}
	if err := c.mutate(ctx, http.MethodPost, path, key, input, http.StatusOK, &result); err != nil {
		return MessageReceipt{}, err
	}
	want := action
	if action == "ack" {
		want = "acknowledged"
	}
	if result.ID != id || !validID(result.ConversationID) || result.Outcome != want && result.Outcome != "unchanged" {
		return MessageReceipt{}, unknownMutation("invalid_response", "The service returned an invalid message receipt; its outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

// MessageBatchReceipt reports one batch seen/acknowledge change.
type MessageBatchReceipt struct {
	Changed   int      `json:"changed"`
	Unchanged int      `json:"unchanged"`
	IDs       []string `json:"ids"`
	More      bool     `json:"more"`
	Outcome   string   `json:"outcome"`
}

// MaxMessageBatch mirrors the service bound on one batch.
const MaxMessageBatch = 500

// MarkMessages marks many of the bound worker's own messages seen, or with
// ack acknowledged: the listed IDs, or every pending message through
// throughID in delivery order. More means repeat with a new key.
func (c *Client) MarkMessages(ctx context.Context, key string, ack bool, ids []string, throughID string) (MessageBatchReceipt, error) {
	if !validMutationKey(key) || (len(ids) == 0) == (throughID == "") || len(ids) > MaxMessageBatch || throughID != "" && !validID(throughID) {
		return MessageBatchReceipt{}, mutationValidation()
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !validID(id) || seen[id] {
			return MessageBatchReceipt{}, mutationValidation()
		}
		seen[id] = true
	}
	action := "seen"
	if ack {
		action = "ack"
	}
	input := struct {
		MessageIDs       []string `json:"message_ids,omitempty"`
		ThroughMessageID string   `json:"through_message_id,omitempty"`
	}{ids, throughID}
	var result MessageBatchReceipt
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("messages", action), key, input, http.StatusOK, &result); err != nil {
		return MessageBatchReceipt{}, err
	}
	want := "seen"
	if ack {
		want = "acknowledged"
	}
	if result.Outcome != want || result.Changed < 0 || result.Unchanged < 0 || len(result.IDs) != result.Changed {
		return MessageBatchReceipt{}, unknownMutation("invalid_response", "The service returned an invalid batch receipt; its outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

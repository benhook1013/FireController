package client

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (c *Client) projectPath(parts ...string) []string {
	return append([]string{"api", "v1", "projects", c.identity.ProjectID}, parts...)
}
func pageQuery(options PageOptions) (url.Values, error) {
	if options.Limit < 0 || options.Limit > 100 || len(options.Cursor) > 4096 || !utf8.ValidString(options.Cursor) {
		return nil, validation()
	}
	q := make(url.Values)
	if options.Limit > 0 {
		q.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.Cursor != "" {
		q.Set("cursor", options.Cursor)
	}
	return q, nil
}

func validPage[T any](page Page[T], options PageOptions) bool {
	limit := options.Limit
	if limit == 0 {
		limit = 100
	}
	return page.Items != nil && len(page.Items) <= limit && len(page.Cursor) <= 4096 && (!page.HasMore || len(page.Items) > 0 && page.Cursor != "") && (page.HasMore || page.Cursor == "")
}
func validStatus(value string) bool {
	return value == "active" || value == "parked" || value == "blocked" || value == "completed"
}

func (c *Client) Worker(ctx context.Context) (Worker, error) {
	var value Worker
	err := c.get(ctx, c.projectPath("workers", c.identity.WorkerID), nil, true, &value)
	if err == nil && (value.ID != c.identity.WorkerID || value.ProjectID != c.identity.ProjectID || !cleanText(value.Name, 200)) {
		err = invalidResponse()
	}
	if err != nil {
		return Worker{}, err
	}
	return value, nil
}
func (c *Client) Workers(ctx context.Context, options PageOptions) (Page[Worker], error) {
	return c.WorkersWithRetired(ctx, options, false)
}
func (c *Client) WorkersWithRetired(ctx context.Context, options PageOptions, includeRetired bool) (Page[Worker], error) {
	q, err := pageQuery(options)
	if err != nil {
		return Page[Worker]{}, err
	}
	if includeRetired {
		q.Set("include_retired", "true")
	}
	var value Page[Worker]
	if err = c.get(ctx, c.projectPath("workers"), q, true, &value); err != nil {
		return Page[Worker]{}, err
	}
	if !validPage(value, options) {
		return Page[Worker]{}, invalidResponse()
	}
	for _, item := range value.Items {
		if !validID(item.ID) || item.ProjectID != c.identity.ProjectID || !cleanText(item.Name, 200) || (!includeRetired && item.Retired) {
			return Page[Worker]{}, invalidResponse()
		}
	}
	return value, nil
}
func (c *Client) Jobs(ctx context.Context, options PageOptions, filter JobFilter) (Page[JobSummary], error) {
	q, err := pageQuery(options)
	validWorkerFilter := validID(filter.WorkerID)
	if filter.Status == "open" {
		validWorkerFilter = validJobOwner(filter.WorkerID)
	}
	if err != nil || filter.WorkerID != "" && !validWorkerFilter || filter.Status != "" && filter.Status != "open" && !validStatus(filter.Status) {
		return Page[JobSummary]{}, validation()
	}
	if filter.WorkerID != "" {
		q.Set("worker_id", filter.WorkerID)
	}
	if filter.Status != "" {
		q.Set("status", filter.Status)
	}
	var value Page[JobSummary]
	if err = c.get(ctx, c.projectPath("jobs"), q, true, &value); err != nil {
		return Page[JobSummary]{}, err
	}
	if !validPage(value, options) {
		return Page[JobSummary]{}, invalidResponse()
	}
	for _, item := range value.Items {
		matchesStatus := filter.Status == "" || filter.Status == item.Status
		if filter.Status == "open" {
			matchesStatus = item.Status == "active" || item.Status == "blocked" || item.Status == "parked"
		}
		if !validJobSummaryProgress(item) || !validID(item.ID) || !cleanText(item.Title, 240) || !validJobOwner(item.WorkerID) || !validStatus(item.Status) || item.Revision < 1 || filter.WorkerID != "" && item.WorkerID != filter.WorkerID || !matchesStatus {
			return Page[JobSummary]{}, invalidResponse()
		}
	}
	return value, nil
}
func (c *Client) Job(ctx context.Context, id string) (Job, error) {
	if !validID(id) {
		return Job{}, validation()
	}
	var value Job
	err := c.get(ctx, c.projectPath("jobs", id), nil, true, &value)
	if err == nil && (value.ID != id || !c.validJob(value) || !c.validJobReadSections(value)) {
		err = invalidResponse()
	}
	if err != nil {
		return Job{}, err
	}
	return value, nil
}
func (c *Client) validJob(value Job) bool {
	return validID(value.ID) && value.ProjectID == c.identity.ProjectID && cleanText(value.Title, 240) && len(value.Brief) <= 32<<10 && validJobOwner(value.WorkerID) && validStatus(value.Status) && value.Revision >= 1 && cleanText(value.CreatedAt, 64) && cleanText(value.UpdatedAt, 64) && (value.Progress == nil || validJobProgress(*value.Progress))
}

// An opaque owner is response data or an exact open-list filter, not a route ID. Match
// the server's bound on the original assignment recipient envelope.
func validJobOwner(value string) bool {
	if value == "" || validID(value) {
		return true
	}
	const maxAssignmentEventBytes = 4096
	if len(value) > maxAssignmentEventBytes || !utf8.ValidString(value) {
		return false
	}
	data, err := json.Marshal(struct {
		RecipientWorkerID string `json:"recipient_worker_id"`
	}{RecipientWorkerID: value})
	return err == nil && len(data) <= maxAssignmentEventBytes
}

// Older servers return only the base Job. An enriched current read must
// contain all sections, while history may carry progress alone.
func (c *Client) validJobReadSections(value Job) bool {
	if value.Progress == nil && value.Checklist == nil && value.Notes == nil && value.BlockedBy == nil {
		return true
	}
	if value.Progress == nil || value.Checklist == nil || value.Notes == nil || value.BlockedBy == nil {
		return false
	}
	cl := value.Checklist
	if cl.Revision < 0 || cl.Total < 0 || cl.Total > 100 || cl.Completed < 0 || cl.Completed > cl.Total ||
		len(cl.Remaining) != cl.Total-cl.Completed || cl.Revision == 0 && cl.Total != 0 || !validChecklistItems(cl.Remaining) {
		return false
	}
	for _, item := range cl.Remaining {
		if item.Done {
			return false
		}
	}

	blockers := *value.BlockedBy
	if blockers == nil || len(blockers) > 20 {
		return false
	}
	seen := make(map[string]bool, len(blockers))
	for _, id := range blockers {
		if !validID(id) || id == value.ID || seen[id] {
			return false
		}
		seen[id] = true
	}

	if !validPage(*value.Notes, PageOptions{Limit: 5}) || value.Notes.Cursor != "" && !validOpaqueCursor(value.Notes.Cursor) {
		return false
	}
	seen = make(map[string]bool, len(value.Notes.Items))
	for i, note := range value.Notes.Items {
		if !c.validNoteSummary(note) || note.JobID != value.ID || note.Status != "pending" || seen[note.ID] ||
			i > 0 && !notePrecedes(value.Notes.Items[i-1], note) {
			return false
		}
		seen[note.ID] = true
	}
	return true
}

func validJobProgress(value JobProgress) bool {
	if !checkpointText(value.Summary, 8<<10, false) || !checkpointText(value.Next, 8<<10, false) ||
		!checkpointText(value.Blocker, 4<<10, false) || value.Evidence == nil || len(value.Evidence) > 10 {
		return false
	}
	size := len(value.Summary) + len(value.Next) + len(value.Blocker)
	for _, ref := range value.Evidence {
		if !checkpointText(ref, 1024, true) {
			return false
		}
		size += len(ref)
	}
	return size <= 16<<10
}

func validJobSummaryProgress(value JobSummary) bool {
	if value.ProgressSummary == nil && value.Blocker == nil && value.ProgressTruncated == nil && value.BlockerTruncated == nil {
		return true
	}
	if value.ProgressSummary == nil || value.Blocker == nil || value.ProgressTruncated == nil || value.BlockerTruncated == nil {
		return false
	}
	validPreview := func(value string, truncated bool) bool {
		return checkpointText(value, 240, false) && (!truncated || len(value) >= 237)
	}
	return validPreview(*value.ProgressSummary, *value.ProgressTruncated) && validPreview(*value.Blocker, *value.BlockerTruncated)
}

func (c *Client) JobHistory(ctx context.Context, id string, options PageOptions) (Page[JobHistoryEntry], error) {
	q, err := pageQuery(options)
	if err != nil || !validID(id) {
		return Page[JobHistoryEntry]{}, validation()
	}
	var value Page[JobHistoryEntry]
	if err = c.get(ctx, c.projectPath("jobs", id, "history"), q, true, &value); err != nil {
		return Page[JobHistoryEntry]{}, err
	}
	if !validPage(value, options) {
		return Page[JobHistoryEntry]{}, invalidResponse()
	}
	for _, item := range value.Items {
		if item.Revision < 1 || item.State.ID != id || item.State.Revision != item.Revision || !c.validJob(item.State) || item.State.Checklist != nil || item.State.Notes != nil || item.State.BlockedBy != nil || !validID(item.ActorID) || !cleanText(item.CreatedAt, 64) {
			return Page[JobHistoryEntry]{}, invalidResponse()
		}
	}
	return value, nil
}
func (c *Client) Inbox(ctx context.Context, options PageOptions, filter InboxFilter, selectedWorker ...string) (Page[InboxItem], error) {
	worker, err := c.selectedWorker(selectedWorker)
	if err != nil {
		return Page[InboxItem]{}, err
	}
	q, err := pageQuery(options)
	if err != nil {
		return Page[InboxItem]{}, err
	}
	if filter.Unread {
		q.Set("unread", "true")
	}
	if filter.Unacknowledged {
		q.Set("unacknowledged", "true")
	}
	var value Page[InboxItem]
	if err = c.get(ctx, c.projectPath("inbox", worker), q, true, &value); err != nil {
		return Page[InboxItem]{}, err
	}
	if !validPage(value, options) {
		return Page[InboxItem]{}, invalidResponse()
	}
	for _, item := range value.Items {
		validationClient := *c
		validationClient.identity.WorkerID = worker
		if !validationClient.validInboxItem(item, filter) {
			return Page[InboxItem]{}, invalidResponse()
		}
	}
	return value, nil
}

func (c *Client) validInboxItem(item InboxItem, filter InboxFilter) bool {
	return validID(item.ID) && validID(item.ConversationID) && validID(item.SenderWorkerID) && item.RecipientWorkerID == c.identity.WorkerID && utf8.RuneCountInString(item.Preview) <= 160 && !(item.Acknowledged && !item.Seen) && cleanText(item.CreatedAt, 64) && (!filter.Unread || !item.Seen) && (!filter.Unacknowledged || !item.Acknowledged)
}
func (c *Client) Conversation(ctx context.Context, id string, options PageOptions) (ConversationPage, error) {
	q, err := pageQuery(options)
	if err != nil || !validID(id) {
		return ConversationPage{}, validation()
	}
	var value ConversationPage
	if err = c.get(ctx, c.projectPath("conversations", id), q, true, &value); err != nil {
		return ConversationPage{}, err
	}
	if value.ConversationID != id || !validID(value.RootMessageID) || !validPage(Page[Message]{value.Items, value.Cursor, value.HasMore}, options) {
		return ConversationPage{}, invalidResponse()
	}
	for _, item := range value.Items {
		if !validID(item.ID) || item.ConversationID != id || !validID(item.SenderWorkerID) || !validID(item.RecipientWorkerID) || item.ReplyToMessageID != "" && !validID(item.ReplyToMessageID) || strings.TrimSpace(item.Body) == "" || len(item.Body) > 16<<10 || !cleanText(item.CreatedAt, 64) {
			return ConversationPage{}, invalidResponse()
		}
	}
	return value, nil
}

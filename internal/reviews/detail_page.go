package reviews

import (
	"encoding/json"
	"math"
	"net/url"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const maxRunDetailQueryBytes = 4096

func runDetailPageSelection(store *core.Store, scope core.Scope, query url.Values, filter string) (string, int, error) {
	snapshot := query.Get("snapshot")
	if !query.Has("cursor") {
		return snapshot, 0, nil
	}
	cursor := query.Get("cursor")
	if query.Get("page") != "true" || cursor == "" {
		return "", 0, validationError("Use the original run detail cursor with page=true.")
	}
	after, err := store.ParseCursor(scope, filter, cursor)
	if err != nil {
		return "", 0, err
	}
	pinned, position, err := decodePosition(after)
	if err != nil {
		return "", 0, err
	}
	if pinned == "" || position >= maxRunFindings-1 || snapshot != "" && snapshot != pinned {
		return "", 0, validationError("Use the original cursor and snapshot for this run detail page.")
	}
	return pinned, position + 1, nil
}

// fitRunDetailPage packs whole findings, counting each finding's actual JSON
// bytes and the envelope, including a continuation cursor and the final newline.
func fitRunDetailPage(detail RunDetailResponse, start int, cursorAfter func(int) string) (RunDetailResponse, error) {
	page := detail
	page.Findings = detail.Findings[start:start]
	size, err := encodedRunDetailSize(page)
	if err != nil {
		return page, err
	}
	if size > maxRunDetailBytes {
		return page, runDetailTooLarge()
	}
	for i := start; i < len(detail.Findings); i++ {
		body, err := json.Marshal(detail.Findings[i])
		if err != nil {
			return page, err
		}
		size += len(body)
		if i > start {
			size++ // Array comma.
		}
		if size > maxRunDetailBytes {
			break
		}
		cursor := ""
		pageSize := size
		if i+1 < len(detail.Findings) {
			cursor = cursorAfter(i)
			// Signed cursors contain only URL-safe characters.
			pageSize += len(`,"cursor":""`) + len(cursor)
		}
		if pageSize <= maxRunDetailBytes {
			page.Findings = detail.Findings[start : i+1]
			page.Cursor = cursor
		}
	}
	if start < len(detail.Findings) && len(page.Findings) == 0 {
		return page, runDetailTooLarge()
	}
	return page, nil
}

func runDetailTooLarge() error {
	return core.Fail("response_too_large", "The review run detail exceeds its bounded response size. Read it with page=true.", 500)
}

func checkRunDetailCapacity(detail RunDetailResponse, paged bool) error {
	if !paged {
		size, err := encodedRunDetailSize(detail)
		if err != nil {
			return err
		}
		if size <= maxRunDetailBytes {
			return nil
		}
		return runDetailCapacity()
	}

	// A settled run must fit for any authorized reader, including the browser.
	// Budget the longest allowed cursor and the bounded display annotations.
	cursor := strings.Repeat("x", maxRunDetailQueryBytes)
	count := int64(maxRunFindings)
	files := int64(math.MaxInt64)
	const timestamp = "2006-01-02T15:04:05.999999999Z"
	detail.Run.CurrentAccepted, detail.Run.CurrentRouted, detail.Run.CurrentPendingFixes = &count, &count, &count
	detail.Run.DisplayStartAt, detail.Run.DisplayRequestAt = timestamp, timestamp
	detail.Run.Files = &files
	for i := range detail.Findings {
		detail.Findings[i].DisplaySeverity = "critical"
	}
	for start := 0; ; {
		page, err := fitRunDetailPage(detail, start, func(int) string { return cursor })
		if denied, ok := err.(*core.Error); ok && denied.Code == "response_too_large" {
			return runDetailCapacity()
		}
		if err != nil || page.Cursor == "" {
			return err
		}
		start += len(page.Findings)
	}
}

func runDetailCapacity() error {
	return core.Fail("workspace_capacity", "The retained review run exceeds its bounded detail size; no history was dropped.", 409)
}

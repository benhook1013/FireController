package reviewexec

import (
	"context"
	"database/sql"
	"slices"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"

	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// A waiting operation keeps its original plan. Changes strictly after its
// target cannot affect its parent/front selection. A pause-only revision defers
// dispatch without withdrawing intent; other changes through the target still
// require a deliberate new request.
// Every intervening revision is checked so a meaningful change cannot be hidden
// by changing the configuration back before admission.
func compatibleQueuedConfiguration(ctx context.Context, tx *sql.Tx, o Operation, current Configuration, revision int64, parents ...int64) (bool, error) {
	if current.Paused || revision < o.ConfigurationRevision {
		return false, nil
	}
	if revision == o.ConfigurationRevision && len(parents) == 0 {
		return true, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT revision,body_json FROM review_execution_config WHERE project_id=? AND revision BETWEEN ? AND ? ORDER BY revision`, o.ProjectID, o.ConfigurationRevision, revision)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	expected := o.ConfigurationRevision
	var original, previous Configuration
	var prefix []int64
	for rows.Next() {
		var rawRevision, rawBody any
		var c Configuration
		if err := rows.Scan(&rawRevision, &rawBody); err != nil {
			return false, err
		}
		n, revisionOK := rawRevision.(int64)
		body, bodyOK := rawBody.(string)
		if bodyOK {
			var err error
			body, err = reviews.ResolveQueueConfiguration(ctx, tx, o.ProjectID, body)
			if err != nil {
				return false, err
			}
		}
		if !revisionOK || !bodyOK || n != expected || strictjson.Decode([]byte(body), &c) != nil || validateConfigurationShape(c) != nil {
			return false, newStoredUnavailable(storedConfigurationHistory, "Stored source refresh is unavailable.")
		}
		expected++
		for _, parent := range parents {
			if parent != 0 && c.Mode == "stacked" && !slices.Contains(c.Queue, parent) {
				return false, nil
			}
		}
		index := slices.Index(c.Queue, o.PullNumber)
		if index < 0 {
			return false, nil
		}
		if n == o.ConfigurationRevision {
			if c.Paused {
				return false, nil
			}
			original = c
			previous = c
			prefix = slices.Clone(c.Queue[:index+1])
			continue
		}
		if c.Paused != previous.Paused {
			if !sameSourceConfiguration(c, previous) {
				return false, nil
			}
			previous = c
			continue
		}
		if c.CapabilityID != original.CapabilityID || c.Mode != original.Mode || queueSortMode(c) != queueSortMode(original) || !slices.Equal(c.Channels, original.Channels) || !slices.Equal(c.Queue[:index+1], prefix) || slices.Equal(c.Queue, previous.Queue) {
			return false, nil
		}
		previous = c
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if expected != revision+1 {
		return false, newStoredUnavailable(storedConfigurationHistory, "Stored source refresh is unavailable.")
	}
	return true, nil
}

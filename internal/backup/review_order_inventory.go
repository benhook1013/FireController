package backup

import (
	"context"
)

func validateReviewOrderRows(ctx context.Context, db sqlReader) error {
	var damaged bool
	if db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE typeof(allow_out_of_order)!='integer' OR allow_out_of_order NOT IN (0,1) LIMIT 1)`).Scan(&damaged) != nil || damaged {
		return invalid()
	}
	if db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE typeof(override_file_limit)!='integer' OR override_file_limit NOT IN (0,1) LIMIT 1)`).Scan(&damaged) != nil || damaged {
		return invalid()
	}
	return nil
}

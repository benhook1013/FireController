package inbox

import "context"

// OutboxPageSQLForTest exposes the exact statement and bound parameters to API tests.
func OutboxPageSQLForTest(ctx context.Context, project, worker string, unread, pending, newest bool, limit int, after int64) (string, []any) {
	return messagePageSQL(ctx, project, worker, unread, pending, newest, limit, after, outgoingMessages)
}

func InboxPageSQLForTest(ctx context.Context, project, worker string, newest bool, limit int, after int64) (string, []any) {
	return messagePageSQL(ctx, project, worker, false, false, newest, limit, after, incomingMessages)
}

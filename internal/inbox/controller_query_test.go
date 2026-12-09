package inbox

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestControllerSendRetrySeeksCurrentEventIndex(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const project, worker, key, body = "notice-project", "owner", "ordinary-status", "Update ready"
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository)
		VALUES(?,?,1,'owner/repository')`, project, project); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)",
		project, worker, worker); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	publish := func(actor string) string {
		t.Helper()
		var id string
		if err := store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			id, err = PublishControllerMessage(ctx, tx, core.Scope{ProjectID: project, PrincipalID: actor}, key, worker, body)
			return err
		}); err != nil || id == "" {
			t.Fatalf("ordinary notice publication: id=%q, err=%v", id, err)
		}
		return id
	}
	id := publish("original-service")
	if replay := publish("rebound-service"); replay != id {
		t.Fatalf("healthy retry changed id: %q, want %q", replay, id)
	}
	conversation := "conv_" + strings.TrimPrefix(id, "msg_")
	rows, err := store.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+controllerNoticeSendEvidenceSQL,
		worker, conversation, project, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var seek bool
	for rows.Next() {
		var node, parent, unused int
		var summary string
		if err := rows.Scan(&node, &parent, &unused, &summary); err != nil {
			t.Fatal(err)
		}
		seek = seek || strings.Contains(summary,
			"SEARCH events USING INDEX "+core.EventMessageSendIndexName+" (project_id=? AND resource_id=?)")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !seek {
		t.Fatal("the production notice verification query does not seek by project and resource")
	}
}

// OutboxPageSQLForTest exposes the exact statement and bound parameters to API tests.
func OutboxPageSQLForTest(ctx context.Context, project, worker string, unread, pending, newest bool, limit int, after int64) (string, []any) {
	return messagePageSQL(ctx, project, worker, unread, pending, newest, limit, after, outgoingMessages)
}

func InboxPageSQLForTest(ctx context.Context, project, worker string, newest bool, limit int, after int64) (string, []any) {
	return messagePageSQL(ctx, project, worker, false, false, newest, limit, after, incomingMessages)
}

func FilteredInboxPageSQLForTest(ctx context.Context, project, worker string, unread, pending, newest bool, limit int, after int64) (string, []any) {
	return messagePageSQL(ctx, project, worker, unread, pending, newest, limit, after, incomingMessages)
}

package coordimport_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/benhook1013/FireController/internal/coordimport"
	"github.com/benhook1013/FireController/internal/coordimportmodel"
	"github.com/benhook1013/FireController/internal/fixturestore"
)

// Hiding concrete transaction identity intentionally selects the unchanged path.
type unpreparedSnapshot struct{ coordimport.SnapshotReader }

func TestSnapshotReuseValidCorruptAndCancellationParity(t *testing.T) {
	f := newImportFixture(t)
	primaryProject, primaryWorker := f.project, f.worker
	secondProject := f.projectFor("owner/two")
	f.project = secondProject
	secondWorker := f.workerFor(secondProject, "Other importer")
	f.worker = secondWorker
	other := f.workerFor(secondProject, "Other recipient")
	foreign := messageBatch(secondWorker, other, 0)
	foreign.RepositoryID = 992
	foreignFirst := checked[coordimport.Receipt](t, f.apply(foreign, f.preview(foreign), "snapshot-other-project"), 200)
	f.project, f.worker = primaryProject, primaryWorker
	recipient := f.workerFor(f.project, "Recipient")
	batch := messageBatch(f.worker, recipient, 0)
	root := batch.Messages[0]
	for i := 1; i < 30; i++ {
		v := root
		v.SourceKey = fmt.Sprintf("reply-%d", i)
		v.ReplyToSourceKey = batch.Messages[i-1].SourceKey
		batch.Messages = append(batch.Messages, v)
	}
	batch.Jobs = preparedBatch(f.worker, 0).Jobs
	all := batch.Messages
	batch.Messages = all[:15]
	first := checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "snapshot-reuse"), 200)
	checked[map[string]any](t, f.call(http.MethodPost, "/api/v1/projects/"+f.project+"/messages", f.admin, f.worker, "ordinary-unmapped-sibling", map[string]any{
		"recipient_worker_id": recipient, "reply_to_message_id": first.MessageMappings[14].MessageID, "body": "Ordinary unmapped message alongside retained replies",
	}), http.StatusCreated)
	f.project, f.worker = secondProject, secondWorker
	foreign.ExpectedRevision = &foreignFirst.Revision
	foreign.Messages[0].SourceKey, foreign.Messages[0].ReplyToSourceKey = "other-reply", "root"
	checked[coordimport.Receipt](t, f.apply(foreign, f.preview(foreign), "snapshot-other-project-next-revision"), 200)
	f.project, f.worker = primaryProject, primaryWorker
	batch.Jobs = nil
	batch.Messages = append([]coordimportmodel.PreparedMessage(nil), all[15:]...)
	batch.ExpectedRevision = &first.Revision
	checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "snapshot-reuse-next-revision"), 200)
	for _, tc := range []struct {
		name, sql string
		valid     bool
	}{
		{"valid", "", true},
		{"body", "UPDATE inbox_messages SET body='corrupt' WHERE sequence=(SELECT max(sequence) FROM inbox_messages)", false},
		{"receipt", "UPDATE inbox_recipient_state SET revision=99", false},
		{"source-hash", "UPDATE coordination_import_messages SET item_sha256='invalid'", false},
		{"self-parent", "UPDATE inbox_messages SET reply_to_message_id=id WHERE sequence=(SELECT max(sequence) FROM inbox_messages)", false},
		{"job-original", "UPDATE job_history SET state_json='{}' WHERE revision=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: tc.valid})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if tc.sql != "" {
				if _, err = tx.ExecContext(t.Context(), tc.sql); err != nil {
					t.Fatal(err)
				}
			}
			a := coordimport.ValidateSnapshot(t.Context(), unpreparedSnapshot{tx})
			b := coordimport.ValidateSnapshot(t.Context(), tx)
			if (a == nil) != tc.valid || (b == nil) != tc.valid || fmt.Sprint(a) != fmt.Sprint(b) {
				t.Fatalf("parity expected valid=%t: direct=%v reused=%v", tc.valid, a, b)
			}
		})
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if coordimport.ValidateSnapshot(ctx, tx) == nil || coordimport.ValidateSnapshot(ctx, unpreparedSnapshot{tx}) == nil {
		t.Fatal("cancelled snapshot accepted")
	}
}

// Enter the actual retained mapping read at the driver boundary, after
// physical validation and after choosing the concrete or hidden reader.
type snapshotCancelConnector struct {
	dsn     string
	testCtx context.Context
	entered chan bool
}

func (c snapshotCancelConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return snapshotCancelConn{Conn: conn, probe: c}, nil
}

func (snapshotCancelConnector) Driver() driver.Driver { return &sqlite.Driver{} }

type snapshotCancelConn struct {
	driver.Conn
	probe snapshotCancelConnector
}

func (c snapshotCancelConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return snapshotCancelStmt{Stmt: stmt, query: query, probe: c.probe}, nil
}

func (c snapshotCancelConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	return c.probe.wrap(ctx, query, false, rows, err)
}

type snapshotCancelStmt struct {
	driver.Stmt
	query string
	probe snapshotCancelConnector
}

func (s snapshotCancelStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	return s.probe.wrap(ctx, s.query, true, rows, err)
}

func (c snapshotCancelConnector) wrap(ctx context.Context, query string, prepared bool, rows driver.Rows, err error) (driver.Rows, error) {
	if err != nil || !strings.Contains(query, "FROM coordination_import_records WHERE (project_id,source,source_key)>") {
		return rows, err
	}
	return &snapshotCancelRows{Rows: rows, ctx: ctx, probe: c, prepared: prepared}, nil
}

type snapshotCancelRows struct {
	driver.Rows
	ctx      context.Context
	probe    snapshotCancelConnector
	prepared bool
	started  bool
}

func (r *snapshotCancelRows) Next(dest []driver.Value) error {
	if r.started {
		return r.Rows.Next(dest)
	}
	r.started = true
	if err := r.Rows.Next(dest); err != nil {
		return err
	}
	select {
	case r.probe.entered <- r.prepared:
	case <-r.probe.testCtx.Done():
		return r.probe.testCtx.Err()
	}
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	case <-r.probe.testCtx.Done():
		return errors.New("retained mapping read did not observe its cancellation")
	}
}

func TestSnapshotCancellationDuringRetainedMappingRead(t *testing.T) {
	f := newImportFixture(t)
	batch := preparedBatch(f.worker, 0)
	checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "snapshot-cancel-retained"), http.StatusOK)
	var ordinal int
	var name, path string
	if err := f.store.DB().QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&ordinal, &name, &path); err != nil || name != "main" || path == "" {
		t.Fatal("cannot locate private synthetic snapshot", name, err)
	}
	dsn, err := fixturestore.ExistingDatabaseURI(path)
	if err != nil {
		t.Fatal("resolve private synthetic snapshot", err)
	}
	for _, prepared := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepared=%t", prepared), func(t *testing.T) {
			budget, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			entered := make(chan bool)
			db := sql.OpenDB(snapshotCancelConnector{dsn: dsn, testCtx: budget, entered: entered})
			defer db.Close()
			tx, err := db.BeginTx(budget, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var reader coordimport.SnapshotReader = tx
			if !prepared {
				reader = unpreparedSnapshot{tx}
			}
			ctx, cancel := context.WithCancel(budget)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- coordimport.ValidateSnapshot(ctx, reader) }()
			select {
			case actual := <-entered:
				cancel()
				if actual != prepared {
					t.Errorf("wrong retained reader: prepared=%t, wanted %t", actual, prepared)
				}
			case err := <-result:
				t.Fatalf("validation returned before reaching an in-progress retained read: %v", err)
			case <-budget.Done():
				t.Fatal("validation did not enter the retained mapping read")
			}
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("retained mapping cancellation returned %v", err)
				}
			case <-budget.Done():
				t.Fatal("validation did not return after cancelling the retained mapping read")
			}
		})
	}
}

func BenchmarkSnapshotValidationPaths(b *testing.B) {
	f := newImportFixture(b)
	recipient := f.workerFor(f.project, "Recipient")
	batch := messageBatch(f.worker, recipient, 0)
	root := batch.Messages[0]
	for i := 1; i < 100; i++ {
		v := root
		v.SourceKey = fmt.Sprintf("reply-%d", i)
		v.ReplyToSourceKey = batch.Messages[i-1].SourceKey
		batch.Messages = append(batch.Messages, v)
	}
	// Keep each native setup mutation within its unchanged two-second budget
	// under race instrumentation; measure the same final 100-message chain.
	all := batch.Messages
	for first := 0; first < len(all); first += 20 {
		batch.Messages = all[first : first+20]
		revision := int64(first / 20)
		batch.ExpectedRevision = &revision
		checked[coordimport.Receipt](b, f.apply(batch, f.preview(batch), fmt.Sprintf("snapshot-timing-%d", first)), 200)
	}
	for _, tc := range []struct {
		name     string
		prepared bool
	}{{"wrapped_full_ancestry", false}, {"transaction_local_edges", true}} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				tx, err := f.store.DB().BeginTx(b.Context(), &sql.TxOptions{ReadOnly: true})
				if err != nil {
					b.Fatal(err)
				}
				var reader coordimport.SnapshotReader = tx
				if !tc.prepared {
					reader = unpreparedSnapshot{tx}
				}
				err = coordimport.ValidateSnapshot(b.Context(), reader)
				tx.Rollback()
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

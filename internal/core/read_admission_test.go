package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestReadAdmissionOverloadSeparatesPoolFromExecution(t *testing.T) {
	s, scope, _ := streamFixture(t)
	s.DB().SetMaxOpenConns(1)
	conn, err := s.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	called := false
	callback := func(context.Context, *sql.Tx) error { called = true; return nil }
	err = s.Read(t.Context(), scope, callback)
	var failure *Error
	if !IsReadAdmissionOverload(err) || !IsReadAdmissionOverload(fmt.Errorf("wrapped: %w", err)) || !errors.As(err, &failure) || failure.Code != "overloaded" || failure.Status != 503 || called || t.Context().Err() != nil {
		t.Fatalf("pool deadline was not narrowly classified: err=%v called=%v", err, called)
	}
	// Classification is internal. HTTP retains exactly the normal safe error DTO.
	response := httptest.NewRecorder()
	WriteError(response, err)
	var wire struct {
		Error     Error  `json:"error"`
		RequestID string `json:"request_id"`
	}
	if response.Code != 503 || json.Unmarshal(response.Body.Bytes(), &wire) != nil || wire.Error.Code != failure.Code || wire.Error.Message != failure.Message || wire.Error.Details != nil || wire.RequestID == "" {
		t.Fatal("wrapper changed safe HTTP error", response.Code)
	}
	for _, tc := range []struct {
		name        string
		makeContext func() (context.Context, context.CancelFunc)
	}{
		{"cancelled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, cancel
		}},
		{"caller-deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 10*time.Millisecond)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.makeContext()
			defer cancel()
			err := s.Read(ctx, scope, callback)
			if IsReadAdmissionOverload(err) || !errors.As(err, &failure) || failure.Code != "overloaded" || called {
				t.Fatalf("caller failure marked as admission: %v", err)
			}
		})
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("statement-deadline", func(t *testing.T) {
		entered := false
		err := s.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			entered = true
			var total int64
			return tx.QueryRowContext(ctx, `WITH RECURSIVE sequence(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM sequence) SELECT sum(n) FROM sequence`).Scan(&total)
		})
		if !entered || IsReadAdmissionOverload(err) || !errors.As(err, &failure) || failure.Code != "overloaded" {
			t.Fatalf("statement deadline mislabeled: %v entered=%v", err, entered)
		}
	})
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"domain-overload", Fail("overloaded", "Bounded wait capacity occupied.", 503)},
		{"sqlite-busy", storageTestCode(5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Read(t.Context(), scope, func(context.Context, *sql.Tx) error { return tc.failure })
			if IsReadAdmissionOverload(err) || !errors.As(err, &failure) || failure.Code != "overloaded" {
				t.Fatalf("non-admission overload mislabeled: %v", err)
			}
		})
	}
	if _, err := s.DB().Exec(`UPDATE credentials SET revoked=1 WHERE id='credential'`); err != nil {
		t.Fatal(err)
	}
	called = false
	err = s.Read(t.Context(), scope, callback)
	if IsReadAdmissionOverload(err) || !errors.As(err, &failure) || failure.Code != "unauthorized" || called {
		t.Fatalf("authorization failure mislabeled or callback invoked: %v", err)
	}
	if IsReadAdmissionOverload(nil) || IsReadAdmissionOverload(context.DeadlineExceeded) {
		t.Fatal("unclassified error admitted")
	}
}

func requirePublicStorageOverload503(t *testing.T, err error) {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "overloaded" || failure.Status != 503 {
		t.Fatalf("expected a typed overloaded 503: %v", err)
	}
	response := httptest.NewRecorder()
	WriteError(response, err)
	if response.Code != 503 {
		t.Fatalf("deadline did not reach the wire as 503: %d", response.Code)
	}
}

func TestWritePreviewSetupDeadlineIsNotReaderAdmissionFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		var seq int
		var name, path string
		if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		original := s.db
		defer original.Close()
		var setup, reset int
		u := databaseURL(path)
		s.db = sql.OpenDB(schemaCommitReturnConnector{
			driver: original.Driver(), dsn: u.String(),
			beforeExec: func(ctx context.Context, sql string) error {
				switch sql {
				case "PRAGMA query_only=ON":
					setup++
					<-ctx.Done()
					return ctx.Err()
				case "PRAGMA query_only=OFF":
					reset++
				}
				return nil
			},
		})
		s.db.SetMaxOpenConns(1)
		parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		called := false
		err := s.ReadForWrite(parent, scope, func(context.Context, *sql.Tx) error { called = true; return nil })
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "overloaded" || classifyStorageOverload(err) != "deadline" || IsReadAdmissionOverload(err) || called || parent.Err() != nil || setup != 1 || reset != 1 {
			t.Fatalf("setup misclassified or leaked guard: err=%v setup=%d reset=%d called=%v", err, setup, reset, called)
		}
	})
}

type previewSetupReturnConnector struct {
	schemaCommitReturnConnector
	setupFinished func(context.Context)
	beforeBegin   func(context.Context) error
	afterBegin    func(context.Context)
	beforeQuery   func(context.Context) error
}

func (c previewSetupReturnConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.schemaCommitReturnConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return previewSetupReturnConn{conn.(schemaCommitReturnConn), c.setupFinished, c.beforeBegin, c.afterBegin, c.beforeQuery}, nil
}

type previewSetupReturnConn struct {
	schemaCommitReturnConn
	setupFinished func(context.Context)
	beforeBegin   func(context.Context) error
	afterBegin    func(context.Context)
	beforeQuery   func(context.Context) error
}

func (c previewSetupReturnConn) ExecContext(ctx context.Context, statement string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.schemaCommitReturnConn.ExecContext(ctx, statement, args)
	if err == nil && statement == "PRAGMA query_only=ON" && c.setupFinished != nil {
		c.setupFinished(ctx)
	}
	return result, err
}

func (c previewSetupReturnConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.beforeBegin != nil {
		if err := c.beforeBegin(ctx); err != nil {
			return nil, err
		}
	}
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err == nil && c.afterBegin != nil {
		c.afterBegin(ctx)
	}
	return tx, err
}

func TestWritePreviewSetupCanSucceedAtDeadlineWithoutStartingBegin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		var seq int
		var name, path string
		if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		original := s.db
		defer original.Close()
		u := databaseURL(path)
		var setup, reset, begins int
		s.db = sql.OpenDB(previewSetupReturnConnector{
			schemaCommitReturnConnector: schemaCommitReturnConnector{
				driver: original.Driver(), dsn: u.String(),
				beforeExec: func(_ context.Context, statement string) error {
					if statement == "PRAGMA query_only=OFF" {
						reset++
					}
					return nil
				},
			},
			setupFinished: func(ctx context.Context) { setup++; <-ctx.Done() },
			beforeBegin:   func(context.Context) error { begins++; return nil },
		})
		s.db.SetMaxOpenConns(1)
		parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		called := false
		err := s.ReadForWrite(parent, scope, func(context.Context, *sql.Tx) error { called = true; return nil })
		requirePublicStorageOverload503(t, err)
		if classifyStorageOverload(err) != "deadline" || IsReadAdmissionOverload(err) || called || parent.Err() != nil || setup != 1 || reset != 1 || begins != 0 {
			t.Fatalf("successful late setup misclassified or leaked guard: err=%v setup=%d reset=%d begins=%d called=%v", err, setup, reset, begins, called)
		}
	})
}

func TestWritePreviewBeginDeadlineFollowsPoolAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		var seq int
		var name, path string
		if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		original := s.db
		defer original.Close()
		var begins int
		u := databaseURL(path)
		s.db = sql.OpenDB(previewSetupReturnConnector{
			schemaCommitReturnConnector: schemaCommitReturnConnector{driver: original.Driver(), dsn: u.String()},
			beforeBegin: func(ctx context.Context) error {
				begins++
				if begins == 1 {
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			},
		})
		s.db.SetMaxOpenConns(1)
		parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		called := false
		callback := func(context.Context, *sql.Tx) error { called = true; return nil }
		err := s.ReadForWrite(parent, scope, callback)
		requirePublicStorageOverload503(t, err)
		if classifyStorageOverload(err) != "deadline" || IsReadAdmissionOverload(err) || called || parent.Err() != nil || begins != 1 {
			t.Fatalf("BEGIN misclassified after pool admission: %v begins=%d called=%v", err, begins, called)
		}
		var queryOnly int
		if err := s.db.QueryRowContext(parent, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 0 {
			t.Fatalf("failed BEGIN left the pooled reader guarded: query_only=%d err=%v", queryOnly, err)
		}
		if err := s.ReadForWrite(parent, scope, callback); err != nil || !called || begins != 2 {
			t.Fatalf("writer preview could not reuse its connection: %v begins=%d called=%v", err, begins, called)
		}
	})
}

func TestWritePreviewSuccessfulBeginReturningAfterDeadlineReleasesReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		original := s.db
		defer original.Close()
		var seq int
		var name, path string
		if err := original.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		var begins, queries int
		u := databaseURL(path)
		s.db = sql.OpenDB(previewSetupReturnConnector{
			schemaCommitReturnConnector: schemaCommitReturnConnector{driver: original.Driver(), dsn: u.String()},
			afterBegin: func(ctx context.Context) {
				begins++
				if begins == 1 {
					<-ctx.Done()
				}
			},
			beforeQuery: func(context.Context) error { queries++; return nil },
		})
		s.db.SetMaxOpenConns(1)
		called := false
		err := s.ReadForWrite(t.Context(), scope, func(context.Context, *sql.Tx) error { called = true; return nil })
		requirePublicStorageOverload503(t, err)
		if begins != 1 || queries != 0 || called || IsReadAdmissionOverload(err) {
			t.Fatalf("late successful BEGIN attempted authorization or misclassified: begin=%d queries=%d callback=%v err=%v", begins, queries, called, err)
		}
		var guard int
		if err := s.db.QueryRowContext(t.Context(), "PRAGMA query_only").Scan(&guard); err != nil || guard != 0 {
			t.Fatalf("late preview did not restore and release the reader: guard=%d err=%v", guard, err)
		}
		if err := s.ReadForWrite(t.Context(), scope, func(context.Context, *sql.Tx) error { called = true; return nil }); err != nil || !called || begins != 2 {
			t.Fatalf("a subsequent preview did not authorize normally: begin=%d callback=%v err=%v", begins, called, err)
		}
	})
}

func TestReadBeginDeadlineOnlyMarksStoreAdmissionFailure(t *testing.T) {
	for _, test := range []struct {
		name           string
		callerBudget   time.Duration
		driverDeadline bool
		wantAdmission  bool
	}{
		{name: "store", callerBudget: 10 * time.Second, wantAdmission: true},
		{name: "caller", callerBudget: time.Second},
		{name: "driver", callerBudget: 10 * time.Second, driverDeadline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, scope, _ := streamFixture(t)
				var seq int
				var name, path string
				if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
					t.Fatal(err)
				}
				original := s.db
				defer original.Close()
				var begins int
				u := databaseURL(path)
				s.db = sql.OpenDB(previewSetupReturnConnector{
					schemaCommitReturnConnector: schemaCommitReturnConnector{driver: original.Driver(), dsn: u.String()},
					beforeBegin: func(ctx context.Context) error {
						begins++
						if begins == 1 {
							if test.driverDeadline {
								return context.DeadlineExceeded
							}
							<-ctx.Done()
							return ctx.Err()
						}
						return nil
					},
				})
				s.db.SetMaxOpenConns(1)
				parent, cancel := context.WithTimeout(t.Context(), test.callerBudget)
				defer cancel()
				called := false
				callback := func(context.Context, *sql.Tx) error { called = true; return nil }
				err := s.Read(parent, scope, callback)
				requirePublicStorageOverload503(t, err)
				if classifyStorageOverload(err) != "deadline" || IsReadAdmissionOverload(err) != test.wantAdmission || called || begins != 1 {
					t.Fatalf("BEGIN deadline misclassified: %v admission=%v begins=%d called=%v", err, IsReadAdmissionOverload(err), begins, called)
				}
				if test.wantAdmission && parent.Err() != nil {
					t.Fatal("store should refuse admission before the caller's deadline", parent.Err())
				}
				if err := s.Read(t.Context(), scope, callback); err != nil || !called || begins != 2 {
					t.Fatalf("reader could not reacquire its connection: %v begins=%d called=%v", err, begins, called)
				}
			})
		})
	}
}

type previewAdvertisedDeadline struct {
	context.Context
	deadline time.Time
}

func (ctx previewAdvertisedDeadline) Deadline() (time.Time, bool) {
	return ctx.deadline, true
}

func TestWritePreviewOwnsAdvertisedCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		start := time.Now()
		parent := previewAdvertisedDeadline{t.Context(), start.Add(time.Second)}
		called := false
		err := s.ReadForWrite(parent, scope, func(ctx context.Context, _ *sql.Tx) error {
			called = true
			<-ctx.Done()
			return nil // A successful callback cannot override elapsed admission.
		})
		requirePublicStorageOverload503(t, err)
		if !called || classifyStorageOverload(err) != "deadline" || IsReadAdmissionOverload(err) ||
			parent.Err() != nil || time.Since(start) != time.Second {
			t.Fatalf("caller timing or classification not preserved: %v called=%v (%v)", err, called, time.Since(start))
		}
		called = false
		err = s.ReadForWrite(parent, scope, func(context.Context, *sql.Tx) error {
			called = true
			return nil
		})
		requirePublicStorageOverload503(t, err)
		if called || classifyStorageOverload(err) != "deadline" || IsReadAdmissionOverload(err) {
			t.Fatalf("an expired preview was admitted: %v called=%v", err, called)
		}
	})
}

func (c previewSetupReturnConn) QueryContext(ctx context.Context, statement string, args []driver.NamedValue) (driver.Rows, error) {
	if c.beforeQuery != nil {
		if err := c.beforeQuery(ctx); err != nil {
			return nil, err
		}
	}
	return c.schemaCommitReturnConn.QueryContext(ctx, statement, args)
}

func TestGuardedReadAuthorizationCancellation(t *testing.T) {
	for _, operation := range []string{"write-preview", "automation-read"} {
		for _, stop := range []string{"deadline", "caller-canceled", "live"} {
			t.Run(operation+"/"+stop, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, scope, _ := streamFixture(t)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var seq int
					var name, path string
					if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
						t.Fatal(err)
					}
					original := s.db
					defer original.Close()
					queried := false
					u := databaseURL(path)
					s.db = sql.OpenDB(previewSetupReturnConnector{
						schemaCommitReturnConnector: schemaCommitReturnConnector{driver: original.Driver(), dsn: u.String()},
						beforeQuery: func(ctx context.Context) error {
							queried = true
							switch stop {
							case "deadline":
								<-ctx.Done()
							case "caller-canceled":
								cancel()
							}
							return sql.ErrTxDone
						},
					})
					read := s.ReadForWrite
					if operation == "automation-read" {
						scope.automation = &automationBinding{scope.ProjectID, scope.WorkerID, "credential"}
						read = s.Read
					}
					called := false
					err := read(ctx, scope, func(context.Context, *sql.Tx) error {
						called = true
						return nil
					})
					var failure *Error
					if !queried || called || IsReadAdmissionOverload(err) || !errors.As(err, &failure) {
						t.Fatalf("authorization error misclassified: %v queried=%v callback=%v", err, queried, called)
					}
					switch stop {
					case "deadline", "caller-canceled":
						want := "deadline"
						if stop == "caller-canceled" {
							want = "canceled"
						}
						if failure.Code != "overloaded" || failure.Status != 503 || classifyStorageOverload(err) != want {
							t.Fatalf("authorization cancellation was not classified: %+v", failure)
						}
					case "live":
						if failure.Code != "storage_unavailable" || failure.Status != 500 {
							t.Fatalf("live authorization error changed: %+v", failure)
						}
					}
				})
			})
		}
	}
}

type admissionDeadlineConnector struct {
	connect func(context.Context) (driver.Conn, error)
}

func (c admissionDeadlineConnector) Connect(ctx context.Context) (driver.Conn, error) {
	return c.connect(ctx)
}

func (admissionDeadlineConnector) Driver() driver.Driver { return nil }

func TestReadAdmissionOverloadUsesAcquisitionDeadlineCause(t *testing.T) {
	for _, preview := range []bool{false, true} {
		t.Run(fmt.Sprintf("preview=%t", preview), func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				callerLimit  time.Duration
				callerCancel bool
				driverOnly   bool
				wantMarker   bool
			}{
				{name: "pool-deadline-wins-before-a-late-return", callerLimit: 2100 * time.Millisecond, wantMarker: true},
				{name: "caller-deadline-wins", callerLimit: time.Second},
				{name: "caller-deadline-ties", callerLimit: 2 * time.Second},
				{name: "caller-cancellation-wins", callerLimit: 2100 * time.Millisecond, callerCancel: true},
				{name: "driver-deadline-without-context-expiry", callerLimit: 2100 * time.Millisecond, driverOnly: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						parent, cancel := context.WithTimeout(t.Context(), tc.callerLimit)
						defer cancel()
						started := time.Now()
						c := admissionDeadlineConnector{connect: func(ctx context.Context) (driver.Conn, error) {
							if tc.driverOnly {
								return nil, context.DeadlineExceeded
							}
							if tc.callerCancel {
								cancel()
							}
							<-ctx.Done()
							endedAfter := time.Since(started)
							want := min(tc.callerLimit, 2*time.Second)
							if tc.callerCancel {
								want = 0
							}
							if endedAfter != want {
								t.Errorf("acquisition ended after %s, want %s", endedAfter, want)
							}
							err := ctx.Err()
							if tc.wantMarker {
								// Keep the failed acquisition from returning until
								// the later caller deadline has also expired.
								<-parent.Done()
							}
							return nil, err
						}}
						s := Store{db: sql.OpenDB(c)}
						defer s.db.Close()
						read := s.Read
						if preview {
							read = s.ReadForWrite
						}
						err := read(parent, Scope{ProjectID: "fixture"}, func(context.Context, *sql.Tx) error {
							t.Error("failed admission began transaction work")
							return nil
						})
						requirePublicStorageOverload503(t, err)
						if got := IsReadAdmissionOverload(err); got != tc.wantMarker {
							t.Fatalf("admission marker = %t, want %t: %v", got, tc.wantMarker, err)
						}
					})
				})
			}
		})
	}
}

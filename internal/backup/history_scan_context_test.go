package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

// Match the existing public-site cancellation fixture: interrupt database/sql's
// context check only inside the selected real validator, after earlier schema,
// integrity and reference validation. No timer or production hook is involved.
type historyScanCancellation struct {
	context.Context
	cancel context.CancelFunc
	phase  string
	fired  atomic.Bool
}

func (c *historyScanCancellation) Done() <-chan struct{} {
	if c.Context.Err() != nil {
		return c.Context.Done()
	}
	var pcs [40]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	selected, sqlCall, nestedPhysical := false, false, false
	for {
		frame, more := frames.Next()
		selected = selected || frame.Function == c.phase
		nestedPhysical = nestedPhysical || strings.HasSuffix(frame.Function, "backup.validateHistoryPhysicalSchemaForLayout") || strings.HasSuffix(frame.Function, "backup.validateDomainPhysicalSchema") || strings.HasSuffix(frame.Function, "backup.validateSchedulingPhysicalSchema")
		sqlCall = sqlCall || strings.HasPrefix(frame.Function, "database/sql.")
		if !more {
			break
		}
	}
	if selected && sqlCall && !(strings.HasSuffix(c.phase, "validatePhysicalSchemaObjects") && nestedPhysical) {
		c.fired.Store(true)
		c.cancel()
	}
	return c.Context.Done()
}

func TestHistoryScanCancellationIsUnavailableAndReadOnly(t *testing.T) {
	f := comparisonInventoryFixture(t, true)
	rows := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	for _, phase := range []string{
		"backup.validateReservationScopeSchema",
		"backup.validateHistoryViewsForLayout",
		"backup.validateReviewOrderPhysicalSchema",
		"backup.validatePhysicalSchemaObjects",
		"reviews.ValidateHistoryReferences",
		"reviews.ValidateCurrentSummaries",
		"reviews.ValidateCurrentRunOrder",
		"reviews.ValidatePullMetadataHistory",
		"reviews.ValidateAttemptReasonsHistory",
		"reviewexec.ValidateComparisonProofs",
	} {
		for _, operation := range []string{"inspect", "restore"} {
			t.Run(phase+"/"+operation, func(t *testing.T) {
				base, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx := &historyScanCancellation{Context: base, cancel: cancel, phase: "github.com/benhook1013/FireController/internal/" + phase}
				target := filepath.Join(t.TempDir(), "restored")
				var err error
				if operation == "inspect" {
					_, err = Inspect(ctx, bundle.Path)
				} else {
					_, err = Restore(ctx, bundle.Path, target)
				}
				if !ctx.fired.Load() || !errors.Is(base.Err(), context.Canceled) {
					t.Fatal("selected history validator was not interrupted", err)
				}
				var failure *core.Error
				if !errors.As(err, &failure) || failure.Code != "backup_unavailable" || failure.Status != 503 {
					t.Error("history interruption lost retryable backup classification", err)
				}
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("interrupted verification created restore destination", err)
				}
				if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) || !reflect.DeepEqual(rows, backupRows(t, f.store.DB())) {
					t.Fatal("interrupted verification changed bundle or source rows")
				}
			})
		}
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("transient interruption was mistaken for persistent corruption", err)
	}
}

func TestRoutePolicyScanCancellationIsUnavailableAndReadOnly(t *testing.T) {
	f, _ := routePolicyInventoryFixture(t, false)
	rows := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	for _, operation := range []string{"inspect", "restore"} {
		t.Run(operation, func(t *testing.T) {
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := &historyScanCancellation{
				Context: base,
				cancel:  cancel,
				phase:   "github.com/benhook1013/FireController/internal/reviewexec.ValidateRoutePolicyFacts",
			}
			target := filepath.Join(t.TempDir(), "restored")
			var err error
			if operation == "inspect" {
				_, err = Inspect(ctx, bundle.Path)
			} else {
				_, err = Restore(ctx, bundle.Path, target)
			}
			if !ctx.fired.Load() || !errors.Is(base.Err(), context.Canceled) {
				t.Fatal("selected route-policy validator was not interrupted", err)
			}
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "backup_unavailable" || failure.Status != 503 {
				t.Error("route-policy interruption lost retryable backup classification", err)
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("interrupted verification created restore destination", err)
			}
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) || !reflect.DeepEqual(rows, backupRows(t, f.store.DB())) {
				t.Fatal("interrupted verification changed bundle or source rows")
			}
		})
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("transient interruption was mistaken for persistent corruption", err)
	}
}

// A fixed read failure is injected only at the selected schema validator, so
// callers can observe the real classified error and trusted original cause.
type schemaReadFailureFixture struct {
	sqlReader
	failure error
}

func (f schemaReadFailureFixture) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, f.failure
}

func TestSchemaInventoryReadFailuresKeepTypedCause(t *testing.T) {
	f := newRestoreFixture(t)
	db := f.store.DB()
	versions, err := validateSchema(t.Context(), db, false)
	if err != nil {
		t.Fatal("canonical source schema refused", err)
	}
	validators := map[string]func(context.Context, sqlReader) error{
		"canonical views": func(ctx context.Context, q sqlReader) error {
			return validateHistoryViews(ctx, q, versions["reviews"])
		},
		"physical reservations": func(ctx context.Context, q sqlReader) error {
			return validateReservationScopeSchema(ctx, q, versions["review_execution"])
		},
	}
	for name, validate := range validators {
		t.Run(name, func(t *testing.T) {
			if err := validate(t.Context(), db); err != nil {
				t.Fatal("canonical schema refused", err)
			}
			const privateText = "fixture-private-sql-error"
			for _, tc := range []struct {
				cause error
				code  string
			}{
				{context.Canceled, "backup_unavailable"},
				{context.DeadlineExceeded, "backup_unavailable"},
				{errors.New(privateText), "backup_invalid"},
			} {
				// Supply a wrapped cancellation with an otherwise live context;
				// classification must recognize the actual driver cause too.
				cause := fmt.Errorf("%s: %w", privateText, tc.cause)
				err := validate(t.Context(), schemaReadFailureFixture{db, cause})
				backupCode(t, err, tc.code)
				if !errors.Is(err, cause) || !errors.Is(err, tc.cause) || strings.Contains(err.Error(), privateText) {
					t.Fatalf("unsafe or lossy schema failure: code=%s wraps=%v", tc.code, errors.Is(err, cause))
				}
			}

			base, cancel := context.WithCancel(t.Context())
			cancel()
			err := validate(base, db)
			backupCode(t, err, "backup_unavailable")
			if !errors.Is(err, context.Canceled) {
				t.Fatal("real SQL read lost cancellation cause", err)
			}
		})
	}
}

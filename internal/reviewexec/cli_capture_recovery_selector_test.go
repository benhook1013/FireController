package reviewexec

import (
	"context"
	"errors"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestCLICaptureRecoveryPageTracksCandidateAndCancellation(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "recoverable-cli", "cli", 2, 1)
	a := f.start(t, attemptProject, receipt)
	a, err := f.e.Admit(t.Context(), attemptProject, a.ID, a.Revision, attemptAnchor(attemptProject, 2), "")
	if err != nil {
		t.Fatal(err)
	}
	a, err = f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "uncertain", "capture_retention_failed", "")
	if err != nil {
		t.Fatal(err)
	}
	page, last, err := f.e.PendingCLICaptureRecoveryPage(t.Context(), "test-capability", "")
	if err != nil || len(page) != 1 || page[0].ID != a.ID || last != a.ID {
		t.Fatalf("expected original retained capture candidate and cursor, got %d %q %v", len(page), last, err)
	}
	page, last, err = f.e.PendingCLICaptureRecoveryPage(t.Context(), "test-capability", last)
	if err != nil || len(page) != 0 || last != "" {
		t.Fatalf("expected exhausted page to allow cursor wrap, got %d %q %v", len(page), last, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var failure *core.Error
	if _, _, err := f.e.PendingCLICaptureRecoveryPage(ctx, "test-capability", ""); !errors.As(err, &failure) || failure.Code != "overloaded" {
		t.Fatalf("canceled storage read was masked: %v", err)
	}
}

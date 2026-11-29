package reviewexec

import (
	"context"
	"errors"
	"testing"
)

func TestOwnedCLISettlementUsesSecondLocalWindowForTimeout(t *testing.T) {
	calls := 0
	var original context.Context
	if err := settleOwnedCLIWithinWindows(t.Context(), func(ctx context.Context) error {
		calls++
		if calls == 1 {
			original = ctx
			return context.DeadlineExceeded
		}
		if ctx == original || original.Err() == nil || ctx.Err() != nil {
			t.Fatal("settlement did not enter a separate live recovery window")
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("missing recovery deadline")
		}
		return nil
	}); err != nil || calls != 2 {
		t.Fatalf("settlement calls=%d error=%v", calls, err)
	}
}

func TestOwnedCLISettlementDoesNotRetryUnclassifiedFailure(t *testing.T) {
	calls := 0
	failure := errors.New("unclassified local failure")
	err := settleOwnedCLIWithinWindows(t.Context(), func(context.Context) error {
		calls++
		return failure
	})
	if err != failure || calls != 1 {
		t.Fatalf("settlement calls=%d error=%v", calls, err)
	}
}

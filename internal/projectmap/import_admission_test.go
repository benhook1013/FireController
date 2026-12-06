package projectmap

import (
	"context"
	"errors"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestImportHistoryAdmissionCoversReadAndVerifyWithoutRetainingCanceledSlot(t *testing.T) {
	slots := make(chan struct{}, maxImportHistoryInFlight)
	started := make(chan struct{}, cap(slots))
	finished := make(chan error, cap(slots))
	release := make(chan struct{})
	for i := 0; i < cap(slots); i++ {
		go func() {
			_, err := withImportHistoryAdmission(t.Context(), slots, func() (Page[ImportHistorySummary], error) {
				started <- struct{}{}
				<-release // Retained page collection/verification has not yet returned.
				return Page[ImportHistorySummary]{}, nil
			})
			finished <- err
		}()
	}
	defer func() {
		close(release)
		for i := 0; i < cap(slots); i++ {
			if err := <-finished; err != nil {
				t.Error(err)
			}
		}
	}()
	for i := 0; i < cap(slots); i++ {
		<-started
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	refused := func() (Page[ImportHistorySummary], error) {
		t.Error("canceled request started a page read")
		return Page[ImportHistorySummary]{}, nil
	}
	_, err := withImportHistoryAdmission(canceled, slots, refused)
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "overloaded" || len(slots) != cap(slots) {
		t.Fatalf("canceled admission disturbed retained ownership: err=%v held=%d", err, len(slots))
	}
}

func TestImportHistoryAdmissionReleasesAfterReadBeforeReturningToHTTP(t *testing.T) {
	slots := make(chan struct{}, maxImportHistoryInFlight)
	sentinel := unavailable()
	_, err := withImportHistoryAdmission(t.Context(), slots, func() (Page[ImportHistorySummary], error) {
		if len(slots) != 1 {
			t.Fatal("page read and verification did not retain admission")
		}
		return Page[ImportHistorySummary]{}, sentinel
	})
	if err != sentinel || len(slots) != 0 {
		t.Fatalf("handler received an incorrect result or owns admission while responding: err=%v held=%d", err, len(slots))
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = withImportHistoryAdmission(canceled, slots, func() (Page[ImportHistorySummary], error) {
		t.Error("canceled request with immediately available admission started a page read")
		return Page[ImportHistorySummary]{}, nil
	})
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "overloaded" || len(slots) != 0 {
		t.Fatalf("immediate cancel leaked admission: err=%v held=%d", err, len(slots))
	}
}

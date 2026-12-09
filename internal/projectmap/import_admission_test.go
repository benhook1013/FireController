package projectmap

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benhook1013/FireController/internal/apiroutes"

	"github.com/benhook1013/FireController/internal/core"
)

func TestImportHistoryAdmissionCoversReadAndVerifyWithoutRetainingCanceledSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, maxImportHistoryInFlight)
		// Own the fixture slots directly so a faulty waiter cannot strand cleanup.
		for range cap(slots) {
			slots <- struct{}{}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := withImportHistoryAdmission(ctx, slots, func() (Page[ImportHistorySummary], error) {
				t.Error("canceled request started a page read")
				return Page[ImportHistorySummary]{}, nil
			})
			result <- err
		}()
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("admission did not wait while all slots were held")
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "overloaded" || len(slots) != cap(slots) {
				t.Fatalf("canceled admission disturbed retained ownership: err=%v held=%d", err, len(slots))
			}
		default:
			<-slots
			synctest.Wait()
			t.Fatal("canceled admission did not return before the timer while all slots were held")
		}
	})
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

// This parent advertises a cutoff but cannot notify its callers. The
// history-admission timer and explicit cutoff check must be independent.
type importHistoryUnsignaledCutoff struct {
	context.Context
	cutoff time.Time
}

func (c importHistoryUnsignaledCutoff) Deadline() (time.Time, bool) { return c.cutoff, true }

func TestImportHistoryAdmissionHonorsCutoffWithoutParentNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		ctx := importHistoryUnsignaledCutoff{t.Context(), time.Now().Add(time.Second)}
		started := time.Now()
		refused := func() (Page[ImportHistorySummary], error) {
			t.Error("expired admission started a page read")
			return Page[ImportHistorySummary]{}, nil
		}
		_, err := withImportHistoryAdmission(ctx, slots, refused)
		var failure *core.Error
		if !errors.As(err, &failure) || failure.Code != "overloaded" || time.Since(started) != time.Second || ctx.Err() != nil {
			t.Fatalf("admission did not respect independent parent cutoff: %v", err)
		}
		<-slots
		_, err = withImportHistoryAdmission(ctx, slots, refused)
		if !errors.As(err, &failure) || failure.Code != "overloaded" || len(slots) != 0 {
			t.Fatalf("expired cutoff with a free slot was not refused: %v", err)
		}
		_, err = withImportHistoryAdmission(t.Context(), slots, func() (Page[ImportHistorySummary], error) {
			time.Sleep(importHistoryAdmissionTimeout + time.Second)
			if len(slots) != 1 {
				t.Error("read that started before the cutoff lost its admission")
			}
			return Page[ImportHistorySummary]{}, nil
		})
		if err != nil || len(slots) != 0 {
			t.Fatalf("read that started before the cutoff failed: %v", err)
		}
	})
}

func TestImportHistoryAdmissionTimesOutWithEverySlotHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, maxImportHistoryInFlight)
		for range cap(slots) {
			slots <- struct{}{}
		}
		started := time.Now()
		_, err := withImportHistoryAdmission(t.Context(), slots, func() (Page[ImportHistorySummary], error) {
			t.Fatal("saturated admission started the read")
			return Page[ImportHistorySummary]{}, nil
		})
		var failure *core.Error
		if elapsed := time.Since(started); !errors.As(err, &failure) || failure.Code != "overloaded" || elapsed != 2*time.Second || len(slots) != cap(slots) {
			t.Fatalf("saturated admission: err=%v elapsed=%v held=%d", err, elapsed, len(slots))
		}
	})
}

func TestImportHistoryAdmissionRunsQueuedReadWhenSlotOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cutoff := importHistoryUnsignaledCutoff{ctx, time.Now().Add(time.Second)}
		started := make(chan struct{}, 1)
		result := make(chan error, 1)
		go func() {
			_, err := withImportHistoryAdmission(cutoff, slots, func() (Page[ImportHistorySummary], error) {
				if len(slots) != 1 || !time.Now().Before(cutoff.cutoff) {
					t.Error("read was not admitted with a slot before the cutoff")
				}
				started <- struct{}{}
				return Page[ImportHistorySummary]{}, nil
			})
			result <- err
		}()
		synctest.Wait()
		if len(started) != 0 || len(result) != 0 {
			t.Fatal("a queued read did not wait for the held slot")
		}
		<-slots
		synctest.Wait()
		select {
		case err := <-result:
			if err != nil || len(started) != 1 || len(slots) != 0 {
				t.Fatalf("queued read did not run and release its slot: started=%d held=%d err=%v", len(started), len(slots), err)
			}
		default:
			t.Fatal("queued read did not wake when admission became available")
		}
	})
}

// RegisterImportObservingAdmission mounts the real handlers and observes their
// limiter identity without changing how requests are admitted.
func RegisterImportObservingAdmission(mux apiroutes.Registrar, store *core.Store, observe func(chan struct{})) {
	registerImportWithAdmission(mux, store, func(ctx context.Context, slots chan struct{}, read func() (Page[ImportHistorySummary], error)) (Page[ImportHistorySummary], error) {
		observe(slots)
		return withImportHistoryAdmission(ctx, slots, read)
	})
}

type importHistoryObservedErr struct {
	context.Context
	cutoff  time.Time
	observe func() error
}

func (c importHistoryObservedErr) Deadline() (time.Time, bool) { return c.cutoff, !c.cutoff.IsZero() }
func (c importHistoryObservedErr) Err() error                  { return c.observe() }

func TestImportHistoryAdmissionRefusesAfterTakingSlot(t *testing.T) {
	for _, expire := range []bool{false, true} {
		name := "cancellation"
		if expire {
			name = "cutoff"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slots := make(chan struct{}, 1)
				base, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx := importHistoryObservedErr{Context: base}
				if expire {
					ctx.cutoff = time.Now().Add(time.Second)
				}
				checked := false
				ctx.observe = func() error {
					checked = true
					if len(slots) != 1 {
						t.Error("request checked without taking a slot")
					}
					if expire {
						time.Sleep(time.Second)
						return nil
					}
					cancel()
					return base.Err()
				}
				_, err := withImportHistoryAdmission(ctx, slots, func() (Page[ImportHistorySummary], error) {
					t.Error("refused request started its page read")
					return Page[ImportHistorySummary]{}, nil
				})
				var failure *core.Error
				if !checked || !errors.As(err, &failure) || failure.Code != "overloaded" || len(slots) != 0 {
					t.Fatalf("post-acquisition refusal: checked=%t held=%d err=%v", checked, len(slots), err)
				}
			})
		})
	}
}

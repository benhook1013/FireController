package core

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
)

func TestAdminScopeObservesSelectedWorkerForRequestLifetime(t *testing.T) {
	// Keep the idle admission deadline on the virtual clock so scheduler pauses
	// cannot skip registration before the attachment assertion.
	synctest.Test(t, func(t *testing.T) {
		s, reader := workerPresenceFixture(t)
		if _, err := s.DB().ExecContext(t.Context(), "UPDATE credentials SET is_admin=1 WHERE id='credential'"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scope, err := s.AdminScope(presenceRequest(ctx, presenceID(1), strings.Repeat("a", 32)))
		if err != nil || !scope.Administrative() || scope.workerContact != nil {
			t.Fatalf("admin scope changed: administrative=%v contact=%v err=%v", scope.Administrative(), scope.workerContact != nil, err)
		}

		view := presenceRead(t, s, reader, presenceID(1))
		if len(view.Items) != 1 || !view.Items[0].Attached {
			t.Fatalf("contact did not remain attached to the request: %+v", view.Items)
		}
		cancel()
		synctest.Wait()
		if attached := presenceAttached(s); attached != 0 {
			t.Fatalf("contact remained attached after request cancellation: %d", attached)
		}
	})
}

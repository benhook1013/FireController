package mcpadapter

import (
	"errors"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestConnectorRecheckFailureSeparatesBusyFromRevoked(t *testing.T) {
	busy := fmtWrap(core.Fail("overloaded", "busy", 503))
	if d := connectorRecheckFailure(busy, false); d.Code != "overloaded" || d.OutcomeUnknown {
		t.Fatalf("busy read recheck = %+v", d)
	}
	if d := connectorRecheckFailure(core.Fail("storage_unavailable", "x", 500), true); d.Code != "overloaded" || !d.OutcomeUnknown {
		t.Fatalf("storage write recheck = %+v", d)
	}
	for _, err := range []error{core.Fail("unauthorized", "x", 401), errors.New("inactive binding")} {
		if d := connectorRecheckFailure(err, true); d.Code != "connector_access_changed" || !d.OutcomeUnknown {
			t.Fatalf("denied recheck %v = %+v", err, d)
		}
	}
}

type wrapped struct{ err error }

func (w wrapped) Error() string { return w.err.Error() }
func (w wrapped) Unwrap() error { return w.err }

func fmtWrap(err error) error { return wrapped{err} }

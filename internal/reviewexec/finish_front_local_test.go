package reviewexec

import (
	"errors"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

// The final recheck distinguishes a bounded local read refusal from a store
// failure without needing to alter any retained project data.
func TestFinishFrontLocalReadAttribution(t *testing.T) {
	r := Run{ProjectID: "test-project"}
	local := core.Fail("local_read_unavailable", "Local read unavailable.", 503)
	var held *finishFrontLocalRefusal
	if !errors.As(finishFrontReadError(r, local), &held) {
		t.Fatal("bounded local read did not use the guarded hold path")
	}
	shared := errors.New("shared store failure")
	if finishFrontReadError(r, shared) != shared {
		t.Fatal("shared store failure must retain normal fatal handling")
	}
}

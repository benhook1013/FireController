package reviewexec

import "testing"

func TestAutomaticSelectionEvidenceMovementRearmsWithoutUnrelatedEvent(t *testing.T) {
	testSelectionEvidenceProof(t, true)
}

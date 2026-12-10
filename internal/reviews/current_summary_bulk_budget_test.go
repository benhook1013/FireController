//go:build !race

package reviews

import "testing"

// Use the ordinary write deadline at the maximum admitted observation size.
func TestCurrentSummaryBulkObservationReplacementUsesOrdinaryWriteBudget(t *testing.T) {
	checkCurrentSummaryObservationReplacement(t, 100)
}

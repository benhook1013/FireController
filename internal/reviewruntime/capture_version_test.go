package reviewruntime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/benhook1013/FireController/internal/reviewprocess"
)

func TestCaptureExitEnvelopeVersions(t *testing.T) {
	ctx := context.Background()
	store, root := newTestCaptureStore(t)
	for _, tc := range []struct {
		id      string
		version int
		exited  bool
	}{
		{"legacy-v2", 2, false}, {"exited-v3", 3, true},
	} {
		input := captureTestRecord(reviewprocess.Capture{Started: true, Exited: tc.exited})
		ref, err := store.Save(ctx, tc.id, input)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(root, tc.id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Version int
			Capture map[string]json.RawMessage
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		_, hasField := wire.Capture["exited"]
		if wire.Version != tc.version || hasField != tc.exited {
			t.Fatalf("wrong capture envelope version %d, explicit exit field %v", wire.Version, hasField)
		}
		retained, retainedRef, err := store.Read(ctx, tc.id)
		if err != nil || retainedRef != ref || retained.Capture.Exited != tc.exited {
			t.Fatalf("exit proof did not round-trip: %v", err)
		}
	}
	if _, err := store.Save(ctx, "never-started", captureTestRecord(reviewprocess.Capture{Exited: true})); err == nil {
		t.Fatal("retained exit proof for a command that had not started")
	}
}

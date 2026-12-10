package reviewworkspace

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestPruneContinuationRereadsInterruptedEligibility(t *testing.T) {
	for _, interrupted := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(interrupted.Error(), func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for _, in := range []string{"a", "b"} {
				if err := root.Mkdir("review_attempt_"+strings.Repeat(in, 32), 0700); err != nil {
					t.Fatal(err)
				}
			}
			var cursor pruneCursor
			defer cursor.close()
			var first []string
			removed, err := pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, id string) (bool, error) {
				first = append(first, id)
				if len(first) == 1 {
					return false, nil
				}
				return false, interrupted
			})
			if !errors.Is(err, interrupted) || removed != 0 || len(first) != 2 {
				t.Fatalf("interrupted pass: visited=%v removed=%d err=%v", first, removed, err)
			}
			var second []string
			removed, err = pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, id string) (bool, error) {
				second = append(second, id)
				return id == first[1], nil
			})
			if err != nil || removed != 1 || !reflect.DeepEqual(second, first[1:]) {
				t.Fatalf("resumed pass: visited=%v want=%v removed=%d err=%v", second, first[1:], removed, err)
			}
			if _, err := root.Stat(first[0]); err != nil {
				t.Fatalf("protected checkout missing: %v", err)
			}
		})
	}
}

func TestPruneContinuationRetriesExactInterruptedRetiredTree(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, in := range []string{"a", "b"} {
		if err := root.Mkdir(".retired-review_attempt_"+strings.Repeat(in, 32), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var cursor pruneCursor
	defer cursor.close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var first []string
	removed, err := pruneCheckouts(ctx, root, &cursor, func(_ context.Context, id string) (bool, error) {
		first = append(first, id)
		if len(first) == 2 {
			cancel()
			return true, nil
		}
		return false, nil
	})
	if !errors.Is(err, context.Canceled) || removed != 0 || len(first) != 2 {
		t.Fatalf("interrupted pass: visited=%v removed=%d err=%v", first, removed, err)
	}
	var second []string
	removed, err = pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, id string) (bool, error) {
		second = append(second, id)
		return false, nil // authorization must be read again, not carried forward
	})
	if err != nil || removed != 0 || !reflect.DeepEqual(second, first[1:]) {
		t.Fatalf("resumed pass retried the wrong candidates: visited=%v want=%v removed=%d err=%v", second, first[1:], removed, err)
	}
}

func TestPruneContinuationRepeatedPreRenameCancellationYields(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, item := range []string{"a", "b"} {
		if err := root.Mkdir("review_attempt_"+strings.Repeat(item, 32), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var cursor pruneCursor
	defer cursor.close()
	var repeated string
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		removed, err := pruneCheckouts(ctx, root, &cursor, func(_ context.Context, id string) (bool, error) {
			if repeated != "" && id != repeated {
				t.Fatal("first retry was not for the original checkout")
			}
			repeated = id
			cancel()
			return true, nil
		})
		cancel()
		if removed != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-rename cancellation: removed=%d, %v", removed, err)
		}
	}
	var next []string
	_, err = pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, id string) (bool, error) {
		next = append(next, id)
		return false, nil
	})
	if err != nil || len(next) != 1 || next[0] == repeated {
		t.Fatalf("later checkout did not get a turn: %v, %v", next, err)
	}
	if _, err := root.Stat(repeated); err != nil {
		t.Fatal("canceled checkout was modified:", err)
	}
}

package reviewworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestPruneContinuationRereadsInterruptedEligibility(t *testing.T) {
	lookupFailure := errors.New("workspace eligibility lookup failed")
	for _, interrupted := range []error{context.Canceled, context.DeadlineExceeded, lookupFailure} {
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
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			removed, err := pruneCheckouts(ctx, root, &cursor, func(_ context.Context, id string) (bool, error) {
				first = append(first, id)
				if len(first) == 1 {
					return false, nil
				}
				if interrupted == lookupFailure {
					cancel()
				}
				return false, interrupted
			})
			if interrupted == lookupFailure && !errors.Is(err, context.Canceled) {
				t.Fatalf("eligibility failure lost caller cancellation: %v", err)
			}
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

func TestPruneInterruptionPreservesRemovalFailureAndFreshAuthorization(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(fmt.Sprint("already-joined-", joined), func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			id := "review_attempt_" + strings.Repeat("a", 32)
			if err := root.Mkdir(".retired-"+id, 0700); err != nil {
				t.Fatal(err)
			}
			var cursor pruneCursor
			defer cursor.close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			allowed := func(_ context.Context, candidate string) (bool, error) { return candidate == id, nil }
			permission := &os.PathError{Op: "unlink", Path: "fixture", Err: os.ErrPermission}
			removed, err := pruneCheckoutsWithRemoval(ctx, root, &cursor, allowed, func(_ context.Context, _ *os.Root, path string, _ os.FileInfo) error {
				if path != ".retired-"+id {
					t.Fatalf("wrong retired path: %s", path)
				}
				cancel()
				if joined {
					return errors.Join(permission, context.Canceled)
				}
				return permission
			})
			if removed != 0 || !errors.Is(err, os.ErrPermission) || !errors.Is(err, context.Canceled) {
				t.Fatalf("prune lost its cancellation or removal cause: %d, %v", removed, err)
			}
			var retried []string
			removed, err = pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, candidate string) (bool, error) {
				retried = append(retried, candidate)
				return false, nil
			})
			if removed != 0 || err != nil || !reflect.DeepEqual(retried, []string{id}) {
				t.Fatalf("interrupted tree did not get fresh authorization: %v %d %v", retried, removed, err)
			}
			if _, err := root.Stat(".retired-" + id); err != nil {
				t.Fatalf("denied tree was not retained: %v", err)
			}
		})
	}
}

func TestPruneContinuesAfterIndependentDestinationCollision(t *testing.T) {
	for _, mode := range []string{"regular", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for _, name := range []string{"a", "b", "c"} {
				if err := root.Mkdir("review_attempt_"+strings.Repeat(name, 32), 0700); err != nil {
					t.Fatal(err)
				}
			}
			var c pruneCursor
			defer c.close()
			var conflicted string
			removed, err := pruneCheckouts(t.Context(), root, &c, func(_ context.Context, id string) (bool, error) {
				if conflicted == "" {
					conflicted = id
					var err error
					if mode == "symlink" {
						err = root.Symlink("retained-target", ".retired-"+id)
						if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.Errno(1314))) {
							t.Skip("current Windows process cannot create symbolic links")
						}
					} else {
						err = root.WriteFile(".retired-"+id, []byte("retained fixture"), 0600)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				return true, nil
			})
			if removed != 2 || !errors.Is(err, errConflict) {
				t.Fatalf("conflict prevented independent cleanup: %d %v", removed, err)
			}
			if _, err := root.Stat(conflicted); err != nil {
				t.Fatal("conflicting checkout was modified", err)
			}
			if mode == "symlink" {
				if target, err := root.Readlink(".retired-" + conflicted); err != nil || target != "retained-target" {
					t.Fatal("conflicting destination symlink was modified", err)
				}
			} else if data, err := root.ReadFile(".retired-" + conflicted); err != nil || string(data) != "retained fixture" {
				t.Fatal("conflicting destination was modified", err)
			}
		})
	}
}

func TestPruneYieldsAfterRetryOfOrdinaryCheckoutRetirementTimesOut(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"a", "b"} {
		if err := root.Mkdir("review_attempt_"+strings.Repeat(name, 32), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var c pruneCursor
	defer c.close()
	var interrupted string
	for pass := range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		var consulted []string
		removed, err := pruneCheckoutsWithRemoval(ctx, root, &c, func(_ context.Context, id string) (bool, error) {
			consulted = append(consulted, id)
			return true, nil
		}, func(_ context.Context, _ *os.Root, path string, _ os.FileInfo) error {
			if pass == 0 {
				interrupted = strings.TrimPrefix(path, ".retired-")
			} else if path != ".retired-"+interrupted {
				t.Fatalf("retry did not target the original retired checkout: %s", path)
			}
			cancel()
			return context.Canceled
		})
		cancel()
		if removed != 0 || !errors.Is(err, context.Canceled) || !reflect.DeepEqual(consulted, []string{interrupted}) {
			t.Fatalf("pass %d did not check the interrupted checkout exactly once: %v %d %v", pass, consulted, removed, err)
		}
	}
	removed, err := pruneCheckouts(t.Context(), root, &c, func(_ context.Context, id string) (bool, error) {
		if id == interrupted {
			t.Fatal("rediscovered twice-interrupted retirement before the ordinary scan got a turn")
		}
		return true, nil
	})
	if removed != 1 || err != nil {
		t.Fatalf("ordinary checkout did not get a turn: %d %v", removed, err)
	}
	if _, err := root.Stat(".retired-" + interrupted); err != nil {
		t.Fatal("interrupted tree was not retained for the next sweep", err)
	}
	var consulted []string
	removed, err = pruneCheckouts(t.Context(), root, &c, func(_ context.Context, id string) (bool, error) {
		consulted = append(consulted, id)
		return true, nil
	})
	if removed != 1 || err != nil || !reflect.DeepEqual(consulted, []string{interrupted}) {
		t.Fatalf("next sweep did not reauthorize and remove the interrupted checkout: %v %d %v", consulted, removed, err)
	}
	if _, err := root.Stat(".retired-" + interrupted); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("interrupted tree survived the next successful sweep", err)
	}
}

func TestPruneContinuationRetainsRetiredExhaustionUntilSweepEnds(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for i := range 17 {
		if err := root.Mkdir(fmt.Sprintf("review_attempt_%032x", i), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var c pruneCursor
	defer c.close()
	allow := func(context.Context, string) (bool, error) { return true, nil }
	if n, err := pruneCheckouts(t.Context(), root, &c, allow); n != 16 || err != nil {
		t.Fatalf("first ordinary batch: %d %v", n, err)
	}
	if retired := c.scans[0]; !retired.atEnd || retired.dir != nil {
		t.Fatal("retired traversal did not remember exhaustion without a descriptor")
	}
	if n, err := pruneCheckouts(t.Context(), root, &c, allow); n != 1 || err != nil {
		t.Fatalf("ordinary continuation: %d %v", n, err)
	}
	if c.scans[0].atEnd {
		t.Fatal("completed sweep did not rearm the retired traversal")
	}
}

func TestPruneContinuationBudgetsIndependentDestinationCollisions(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for i := range 17 {
		id := fmt.Sprintf("review_attempt_%032x", i)
		if err := root.Mkdir(id, 0700); err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(".retired-"+id, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var c pruneCursor
	defer c.close()
	seen := make(map[string]int)
	allow := func(_ context.Context, id string) (bool, error) { seen[id]++; return true, nil }
	// Both traversals count names against the shared scan budget. The retired
	// traversal sees all 34 names; of the first 30 names in the ordinary
	// traversal, at least 13 are candidates, in filesystem-dependent order.
	// The 16-attempt limit still caps the batch regardless of that order.
	if n, err := pruneCheckouts(t.Context(), root, &c, allow); n != 0 || !errors.Is(err, errConflict) || len(seen) < 13 || len(seen) > 16 {
		t.Fatalf("first collision batch: %d %v, consulted %d", n, err, len(seen))
	}
	if n, err := pruneCheckouts(t.Context(), root, &c, allow); n != 0 || !errors.Is(err, errConflict) || len(seen) != 17 {
		t.Fatalf("collision continuation: %d %v, consulted %d", n, err, len(seen))
	}
	for id, checks := range seen {
		if checks != 1 {
			t.Fatalf("candidate %s checked %d times in one sweep", id, checks)
		}
	}
}

func TestPruneRootRequiresTheConfiguredDirectoryIdentity(t *testing.T) {
	owned := t.TempDir()
	expected, err := os.Stat(owned)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{owned, t.TempDir()} {
		root, err := os.OpenRoot(candidate)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		err = verifyPruneRootIdentity(root, expected)
		if candidate == owned && err != nil || candidate != owned && !errors.Is(err, errVerification) {
			t.Fatalf("unexpected result for owned=%v: %v", candidate == owned, err)
		}
	}
}

func TestCheckoutRootAdmissionMatchesOpenedDirectory(t *testing.T) {
	manager := t.TempDir()
	if err := os.Mkdir(filepath.Join(manager, "workspaces"), 0700); err != nil {
		t.Fatal(err)
	}
	identity, err := captureCheckoutRootIdentity(manager)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(filepath.Join(manager, "workspaces"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := verifyPruneRootIdentity(root, identity); err != nil {
		t.Fatal(err)
	}
}

func TestPruneContinuesAfterOnlyProvenUnchangedRenameFailure(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "uncertain destination"}[changed], func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for _, letter := range []string{"a", "b"} {
				if err := root.Mkdir("review_attempt_"+strings.Repeat(letter, 32), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var cursor pruneCursor
			defer cursor.close()
			failure := errors.New("synthetic rename failure")
			var kept string
			removed, err := pruneCheckoutsWithOperations(t.Context(), root, &cursor, func(context.Context, string) (bool, error) { return true, nil },
				func(name, retired string) error {
					if kept == "" {
						kept = name
						if changed {
							if e := root.Mkdir(retired, 0o700); e != nil {
								t.Fatal(e)
							}
						}
						return failure
					}
					return root.Rename(name, retired)
				}, removeRetiredTree)
			if _, e := root.Stat(kept); e != nil {
				t.Fatal("failed rename candidate was changed", e)
			}
			if changed {
				if removed != 0 || !errors.Is(err, errVerification) || !errors.Is(err, failure) {
					t.Fatal("uncertain rename did not stop", removed, err)
				}
			} else {
				var cleanup checkoutCleanupError
				if removed != 1 || !errors.As(err, &cleanup) || !errors.Is(err, failure) {
					t.Fatal("independent checkout did not get a turn", removed, err)
				}
			}
		})
	}
}

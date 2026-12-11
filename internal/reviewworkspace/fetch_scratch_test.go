package reviewworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func scratchFixture(t *testing.T) scratchFetchPlan {
	t.Helper()
	// Resolve only the test-owned root, not production ownership checks.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scratchRoot := filepath.Join(root, "scratch")
	objects := filepath.Join(root, "stable", "objects")
	packDir := filepath.Join(objects, "pack")
	for _, dir := range []string{scratchRoot, packDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return scratchFetchPlan{
		scratchRoot: scratchRoot, frozenObjects: objects, packDir: packDir,
		repository: "owner/repo", candidateSHA: strings.Repeat("a", 40), baseSHA: strings.Repeat("b", 40),
		priorCandidate: strings.Repeat("c", 40), priorBase: strings.Repeat("d", 40),
		maxPackBytes: 64 << 20,
	}
}

func scratchFakeCommand(t *testing.T, d string, p scratchFetchPlan, token string, args []string) (string, scratchFetchCompletion, error) {
	t.Helper()
	if filepath.Dir(d) != p.scratchRoot || d == p.packDir {
		t.Fatal("fake command received an unowned working directory")
	}
	if args[0] == "init" {
		if len(args) != 5 || args[4] != d || token != "" {
			t.Fatal("unexpected private initializer")
		}
		return "", scratchFetchCompleted, os.MkdirAll(filepath.Join(d, "objects", "info"), 0o700)
	}
	if args[0] != "--git-dir="+d || args[1] != "fetch" && token != "" {
		t.Fatal("command escaped scratch or received a credential unnecessarily")
	}
	if args[1] == "update-ref" {
		alternate, err := os.ReadFile(filepath.Join(d, "objects", "info", "alternates"))
		if err != nil || string(alternate) != filepath.ToSlash(p.frozenObjects)+"\n" {
			t.Fatal("warm pins must see the frozen alternate first")
		}
		var want string
		switch args[2] {
		case "refs/firecontroller/cache/candidate":
			want = p.priorCandidate
		case "refs/firecontroller/cache/base":
			want = p.priorBase
		}
		if want == "" || args[3] != want {
			t.Fatal("unexpected warm pin")
		}
	}
	switch args[len(args)-1] {
	case "--is-bare-repository":
		return "true", scratchFetchCompleted, nil
	case "--is-shallow-repository":
		return "false", scratchFetchCompleted, nil
	case p.candidateSHA + "^{commit}":
		return p.candidateSHA, scratchFetchCompleted, nil
	case p.baseSHA + "^{commit}":
		return p.baseSHA, scratchFetchCompleted, nil
	default:
		return "", scratchFetchCompleted, nil
	}
}

func TestFetchScratchSequencesSealedPairsAndPins(t *testing.T) {
	p := scratchFixture(t)
	var stages []string
	var scratch, sealed string
	steps := scratchFetchSteps{
		run: func(_ context.Context, d, token string, args ...string) (string, scratchFetchCompletion, error) {
			scratch = d
			if args[0] == "init" {
				info, err := os.Stat(filepath.Join(d, "objects", "pack"))
				if err != nil || !info.IsDir() {
					t.Fatalf("pack directory must exist before Git starts: %v", err)
				}
				stages = append(stages, "init")
			} else {
				stage := args[1]
				if stage == "update-ref" {
					stage += " " + args[2]
				}
				stages = append(stages, stage)
				if args[1] == "fetch" {
					wantTail := []string{
						"--negotiation-tip=" + p.priorCandidate, "--negotiation-tip=" + p.priorBase,
						"--", "https://github.com/" + p.repository + ".git", p.candidateSHA, p.baseSHA,
					}
					if token != "fixture-token" || len(args) < 2+len(wantTail) ||
						!reflect.DeepEqual(args[len(args)-len(wantTail):], wantTail) {
						t.Fatal("fake fetch lost its warm negotiation tips or pinned comparison")
					}
				}
			}
			return scratchFakeCommand(t, d, p, token, args)
		},
		seal: func(_ context.Context, from *os.Root, to string) ([]scratchPackPair, error) {
			stages = append(stages, "sealed and verified")
			sealed = to
			if from.Name() != filepath.Join(scratch, "objects", "pack") || to == scratch || filepath.Dir(to) != p.scratchRoot {
				t.Fatal("copy verification did not isolate source and destination")
			}
			return []scratchPackPair{{filepath.Join(sealed, "pack-test.pack"), filepath.Join(sealed, "pack-test.idx")}}, nil
		},
		publish: func(ctx context.Context, target, pack, index string, limit int64, verify func(context.Context, string, string) error) error {
			stages = append(stages, "publish")
			if target != p.packDir || limit != p.maxPackBytes || filepath.Dir(pack) != sealed || filepath.Dir(index) != sealed {
				t.Fatal("publisher did not receive sealed paths and the intended stable destination")
			}
			return verify(ctx, pack, index)
		},
		verifyPair: func(context.Context, string, string) error {
			stages = append(stages, "publisher reverify")
			return nil
		},
		verifyExact: func(_ context.Context, candidate, base string) error {
			stages = append(stages, "verify exact stable closure")
			if candidate != p.candidateSHA || base != p.baseSHA {
				t.Fatal("stable check lost the pinned comparison")
			}
			return nil
		},
		updatePins: func(_ context.Context, candidate, base string) error {
			stages = append(stages, "update stable pins")
			if candidate != p.candidateSHA || base != p.baseSHA {
				t.Fatal("published wrong stable pins")
			}
			return nil
		},
	}
	if err := provisionFetchScratch(t.Context(), p, "fixture-token", steps); err != nil {
		t.Fatal(err)
	}
	want := []string{"init", "update-ref refs/firecontroller/cache/candidate", "update-ref refs/firecontroller/cache/base", "fetch", "rev-parse", "rev-parse", "rev-parse", "rev-parse", "rev-list", "sealed and verified", "publish", "publisher reverify", "verify exact stable closure", "update stable pins"}
	if !reflect.DeepEqual(stages, want) {
		t.Fatalf("unexpected sequence: %v", stages)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal("completed direct invocation is not a disposal proof")
	}
}

func TestFetchScratchQuarantinesUnknownFailedAndExpiredInvocations(t *testing.T) {
	p := scratchFixture(t)
	seen := map[string]bool{}
	for _, mode := range []string{"unknown", "error", "expired"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var failedScratch string
			unreachable := func() error { t.Fatal("unproved output reached a downstream step"); return nil }
			steps := scratchFetchSteps{
				run: func(_ context.Context, d, token string, args ...string) (string, scratchFetchCompletion, error) {
					if len(args) < 2 || args[1] != "fetch" {
						return scratchFakeCommand(t, d, p, token, args)
					}
					failedScratch = d
					switch mode {
					case "error":
						return "", scratchFetchCompleted, errors.New("synthetic private failure")
					case "expired":
						cancel()
						return "", scratchFetchCompleted, nil
					default:
						return "", scratchFetchUnknown, nil
					}
				},
				seal: func(context.Context, *os.Root, string) ([]scratchPackPair, error) { return nil, unreachable() },
				publish: func(context.Context, string, string, string, int64, func(context.Context, string, string) error) error {
					return unreachable()
				},
				verifyPair:  func(context.Context, string, string) error { return unreachable() },
				verifyExact: func(context.Context, string, string) error { return unreachable() },
				updatePins:  func(context.Context, string, string) error { return unreachable() },
			}
			err := provisionFetchScratch(ctx, p, "fixture-token", steps)
			if !errors.Is(err, errMaterialize) || mode == "expired" && !errors.Is(err, context.Canceled) {
				t.Fatalf("bad failed-fetch outcome: %v", err)
			}
			if failedScratch == "" || seen[failedScratch] {
				t.Fatal("failed attempt reused a scratch path")
			}
			seen[failedScratch] = true
			if _, err = os.Stat(failedScratch); err != nil {
				t.Fatal("failed invocation did not retain its scratch")
			}
			if stable, err := os.ReadDir(p.packDir); err != nil || len(stable) != 0 {
				t.Fatal("failed invocation modified stable objects")
			}
		})
	}
}

func TestFetchScratchDoesNotPublishSourcePathsOrPinBeforeExactClosure(t *testing.T) {
	for _, wrongSource := range []bool{true, false} {
		p := scratchFixture(t)
		published := false
		steps := scratchFetchSteps{
			run: func(_ context.Context, d, token string, args ...string) (string, scratchFetchCompletion, error) {
				return scratchFakeCommand(t, d, p, token, args)
			},
			seal: func(_ context.Context, source *os.Root, sealed string) ([]scratchPackPair, error) {
				pairs := []scratchPackPair{{filepath.Join(sealed, "data.pack"), filepath.Join(sealed, "data.idx")}}
				if wrongSource {
					pairs = append(pairs, scratchPackPair{filepath.Join(source.Name(), "later.pack"), filepath.Join(source.Name(), "later.idx")})
				}
				return pairs, nil
			},
			publish: func(context.Context, string, string, string, int64, func(context.Context, string, string) error) error {
				published = true
				return nil
			},
			verifyPair:  func(context.Context, string, string) error { return nil },
			verifyExact: func(context.Context, string, string) error { return errVerification },
			updatePins: func(context.Context, string, string) error {
				t.Fatal("unverified closure reached stable pins")
				return nil
			},
		}
		if err := provisionFetchScratch(t.Context(), p, "", steps); !errors.Is(err, errVerification) || published == wrongSource {
			t.Fatalf("unexpected proof failure: wrongSource=%v publish=%v err=%v", wrongSource, published, err)
		}
	}
}

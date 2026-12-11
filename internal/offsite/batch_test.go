package offsite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func batchFixture(t *testing.T) (*fixture, BatchConfig, []Config, []transport) {
	f := newFixture(t)
	f.bundle(t)
	root := t.TempDir()
	b := BatchConfig{Version: 1, MinFreeBytes: 1, StateDir: filepath.Join(root, "batch"), Configs: []string{filepath.Join(root, "a.json"), filepath.Join(root, "b.json"), filepath.Join(root, "c.json")}}
	cs := []Config{f.c, f.c, f.c}
	ts := []transport{memory(), memory(), memory()}
	for i := range cs {
		cs[i].StateDir = filepath.Join(root, string(rune('a'+i)))
		cs[i].Remote = "cloud:" + string(rune('a'+i))
	}
	return f, b, cs, ts
}
func TestBatchSharedArchiveKeepsIndependentVerification(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	ts[1].(*memoryTransport).corruptDownload = true
	got, err := pushBatch(context.Background(), b, cs, ts)
	if err == nil || len(got.Destinations) != 3 || got.Destinations[0].Reason != "" || got.Destinations[1].Reason == "" || got.Destinations[2].Reason != "" {
		t.Fatalf("%+v %v", got, err)
	}
	load := func(c Config) Status {
		st, err := readState(c)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	a, z, pending := load(cs[0]), load(cs[2]), load(cs[1])
	if a.LastSuccess == nil || z.LastSuccess == nil || *a.LastSuccess != *z.LastSuccess || pending.Pending == nil || pending.LastSuccess != nil {
		t.Fatal("destination independence lost")
	}
	// Batch cleanup must not destroy a failed provider's hardlinked spool.
	if _, err := os.Stat(filepath.Join(cs[1].StateDir, "pending.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.StateDir, "work")); !os.IsNotExist(err) {
		t.Fatal("batch workspace retained", err)
	}
	ts[1].(*memoryTransport).corruptDownload = false
	if err := os.RemoveAll(cs[1].SourceRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := push(context.Background(), cs[1], ts[1]); err != nil {
		t.Fatal("pending cannot resume without source", err)
	}
}
func TestBatchHardlinkReferenceIsolation(t *testing.T) {
	f := newFixture(t)
	s := f.bundle(t)
	work := t.TempDir()
	p := &batchPreparation{work: work}
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	r, err := p.linkArchive(t.Context(), s, a, f.c)
	if err != nil {
		t.Fatal(err)
	}
	// Source removal demonstrates preparation is reused, not packed again.
	if err := os.RemoveAll(s.Path); err != nil {
		t.Fatal(err)
	}
	rr, err := p.linkArchive(t.Context(), s, b, f.c)
	if err != nil || r != rr {
		t.Fatal(err)
	}
	ai, _ := os.Stat(a)
	bi, _ := os.Stat(b)
	if !os.SameFile(ai, bi) {
		t.Fatal("archive copied instead of linked")
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(work); err != nil {
		t.Fatal(err)
	}
	h, n, err := fileHash(t.Context(), b, f.c.MaxBundleBytes)
	if err != nil || h != r.ArchiveSHA256 || n != r.ArchiveBytes {
		t.Fatal("reference cleanup removed pending", err)
	}
}
func TestBatchRejectsOverlapsAndDuplicateDestinations(t *testing.T) {
	for _, variant := range []string{"source", "state", "duplicate", "limit"} {
		t.Run(variant, func(t *testing.T) {
			_, b, cs, ts := batchFixture(t)
			switch variant {
			case "source":
				b.StateDir = cs[0].SourceRoot
			case "state":
				b.StateDir = cs[0].StateDir
			case "duplicate":
				cs[1].Remote = cs[0].Remote
			case "limit":
				cs[1].MaxBundleBytes++
			}
			if _, err := pushBatch(t.Context(), b, cs, ts); err == nil {
				t.Fatal("unsafe batch admitted")
			}
			for _, tr := range ts {
				if len(tr.(*memoryTransport).puts) != 0 {
					t.Fatal("remote effect before validation")
				}
			}
		})
	}
}

type batchHeadroomTransportSpy struct {
	calls []string
}

func (s *batchHeadroomTransportSpy) read(context.Context, string) ([]byte, error) {
	s.calls = append(s.calls, "read")
	return nil, notFound
}

func (s *batchHeadroomTransportSpy) put(context.Context, string, string) error {
	s.calls = append(s.calls, "put")
	return nil
}

func (s *batchHeadroomTransportSpy) get(context.Context, string, string, ...int64) error {
	s.calls = append(s.calls, "get")
	return notFound
}

func (s *batchHeadroomTransportSpy) remove(context.Context, string) error {
	s.calls = append(s.calls, "remove")
	return nil
}

func (s *batchHeadroomTransportSpy) archiveAbsent(context.Context, string) (bool, error) {
	s.calls = append(s.calls, "archiveAbsent")
	return true, nil
}

func (s *batchHeadroomTransportSpy) receiptAbsent(context.Context, string) (bool, error) {
	s.calls = append(s.calls, "receiptAbsent")
	return true, nil
}

func TestBatchHeadroomRefusesBeforeRemoteEffects(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	spy := &batchHeadroomTransportSpy{}
	for i := range ts {
		ts[i] = spy
	}
	b.MinFreeBytes = 100
	_, err := pushBatchWithSpace(t.Context(), b, cs, ts, func(string) (uint64, error) { return 99, nil })
	wantCode(t, err, "offsite_storage_headroom")
	if len(spy.calls) != 0 {
		t.Fatalf("headroom refusal consulted a provider: %v", spy.calls)
	}
}
func TestBatchBusyDoesNotReclaimActiveWorkspace(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	if err := privateDir(b.StateDir, true); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(b.StateDir, "batch.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := lock(f); err != nil {
		t.Fatal(err)
	}
	work, err := prepareWork(canonicalBatchWorkspaceOwner(b, cs))
	if err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(work, "active")
	if err := os.WriteFile(sentinel, []byte("active-owner"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = pushBatch(t.Context(), b, cs, ts)
	wantCode(t, err, "offsite_busy")
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "active-owner" {
		t.Fatal("active workspace changed on refusal", err)
	}
}
func TestBatchRejectsCredentialAndExecutableOverlap(t *testing.T) {
	for _, field := range []string{"credential", "executable"} {
		t.Run(field, func(t *testing.T) {
			_, b, cs, ts := batchFixture(t)
			p := filepath.Join(b.StateDir, "work", "valuable")
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			if field == "credential" {
				cs[1].RcloneConfig = p
			} else {
				cs[1].RcloneBinary = p
			}
			_, err := pushBatch(t.Context(), b, cs, ts)
			wantCode(t, err, "offsite_configuration_invalid")
			if got, err := os.ReadFile(p); err != nil || string(got) != "keep" {
				t.Fatal("protected input removed", err)
			}
		})
	}
}

func TestBatchRejectsAllCrossProviderProtectedInputs(t *testing.T) {
	for _, kind := range []string{"provider-config", "credential", "executable", "batch-config"} {
		t.Run(kind, func(t *testing.T) {
			_, b, cs, ts := batchFixture(t)
			if err := privateDir(cs[0].StateDir, true); err != nil {
				t.Fatal(err)
			}
			work, err := prepareWork(cs[0])
			if err != nil {
				t.Fatal(err)
			}
			protected := filepath.Join(work, "protected-input")
			if err := os.WriteFile(protected, []byte("preserve exactly"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "provider-config":
				b.Configs[1] = protected
			case "credential":
				cs[1].RcloneConfig = protected
			case "executable":
				cs[2].RcloneBinary = protected
			case "batch-config":
				b.configPath = protected
			}
			// The workspace has a fully valid marker: without the cross-product guard,
			// first provider startup would recursively reclaim the protected input.
			_, err = pushBatch(t.Context(), b, cs, ts)
			wantCode(t, err, "offsite_configuration_invalid")
			got, err := os.ReadFile(protected)
			if err != nil || string(got) != "preserve exactly" {
				t.Fatal("cross-provider input removed", err)
			}
			if _, err := os.Stat(filepath.Join(work, ".owner")); err != nil {
				t.Fatal("owned workspace changed", err)
			}
			for _, tr := range ts {
				if len(tr.(*memoryTransport).puts) != 0 {
					t.Fatal("provider effect before validation")
				}
			}
		})
	}
}

func TestBatchPathContainmentAndLeaseInputs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	volumeRoot := filepath.VolumeName(root) + string(filepath.Separator)
	if !pathsOverlap(volumeRoot, root) || !pathsOverlap(root, volumeRoot) || pathsOverlap(filepath.Join(root, "state"), filepath.Join(root, "states")) {
		t.Fatal("root or path-component containment is incorrect")
	}
	upper := filepath.Join(root, "CaseVariant")
	if err := os.Mkdir(upper, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "casevariant")
	if fi, err := os.Stat(alias); err == nil && fi.IsDir() {
		if !pathsOverlap(upper, filepath.Join(alias, "work", "protected")) {
			t.Fatal("existing case alias did not preserve containment of new descendant")
		}
	}
	_, b, cs, ts := batchFixture(t)
	b.PhaseLease = cs[1].RcloneConfig
	_, err = pushBatch(t.Context(), b, cs, ts)
	wantCode(t, err, "offsite_configuration_invalid")
	if _, err := os.Stat(b.StateDir); !os.IsNotExist(err) {
		t.Fatal("invalid batch setup created mutable state")
	}
}

func TestBatchUncreatedPathsCannotClaimCaseAliases(t *testing.T) {
	root := t.TempDir()
	for _, check := range []struct {
		first, second string
		overlap       bool
	}{
		{"Provider", "provider", true},
		{"Provider", filepath.Join("provider", "child"), true},
		{"Provider", "provider-old", false},
		{"Other", "provider", false},
		{"Keeper", "keeper", true},
	} {
		a, b := filepath.Join(root, check.first), filepath.Join(root, check.second)
		if pathsOverlap(a, b) != check.overlap || pathsOverlap(b, a) != check.overlap {
			t.Fatalf("uncreated paths %q/%q: want overlap=%v", check.first, check.second, check.overlap)
		}
	}
	a, b := filepath.Join(root, "Provisioned"), filepath.Join(root, "provisioned")
	if err := os.Mkdir(a, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b, 0o700); os.IsExist(err) {
		return
	} else if err != nil {
		t.Fatal(err)
	}
	if pathsOverlap(filepath.Join(a, "Outer"), filepath.Join(b, "outer")) {
		t.Fatal("distinct provisioned parents incorrectly collided")
	}
}

// An earlier local preparation failure can leave an archive name inaccessible
// to cleanup. An independent retry must not reuse that name.
func TestBatchArchivePreparationIgnoresAbandonedName(t *testing.T) {
	f := newFixture(t)
	s := f.bundle(t)
	work := t.TempDir()
	old := filepath.Join(work, "shared.tar.gz")
	if err := os.WriteFile(old, []byte("abandoned attempt"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &batchPreparation{work: work}
	dest := filepath.Join(t.TempDir(), "pending.tar.gz")
	r, err := p.linkArchive(t.Context(), s, dest, f.c)
	if err != nil {
		t.Fatal("independent preparation was poisoned", err)
	}
	if first, err := os.ReadFile(old); err != nil || string(first) != "abandoned attempt" {
		t.Fatal("independent preparation modified another attempt's data", err)
	}
	hash, n, err := fileHash(t.Context(), dest, f.c.MaxBundleBytes)
	if err != nil || hash != r.ArchiveSHA256 || n != r.ArchiveBytes {
		t.Fatal("linked archive is not the verified new attempt", err)
	}
}

func TestBatchReclaimsInterruptedWorkspaceBeforeHeadroom(t *testing.T) {
	for _, share := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared_volume=%v", share), func(t *testing.T) {
			testBatchReclaimsInterruptedWorkspace(t, share)
		})
	}
}

func testBatchReclaimsInterruptedWorkspace(t *testing.T, share bool) {
	_, b, cs, ts := batchFixture(t)
	b.MinFreeBytes = 100
	for _, c := range []Config{canonicalBatchWorkspaceOwner(b, cs), cs[1]} {
		if err := privateDir(c.StateDir, true); err != nil {
			t.Fatal(err)
		}
		work, err := prepareWork(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "old.inspection"), []byte("interrupted"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	space := func(path string) (uint64, error) {
		if share && path == b.StateDir {
			if _, err := os.Lstat(filepath.Join(cs[1].StateDir, "work", "old.inspection")); err == nil {
				return 99, nil
			} else if !os.IsNotExist(err) {
				return 0, err
			}
		}
		_, err := os.Lstat(filepath.Join(path, "work", "old.inspection"))
		if err == nil {
			return 99, nil
		}
		if !os.IsNotExist(err) {
			return 0, err
		}
		return ^uint64(0), nil
	}
	got, err := pushBatchWithSpace(t.Context(), b, cs, ts, space)
	if err != nil || len(got.Destinations) != 3 {
		t.Fatal(got, err)
	}
	for i, tr := range ts {
		if len(tr.(*memoryTransport).puts) == 0 {
			t.Fatalf("destination %d did not proceed after recovery", i)
		}
	}
}

func TestBatchArchiveAdmissionUsesConfiguredProbe(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	b.MinFreeBytes = 100
	var archiveProbe bool
	got, err := pushBatchWithSpace(t.Context(), b, cs, ts, func(path string) (uint64, error) {
		if path == filepath.Join(b.StateDir, "work") {
			archiveProbe = true
			return 100, nil // startup floor met; archive bound is not
		}
		return ^uint64(0), nil
	})
	wantCode(t, err, "offsite_batch_failed")
	if !archiveProbe || len(got.Destinations) != len(cs) {
		t.Fatalf("archive preparation did not measure injected space: %+v", got)
	}
	for i, tr := range ts {
		if len(tr.(*memoryTransport).puts) != 0 || got.Destinations[i].Reason != "offsite_storage_headroom" {
			t.Fatalf("archive proceeded without admitted headroom: %+v", got.Destinations[i])
		}
	}
}

func TestBatchHeadroomPreservesPreparationCustody(t *testing.T) {
	for _, name := range []string{"uncommitted", "pending", "unknown", "wrong_binding", "active"} {
		t.Run(name, func(t *testing.T) {
			f, b, cs, ts := batchFixture(t)
			c := cs[0]
			b.MinFreeBytes = 100
			owner := canonicalBatchWorkspaceOwner(b, cs)
			for _, dir := range []string{b.StateDir, c.StateDir} {
				if err := privateDir(dir, true); err != nil {
					t.Fatal(err)
				}
			}
			work, err := prepareWork(owner)
			if err != nil {
				t.Fatal(err)
			}
			shared := filepath.Join(work, "archive.tar.gz")
			bundle, err := newest(t.Context(), f.c)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := pack(t.Context(), bundle.Path, shared, c)
			if err != nil {
				t.Fatal(err)
			}
			prepared := filepath.Join(c.StateDir, "prepare.tar.gz")
			if err := os.Link(shared, prepared); err != nil {
				t.Fatal(err)
			}
			if name != "unknown" {
				s := state(t, c)
				s.LastAttempt = &Attempt{State: "running", StartedAt: receipt.SnapshotFinishedAt}
				if name == "pending" {
					s.Pending = &receipt
				}
				if name == "wrong_binding" {
					s.Binding = "unrelated"
				}
				if err := writeJSON(filepath.Join(c.StateDir, "offsite.json"), s); err != nil {
					t.Fatal(err)
				}
			}
			if name == "active" {
				s, err := lockSession(c)
				if err != nil {
					t.Fatal(err)
				}
				defer s.close()
			}
			_, err = pushBatchWithSpace(t.Context(), b, cs, ts, func(path string) (uint64, error) {
				if path == b.StateDir {
					if _, err := os.Lstat(prepared); err == nil {
						return 99, nil
					} else if !os.IsNotExist(err) {
						return 0, err
					}
				}
				return ^uint64(0), nil
			})
			if name == "uncommitted" {
				if err != nil {
					t.Fatal(err)
				}
				if len(ts[0].(*memoryTransport).puts) == 0 {
					t.Fatal("no upload after owned hard link was reclaimed")
				}
				return
			}
			wantCode(t, err, "offsite_storage_headroom")
			if got, n, err := fileHash(t.Context(), prepared, c.MaxBundleBytes); err != nil || got != receipt.ArchiveSHA256 || n != receipt.ArchiveBytes {
				t.Fatalf("protected preparation changed: %s %d %v", got, n, err)
			}
			for _, tr := range ts {
				if len(tr.(*memoryTransport).puts) != 0 {
					t.Fatal("pressure refusal performed remote work")
				}
			}
		})
	}
}

func TestBatchRejectsCredentialFileAliasForSameRemote(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	files := t.TempDir()
	config := filepath.Join(files, "rclone.conf")
	alias := filepath.Join(files, "alias.conf")
	if err := os.WriteFile(config, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(config, alias); err != nil {
		t.Fatal(err)
	}
	cs[0].RcloneConfig, cs[1].RcloneConfig = config, alias
	cs[1].Remote = cs[0].Remote
	_, err := pushBatch(t.Context(), b, cs, ts)
	wantCode(t, err, "offsite_configuration_invalid")
	if _, err := os.Lstat(b.StateDir); !os.IsNotExist(err) {
		t.Fatal("alias failure created batch state", err)
	}
	cs[1].Remote = "another:backup"
	if err := validateBatchConfiguration(b, cs); err != nil {
		t.Fatal("a distinct selector may share the file", err)
	}
}

type finalUploadCancellation struct {
	transport
	cancel context.CancelFunc
	t      *testing.T
}

func (r finalUploadCancellation) put(ctx context.Context, _, _ string) error {
	r.cancel()
	if ctx.Err() == nil {
		r.t.Error("upload context did not inherit batch cancellation")
		return failure("offsite_transport_failed")
	}
	return failure("offsite_cancelled")
}

func TestBatchCancellationAtLastDestination(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ts[2] = finalUploadCancellation{transport: ts[2], cancel: cancel, t: t}
	got, err := pushBatch(ctx, b, cs, ts)
	wantCode(t, err, "offsite_cancelled")
	if len(got.Destinations) != 3 || got.Destinations[0].Reason != "" || got.Destinations[1].Reason != "" || got.Destinations[2].Reason != "offsite_cancelled" {
		t.Fatal(got)
	}
	if s := state(t, cs[2]); s.Pending == nil || s.LastSuccess != nil {
		t.Fatal("cancellation did not preserve retryable pending transfer")
	}
}

func TestBatchPressureReclaimsOnlyVerifiedCompletedSpool(t *testing.T) {
	for _, match := range []bool{true, false} {
		t.Run(fmt.Sprintf("exact_receipt=%v", match), func(t *testing.T) {
			_, b, configs, transports := batchFixture(t)
			c := configs[0]
			if _, err := push(t.Context(), c, transports[0]); err != nil {
				t.Fatal(err)
			}
			state, err := readState(c)
			if err != nil || state.Pending != nil || state.LastSuccess == nil {
				t.Fatalf("fixture has no verified success: %v %+v", err, state)
			}
			key := (&session{c: c}).object(*state.LastSuccess, "archive.tar.gz")
			body, err := transports[0].read(t.Context(), key)
			if err != nil || len(body) == 0 {
				t.Fatal("missing completed archive", err)
			}
			if !match {
				body[0] ^= 1
			}
			path := filepath.Join(c.StateDir, "pending.tar.gz")
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			b.MinFreeBytes = 100
			space := func(string) (uint64, error) {
				if _, err := os.Lstat(path); err == nil {
					return 99, nil
				} else if !os.IsNotExist(err) {
					return 0, err
				}
				return ^uint64(0), nil
			}
			got, err := pushBatchWithSpace(t.Context(), b, configs, transports, space)
			if !match {
				wantCode(t, err, "offsite_storage_headroom")
				if retained, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(retained, body) {
					t.Fatal("unproven spool was modified or removed", readErr)
				}
				if len(got.Destinations) != 0 {
					t.Fatal("unproven spool admitted batch work")
				}
				return
			}
			if err != nil || len(got.Destinations) != len(configs) {
				t.Fatalf("verified spool did not unblock batch: %+v %v", got, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("verified completed spool was not reclaimed", err)
			}
		})
	}
}

// Only the complete canonical marker proves ownership after provider reorder.
func TestBatchWorkspaceOwnerSurvivesProviderReorder(t *testing.T) {
	for _, old := range []string{"stable", "legacy", "legacy_changed_destination", "foreign"} {
		t.Run(old, func(t *testing.T) {
			_, b, cs, ts := batchFixture(t)
			cs[1].RcloneConfig = filepath.Join(filepath.Dir(b.StateDir), "other.conf")
			if err := os.Mkdir(b.StateDir, 0700); err != nil {
				t.Fatal(err)
			}
			marker := binding(canonicalBatchWorkspaceOwner(b, cs))
			if old == "legacy" || old == "legacy_changed_destination" {
				// Historical v1 wire encoding, independent of the current writer.
				paths, err := json.Marshal(b.Configs)
				if err != nil {
					t.Fatal(err)
				}
				pathHash := sha256.Sum256(paths)
				wire, err := json.Marshal([]string{
					cs[0].InstanceID, cs[0].SourceRoot,
					fmt.Sprintf("batch:%x", pathHash), cs[0].RcloneConfig,
				})
				if err != nil {
					t.Fatal(err)
				}
				marker = fmt.Sprintf("%x", sha256.Sum256(wire))
			}
			if old == "foreign" {
				marker = binding(cs[0])
			}
			work := filepath.Join(b.StateDir, "work")
			if err := os.Mkdir(work, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, ".owner"), []byte(marker), 0600); err != nil {
				t.Fatal(err)
			}
			if old == "legacy_changed_destination" {
				cs[1].Remote = "cloud:replacement"
			} else {
				b.Configs[0], b.Configs[1] = b.Configs[1], b.Configs[0]
				cs[0], cs[1] = cs[1], cs[0]
				ts[0], ts[1] = ts[1], ts[0]
			}
			out, err := pushBatch(t.Context(), b, cs, ts)
			if old != "stable" {
				wantCode(t, err, "offsite_state_invalid")
				if len(out.Destinations) != 0 {
					t.Fatalf("unproven workspace accepted: %+v", out)
				}
				if body, err := os.ReadFile(filepath.Join(work, ".owner")); err != nil || string(body) != marker {
					t.Fatal("foreign marker not preserved", err)
				}
				return
			}
			if err != nil || len(out.Destinations) != len(cs) {
				t.Fatalf("reordered batch did not resume: %+v %v", out, err)
			}
			for _, c := range cs {
				st, err := readState(c)
				if err != nil || st.LastSuccess == nil {
					t.Fatal("destination ledger lost", err)
				}
			}
		})
	}
}

func TestWindowsLiteralPath(t *testing.T) {
	for _, path := range []string{`C:\fc\batch-other\work`, `C:\backup data\ready.old`, `C:/fc/batch-other/work`} {
		if !windowsLiteralPath(path) {
			t.Fatalf("canonical Windows path refused: %q", path)
		}
	}
	for _, path := range []string{`C:\fc\folder.\work`, `C:/fc/folder /work`, `C:\fc\folder `} {
		if windowsLiteralPath(path) {
			t.Fatalf("nonliteral Windows spelling accepted: %q", path)
		}
	}
}

func TestBatchDanglingSourceWithTrailingSeparator(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "removed-volume")
	workspace := filepath.Join(root, "workspace")
	link := filepath.Join(root, "source")
	sep := string(filepath.Separator)
	if err := os.Symlink(missing+sep, link); err != nil {
		t.Skipf("cannot create source symlink: %v", err)
	}
	if sourcePathOverlaps(link, workspace) {
		t.Fatal("a dangling directory source with a trailing separator is disjoint")
	}
	if !sourcePathOverlaps(link, filepath.Join(missing, "workspace")) {
		t.Fatal("a workspace inside the dangling directory source was admitted")
	}

	aliased := filepath.Join(root, "ambiguous")
	if err := os.Symlink(missing+sep+".."+sep+"elsewhere"+sep, aliased); err != nil {
		t.Fatal(err)
	}
	if !sourcePathOverlaps(aliased, workspace) {
		t.Fatal("unresolved traversal did not fail closed")
	}
}

func TestBatchDanglingSourceWithLeadingCurrentDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "source")
	sep := string(filepath.Separator)
	if err := os.Symlink("."+sep+"."+sep+"removed-volume"+sep, link); err != nil {
		t.Skipf("cannot create source symlink: %v", err)
	}
	if sourcePathOverlaps(link, filepath.Join(root, "workspace")) {
		t.Fatal("a disjoint dangling relative source was refused")
	}
	if !sourcePathOverlaps(link, filepath.Join(root, "removed-volume", "workspace")) {
		t.Fatal("a workspace inside the dangling relative source was admitted")
	}
}

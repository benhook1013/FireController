package offsite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type retentionAbsenceFixture struct {
	*memoryTransport
	gets, removes, probes []string
	absent                bool
	probeErr              error
	onProbe, onRemove     func()
}

func (m *retentionAbsenceFixture) get(ctx context.Context, name, dest string, limits ...int64) error {
	m.gets = append(m.gets, name)
	return m.memoryTransport.get(ctx, name, dest, limits...)
}
func (m *retentionAbsenceFixture) remove(ctx context.Context, name string) error {
	m.removes = append(m.removes, name)
	if m.onRemove != nil {
		m.onRemove()
	}
	return m.memoryTransport.remove(ctx, name)
}
func (m *retentionAbsenceFixture) archiveAbsent(_ context.Context, name string) (bool, error) {
	m.probes = append(m.probes, name)
	if m.onProbe != nil {
		m.onProbe()
	}
	return m.absent, m.probeErr
}

func TestOffsitePruneHeadroomAllowsOnlyExactArchiveAbsence(t *testing.T) {
	for _, tc := range []struct {
		name, verdict                                  string
		absent, dirtyReceipt, saveFails, keeperDamaged bool
		missingReceipt, cancelProbe                    bool
		probeErr                                       error
	}{
		{name: "clean empty", absent: true},
		{name: "present", verdict: "offsite_storage_headroom"},
		{name: "transport notFound", verdict: "offsite_storage_headroom", probeErr: notFound},
		{name: "ambiguous metadata", verdict: "offsite_remote_conflict", probeErr: failure("offsite_remote_conflict")},
		{name: "receipt initially absent", verdict: "offsite_storage_headroom", absent: true, missingReceipt: true},
		{name: "cancel before receipt removal", verdict: "offsite_cancelled", absent: true, cancelProbe: true},
		{name: "receipt changes after proof", verdict: "offsite_remote_conflict", absent: true, dirtyReceipt: true},
		{name: "save failure keeps owned ledger", verdict: "offsite_storage_unavailable", absent: true, saveFails: true},
		{name: "keeper damaged before proof", verdict: "offsite_archive_invalid", absent: true, keeperDamaged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.c.MaxBundleBytes = 64 << 20
			old := f.bundle(t)
			m := memory()
			if _, err := push(t.Context(), f.c, m); err != nil {
				t.Fatal(err)
			}
			f.bundle(t)
			f.c.Keep = 2 // Seed two intact copies without starting retirement.
			if _, err := push(t.Context(), f.c, m); err != nil {
				t.Fatal(err)
			}
			f.c.Keep = 1
			st := state(t, f.c)
			if len(st.Owned) != 2 {
				t.Fatal(st)
			}
			s, err := openSession(f.c, m)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			for i, r := range s.state.Owned {
				if r.ID == old.ID {
					r.ArchiveBytes = 40 << 20 // Exceeds fake space, but is still within configured receipt custody.
					s.state.Owned[i] = r
					body, err := json.Marshal(r)
					if err != nil {
						t.Fatal(err)
					}
					m.files[s.object(r, "receipt.json")] = body
					if tc.absent {
						delete(m.files, s.object(r, "archive.tar.gz"))
					}
				}
			}
			if err = s.save(); err != nil {
				t.Fatal(err)
			}
			var candidate Receipt
			for _, r := range s.state.Owned {
				if r.ID == old.ID {
					candidate = r
				}
			}
			if candidate.ArchiveBytes != 40<<20 {
				t.Fatal("no retained candidate")
			}
			archive, receipt := s.object(candidate, "archive.tar.gz"), s.object(candidate, "receipt.json")
			if tc.missingReceipt {
				delete(m.files, receipt)
			}
			keeperArchive := s.object(*s.state.LastSuccess, "archive.tar.gz")
			if tc.keeperDamaged {
				m.files[keeperArchive][0] ^= 0xff
			}
			tr := &retentionAbsenceFixture{memoryTransport: m, absent: tc.absent, probeErr: tc.probeErr}
			timed := &batchTimedTransport{transport: tr}
			s.transport = timed
			s.batch = &batchPreparation{space: func(string) (uint64, error) { return 24 << 20, nil }}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelProbe {
				tr.onProbe = cancel
			}
			if tc.dirtyReceipt {
				tr.onProbe = func() {
					changed := candidate
					changed.ArchiveSHA256 = strings.Repeat("f", 64)
					if changed.ArchiveSHA256 == candidate.ArchiveSHA256 {
						changed.ArchiveSHA256 = strings.Repeat("e", 64)
					}
					body, err := json.Marshal(changed)
					if err != nil {
						t.Fatal(err)
					}
					m.files[receipt] = body
				}
			}
			if tc.saveFails {
				tr.onRemove = func() { s.c.StateDir = filepath.Join(f.c.StateDir, "save-is-unavailable") }
			}
			err = s.prune(ctx, false)
			if tc.verdict != "" {
				wantCode(t, err, tc.verdict)
			} else if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(tr.gets, []string{keeperArchive}) {
				t.Fatal("unverified keeper or downloaded old archive", tr.gets)
			}
			if tc.keeperDamaged || tc.missingReceipt {
				if len(tr.probes) != 0 {
					t.Fatal("queried absence before verifying keeper and matching receipt", tr.probes)
				}
			} else if !slices.Equal(tr.probes, []string{archive}) || timed.timings[4].calls != 1 {
				t.Fatal("did not use one exact metadata lookup", tr.probes, timed.timings)
			}
			if tc.verdict == "" || tc.saveFails {
				if !slices.Equal(tr.removes, []string{receipt}) {
					t.Fatal("removed more than the exact receipt", tr.removes)
				}
			} else if len(tr.removes) != 0 {
				t.Fatal("mutated retained data without clean proof", tr.removes)
			}
			want := 2
			if tc.verdict == "" {
				want = 1
			}
			if len(s.state.Owned) != want || len(state(t, f.c).Owned) != want {
				t.Fatal("owned custody changed before durable success", s.state.Owned, state(t, f.c).Owned)
			}
			if tc.saveFails {
				held := state(t, f.c)
				if held.ReceiptRetirement == nil || *held.ReceiptRetirement != candidate {
					t.Fatal("receipt removal lacked durable exact intent", held)
				}
				if _, ok := m.files[receipt]; ok {
					t.Fatal("fixture did not complete remote receipt removal")
				}
				s.close()
				proof := &completeRetirementProbe{retentionAbsenceFixture: tr, receiptMissing: true}
				retry, err := openSession(f.c, proof)
				if err != nil {
					t.Fatal(err)
				}
				defer retry.close()
				retry.batch = &batchPreparation{space: func(string) (uint64, error) { return 24 << 20, nil }}
				if err := retry.prune(ctx, false); err != nil {
					t.Fatal(err)
				}
				got := state(t, f.c)
				if len(got.Owned) != 1 || got.ReceiptRetirement != nil || !slices.Equal(tr.probes, []string{archive, archive}) ||
					!slices.Equal(proof.receipts, []string{receipt}) || !slices.Equal(tr.removes, []string{receipt}) || !slices.Equal(tr.gets, []string{keeperArchive, keeperArchive}) {
					t.Fatal("restart did not settle only the proven receipt", got, tr.probes, proof.receipts, tr.removes, tr.gets)
				}
			}
		})
	}
}

func TestOffsiteRcloneArchiveAbsenceRequiresSuccessfulExactListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable fixture")
	}
	for _, tc := range []struct {
		name, body string
		exit       int
		absent     bool
		conflict   bool
	}{
		{"clean empty", "[]", 0, true, false},
		{"present", `[{"Name":"archive.tar.gz","Size":1,"IsDir":false}]`, 0, false, false},
		{"directory", `[{"Name":"archive.tar.gz","Size":0,"IsDir":true}]`, 0, false, true},
		{"partial", "[]", 4, false, false},
		{"null", "null", 0, false, true},
		{"malformed", "garbage", 0, false, true},
		{"duplicates", `[{"Name":"archive.tar.gz","Size":1,"Size":2,"IsDir":false}]`, 0, false, true},
		{"multiple matches", `[{"Name":"archive.tar.gz","Size":1,"IsDir":false},{"Name":"archive.tar.gz","Size":2,"IsDir":false}]`, 0, false, true},
		{"unrelated", `[{"Name":"other.tar.gz","Size":2,"IsDir":false}]`, 0, false, true},
		{"missing directory flag", `[{"Name":"archive.tar.gz","Size":1}]`, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "rclone")
			const verify = `while [ "$#" -gt 0 ] && [ "$1" != lsjson ]; do shift; done
[ "$#" = 9 ] && [ "$1" = lsjson ] && [ "$2" = 'cloud:fixture/owned/exact' ] && [ "$3" = --max-depth ] && [ "$4" = 1 ] && [ "$5" = --ignore-case ] && [ "$6" = --include ] && [ "$7" = /archive.tar.gz ] && [ "$8" = --include ] && [ "$9" = /archive.tar.gz/ ] || exit 9
`
			body := "'" + strings.ReplaceAll(tc.body, "'", "'\"'\"'") + "'"
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+verify+fmt.Sprintf("printf '%%s' %s; exit %d\n", body, tc.exit)), 0700); err != nil {
				t.Fatal(err)
			}
			probe := rclone{c: Config{RcloneBinary: bin, MaxBundleBytes: 16 << 20}, work: dir}
			got, err := probe.archiveAbsent(t.Context(), "cloud:fixture/owned/exact/archive.tar.gz")
			if got != tc.absent {
				t.Fatalf("absence=%t, want %t (%v)", got, tc.absent, err)
			}
			if tc.conflict {
				wantCode(t, err, "offsite_remote_conflict")
			} else if tc.exit != 0 {
				if !errors.Is(err, notFound) {
					t.Fatal("transport exit not exercised", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOrdinaryOffsiteReceiptRetirementRestartsAfterSettlementFailure(t *testing.T) {
	f := newFixture(t)
	t0 := memory()
	old := f.bundle(t)
	if _, err := push(t.Context(), f.c, t0); err != nil {
		t.Fatal(err)
	}
	f.bundle(t)
	t0.failDelete = true
	if _, err := push(t.Context(), f.c, t0); err == nil {
		t.Fatal("expected retained older copy")
	}
	t0.failDelete = false
	s, err := openSession(f.c, t0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var candidate Receipt
	for _, r := range s.state.Owned {
		if r.ID == old.ID {
			candidate = r
		}
	}
	if candidate.ID == "" {
		t.Fatal("missing saved ownership")
	}
	archive, receipt := s.object(candidate, "archive.tar.gz"), s.object(candidate, "receipt.json")
	tr := &retentionAbsenceFixture{memoryTransport: t0}
	tr.onRemove = func() {
		saved := state(t, f.c)
		if saved.ReceiptRetirement == nil || *saved.ReceiptRetirement != candidate {
			t.Fatal("remote removal attempted before durable exact intent", saved)
		}
		if slices.Equal(tr.removes, []string{archive, receipt}) {
			s.c.StateDir = filepath.Join(f.c.StateDir, "unavailable-settlement")
		}
	}
	s.transport = tr
	wantCode(t, s.prune(t.Context(), false), "offsite_storage_unavailable")
	if saved := state(t, f.c); saved.ReceiptRetirement == nil || *saved.ReceiptRetirement != candidate {
		t.Fatal("ordinary removal did not persist exact intent", saved)
	}
	s.close()
	tr.onRemove = nil
	tr.absent = true
	tr.probes = nil
	proof := &completeRetirementProbe{retentionAbsenceFixture: tr, receiptMissing: true}
	retry, err := openSession(f.c, proof)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.close()
	// Refuse new archive staging: settlement uses only exact metadata proof.
	retry.batch = &batchPreparation{space: func(string) (uint64, error) { return 0, nil }}
	if err := retry.prune(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if saved := state(t, f.c); saved.ReceiptRetirement != nil || len(saved.Owned) != 1 || !slices.Equal(tr.probes, []string{archive}) || !slices.Equal(proof.receipts, []string{receipt}) || !slices.Equal(tr.removes, []string{archive, receipt}) {
		t.Fatal("restart did not settle the exact absent copy", saved, tr.probes, proof.receipts, tr.removes)
	}
}

func TestRcloneRetainedDirectoryAbsenceUsesSuccessfulParentListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "rclone")
	const configRemote = "cloud:fixture"
	const instance = "instance_11111111111111111111111111111111"
	const bundle = "backup_22222222222222222222222222222222"
	parent := configRemote + "/" + instance
	const shell = `while [ "$#" -gt 0 ] && [ "$1" != lsjson ]; do shift; done
[ "$#" = 9 ] && [ "$3" = --max-depth ] && [ "$4" = 1 ] && [ "$5" = --ignore-case ] || exit 9
case "$2" in
  '%s/%s') exit 3 ;;
  '%s') [ "$7" = '/%s' ] && [ "$9" = '/%s/' ] || exit 9
    printf '[]' ;;
  *) exit 9 ;;
esac
`
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+fmt.Sprintf(shell, parent, bundle, parent, bundle, bundle)), 0700); err != nil {
		t.Fatal(err)
	}
	probe := rclone{c: Config{Remote: configRemote, InstanceID: instance, RcloneBinary: bin, MaxBundleBytes: 16 << 20}, work: dir}
	absent, err := probe.archiveAbsent(t.Context(), parent+"/"+bundle+"/archive.tar.gz")
	if err != nil || !absent {
		t.Fatal("successful exact parent listing did not establish absence", absent, err)
	}
}

type completeRetirementProbe struct {
	*retentionAbsenceFixture
	receiptMissing bool
	receipts       []string
}

func (m *completeRetirementProbe) receiptAbsent(_ context.Context, name string) (bool, error) {
	m.receipts = append(m.receipts, name)
	return m.receiptMissing, nil
}

func TestOffsiteLegacyRetirementSettlesOnlyAfterBothExactAbsences(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		receiptAbsent, archiveAbsent bool
		reducedCap                   bool
	}{
		{"both absent", true, true, false},
		{"receipt unproven", false, true, false},
		{"archive unproven", true, false, false},
		{"both absent after lowering transfer cap", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.c.Keep = 2
			f.c.MaxBundleBytes = 64 << 20
			first := f.bundle(t)
			m := memory()
			if _, err := push(t.Context(), f.c, m); err != nil {
				t.Fatal(err)
			}
			f.bundle(t)
			if _, err := push(t.Context(), f.c, m); err != nil {
				t.Fatal(err)
			}
			f.c.Keep = 1
			if tc.reducedCap {
				// The verified keeper still fits; only the already absent
				// predecessor's recorded size exceeds this new transfer cap.
				f.c.MaxBundleBytes = 32 << 20
			}
			probe := &completeRetirementProbe{retentionAbsenceFixture: &retentionAbsenceFixture{memoryTransport: m, absent: tc.archiveAbsent}, receiptMissing: tc.receiptAbsent}
			s, err := openSession(f.c, &batchTimedTransport{transport: probe})
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			oldIndex := slices.IndexFunc(s.state.Owned, func(r Receipt) bool { return r.ID == first.ID })
			if oldIndex < 0 {
				t.Fatal("old receipt missing from fixture")
			}
			old := s.state.Owned[oldIndex]
			old.ArchiveBytes = 40 << 20
			s.state.Owned[oldIndex] = old
			if err = s.save(); err != nil {
				t.Fatal(err)
			}
			receipt, archive := s.object(old, "receipt.json"), s.object(old, "archive.tar.gz")
			delete(m.files, receipt)
			if tc.archiveAbsent {
				delete(m.files, archive)
			}
			s.batch = &batchPreparation{space: func(string) (uint64, error) { return 24 << 20, nil }}
			err = s.prune(t.Context(), false)
			if tc.receiptAbsent && tc.archiveAbsent {
				if err != nil || len(state(t, f.c).Owned) != 1 {
					t.Fatal("exact absence did not settle legacy retirement", err)
				}
			} else {
				wantCode(t, err, "offsite_storage_headroom")
				if len(state(t, f.c).Owned) != 2 {
					t.Fatal("unproven objects were dropped from custody")
				}
			}
			if len(probe.removes) != 0 || state(t, f.c).ReceiptRetirement != nil {
				t.Fatal("legacy settlement attempted remote mutation", probe.removes)
			}
			if !slices.Equal(probe.receipts, []string{receipt}) {
				t.Fatal("receipt probe did not target the exact owned key", probe.receipts)
			}
			if tc.receiptAbsent && tc.archiveAbsent && !slices.Equal(probe.probes, []string{archive}) {
				t.Fatal("archive probe did not target the exact owned key", probe.probes)
			}
		})
	}
}

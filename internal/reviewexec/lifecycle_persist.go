package reviewexec

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/gob"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// The lifecycle schedule lives in memory. Without a snapshot every restart
// treats every open PR as a moved comparison and re-collects all of its
// enrichment (~1,250 GitHub requests per restart on 11 Dec 2026, 2-12% of them
// changed). A graceful stop saves what was observed; the next start restores
// it so only PRs that need it are checked straight away.
const (
	lifecycleSnapshotVersion = 1
	lifecycleSnapshotMaxAge  = 30 * time.Minute
	lifecycleSnapshotMax     = 6400
	lifecycleSnapshotBytes   = 16 << 20
)

type lifecycleSnapshot struct {
	Version int
	SavedAt time.Time
	Entries []lifecycleSnapshotEntry
}

type lifecycleSnapshotEntry struct {
	Project                                              string
	Number                                               int64
	CheckedAt, SuccessAt, CICheckedAt, HostedCheckedAt   time.Time
	CIError, HostedError, HostedHead, HostedState        string
	BaseSHA, BaseRef, LastErrorCode, Head                string
	CI, EnrichmentNext                                   time.Time
	CIHead, CIBaseSHA, CIBaseRef, CICommit               string
	CIGateRef, CIGateState                               string
	CIRequiredChecks, CIFailedChecks                     int64
	EnrichmentHead, EnrichmentBaseSHA, EnrichmentBaseRef string
	EnrichmentError                                      string
	Merged                                               bool
	Next                                                 time.Time
}

func terminalLifecycleCI(state string) bool {
	return state == "success" || state == "failure" || state == "not_required"
}

// restore seeds the schedule from a recent snapshot. Webhooks delivered while
// the daemon was down are lost, so every PR still gets its cheap metadata read
// at once (moved heads and bases then re-enrich as before), and a PR whose CI
// had not finished is enriched at once. Only a PR with finished CI on an
// unchanged comparison waits for its normal next check.
func (s *lifecycleSchedule) restore(path string) int {
	if path == "" {
		return 0
	}
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	var snapshot lifecycleSnapshot
	if gob.NewDecoder(bufio.NewReader(io.LimitReader(file, lifecycleSnapshotBytes))).Decode(&snapshot) != nil ||
		snapshot.Version != lifecycleSnapshotVersion || len(snapshot.Entries) > lifecycleSnapshotMax {
		return 0
	}
	now := s.options.Now()
	if snapshot.SavedAt.After(now) || now.Sub(snapshot.SavedAt) > lifecycleSnapshotMaxAge {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	restored := 0
	for _, e := range snapshot.Entries {
		if e.Project == "" || e.Number <= 0 || e.Head == "" {
			continue
		}
		d := lifecycleDue{
			checkedAt: e.CheckedAt, successAt: e.SuccessAt, ciCheckedAt: e.CICheckedAt, hostedCheckedAt: e.HostedCheckedAt,
			ciError: e.CIError, hostedError: e.HostedError, hostedHead: e.HostedHead, hostedState: e.HostedState,
			baseSHA: e.BaseSHA, baseRef: e.BaseRef, lastErrorCode: e.LastErrorCode, head: e.Head,
			ci: e.CI, enrichmentNext: e.EnrichmentNext,
			ciHead: e.CIHead, ciBaseSHA: e.CIBaseSHA, ciBaseRef: e.CIBaseRef, ciCommit: e.CICommit,
			ciGateRef: e.CIGateRef, ciGateState: e.CIGateState,
			ciRequiredChecks: e.CIRequiredChecks, ciFailedChecks: e.CIFailedChecks,
			enrichmentHead: e.EnrichmentHead, enrichmentBaseSHA: e.EnrichmentBaseSHA, enrichmentBaseRef: e.EnrichmentBaseRef,
			enrichmentError: e.EnrichmentError,
			merged:          e.Merged,
		}
		// Metadata is re-read at once (a push or retarget during the downtime
		// has no webhook to announce it) except for a merged PR, which cannot
		// change: it keeps its next check.
		d.next = time.Time{}
		if e.Merged {
			d.next = e.Next
		}
		// A PR whose CI was never collected (most of them: only some PRs are
		// CI-tracked) keeps that state; its CI timing restores unchanged.
		ciUntracked := d.ciGateState == "" && d.ciHead == "" && d.ciError == "" && d.ci.IsZero()
		ciFinished := terminalLifecycleCI(d.ciGateState) && d.ciHead == d.head && d.ciBaseSHA == d.baseSHA && d.ciBaseRef == d.baseRef && d.ciError == ""
		finished := (ciUntracked || ciFinished) &&
			d.enrichmentHead == d.head && d.enrichmentBaseSHA == d.baseSHA && d.enrichmentBaseRef == d.baseRef &&
			d.enrichmentError == ""
		if !finished {
			d.enrichmentHead, d.enrichmentBaseSHA, d.enrichmentBaseRef = "", "", ""
			d.enrichmentNext, d.ci = time.Time{}, time.Time{}
		}
		s.due[lifecycleKey{e.Project, e.Number}] = d
		restored++
	}
	return restored
}

// save writes the observed schedule. Pending webhook hints are not saved: the
// next start re-reads what they would have.
func (s *lifecycleSchedule) save(path string) error {
	if path == "" {
		return nil
	}
	s.mu.Lock()
	snapshot := lifecycleSnapshot{Version: lifecycleSnapshotVersion, SavedAt: s.options.Now()}
	for k, d := range s.due {
		if len(snapshot.Entries) == lifecycleSnapshotMax {
			break
		}
		if d.head == "" {
			continue
		}
		snapshot.Entries = append(snapshot.Entries, lifecycleSnapshotEntry{
			Project: k.project, Number: k.number,
			CheckedAt: d.checkedAt, SuccessAt: d.successAt, CICheckedAt: d.ciCheckedAt, HostedCheckedAt: d.hostedCheckedAt,
			CIError: d.ciError, HostedError: d.hostedError, HostedHead: d.hostedHead, HostedState: d.hostedState,
			BaseSHA: d.baseSHA, BaseRef: d.baseRef, LastErrorCode: d.lastErrorCode, Head: d.head,
			CI: d.ci, EnrichmentNext: d.enrichmentNext,
			CIHead: d.ciHead, CIBaseSHA: d.ciBaseSHA, CIBaseRef: d.ciBaseRef, CICommit: d.ciCommit,
			CIGateRef: d.ciGateRef, CIGateState: d.ciGateState,
			CIRequiredChecks: d.ciRequiredChecks, CIFailedChecks: d.ciFailedChecks,
			EnrichmentHead: d.enrichmentHead, EnrichmentBaseSHA: d.enrichmentBaseSHA, EnrichmentBaseRef: d.enrichmentBaseRef,
			EnrichmentError: d.enrichmentError,
			Merged:          d.merged, Next: d.next,
		})
	}
	s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".lifecycle-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	writer := bufio.NewWriter(temp)
	err = gob.NewEncoder(writer).Encode(&snapshot)
	if err == nil {
		err = writer.Flush()
	}
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(temp.Name(), path)
	}
	return err
}

func (s *lifecycleSchedule) saveLogged(path string) {
	if err := s.save(path); err != nil {
		slog.Warn("lifecycle schedule snapshot was not saved", "error", err)
	}
}

// dropStaleRestored keeps only restored PRs whose stored comparison still
// matches, so a datastore restored from a backup cannot inherit a newer view.
// Any read failure drops the whole snapshot.
func (e *Engine) dropStaleRestored(ctx context.Context, s *lifecycleSchedule) int {
	s.mu.Lock()
	keys := make([]lifecycleKey, 0, len(s.due))
	for k := range s.due {
		keys = append(keys, k)
	}
	s.mu.Unlock()
	stored := make(map[lifecycleKey]lifecycleComparison, len(keys))
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, k := range keys {
			c, err := readLifecycleComparison(ctx, tx, k.project, k.number)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			stored[k] = c
		}
		return nil
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		clear(s.due)
		return 0
	}
	for _, k := range keys {
		c, ok := stored[k]
		d := s.due[k]
		if !ok || c.head != d.head || c.baseSHA != d.baseSHA || c.baseRef != d.baseRef {
			delete(s.due, k)
		}
	}
	return len(s.due)
}

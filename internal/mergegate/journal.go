package mergegate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const journalLimit = 128 << 10

var journalExternalID = regexp.MustCompile(`^fc-merge-v1:([1-9][0-9]{0,18}):([1-9][0-9]{0,9}):([a-f0-9]{40})$`)
var journalBasis = regexp.MustCompile(`^[a-f0-9]{64}$`)

type journalEntry struct {
	SHA        string
	ExternalID string
	Basis      string
}

// NewReconciler opens inert local revocation records. A malformed or unreadable
// journal prevents publishing new approvals.
func NewReconciler(path string, repositoryID int64) (*Reconciler, error) {
	r := &Reconciler{journal: path, ledger: make(map[string]Check), bases: make(map[string]string)}
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0077 != 0 || before.Size() > journalLimit {
		return nil, errors.New("merge gate revocation journal is unavailable or unsafe")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("merge gate revocation journal is unavailable or unsafe")
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || after.Mode().Perm()&0077 != 0 {
		return nil, errors.New("merge gate revocation journal is unavailable or unsafe")
	}
	data, err := io.ReadAll(io.LimitReader(f, journalLimit+1))
	var rows []journalEntry
	if err != nil || len(data) > journalLimit || json.Unmarshal(data, &rows) != nil || rows == nil || len(rows) > 512 {
		return nil, errors.New("merge gate revocation journal is invalid")
	}
	for _, row := range rows {
		match := journalExternalID.FindStringSubmatch(row.ExternalID)
		if len(match) != 4 || row.SHA != match[3] || !journalBasis.MatchString(row.Basis) || r.ledger[row.SHA].ExternalID != "" {
			return nil, errors.New("merge gate revocation journal is invalid")
		}
		r.ledger[row.SHA] = Check{SHA: row.SHA, ExternalID: row.ExternalID}
		r.bases[row.SHA] = row.Basis
	}
	r.recovered = len(rows) != 0
	if err := r.verifyJournalRepository(repositoryID); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Reconciler) verifyJournalRepository(repositoryID int64) error {
	want := fmt.Sprintf("fc-merge-v1:%d:", repositoryID)
	for _, check := range r.ledger {
		if !strings.HasPrefix(check.ExternalID, want) {
			return errors.New("merge gate revocation journal belongs to a different repository")
		}
	}
	return nil
}

func (r *Reconciler) remember(check Check, basis string) error {
	old := r.ledger[check.SHA]
	if old.ExternalID == check.ExternalID && r.bases[check.SHA] == basis {
		return nil
	}
	if !journalBasis.MatchString(basis) || old.ExternalID != "" || len(r.ledger) >= 512 {
		return errors.New("merge gate revocation journal capacity or identity conflict")
	}
	r.ledger[check.SHA] = check
	r.bases[check.SHA] = basis
	if err := r.save(); err != nil {
		delete(r.ledger, check.SHA)
		delete(r.bases, check.SHA)
		return err
	}
	return nil
}

func (r *Reconciler) save() error {
	if r.journal == "" {
		return nil
	}
	rows := make([]journalEntry, 0, len(r.ledger))
	for _, check := range r.ledger {
		rows = append(rows, journalEntry{check.SHA, check.ExternalID, r.bases[check.SHA]})
	}
	dir := filepath.Dir(r.journal)
	f, err := os.CreateTemp(dir, ".merge-gate-*")
	if err != nil {
		return errors.New("merge gate revocation journal write failed")
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(rows); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(f.Name(), r.journal) != nil {
		return errors.New("merge gate revocation journal write failed")
	}
	d, err := os.Open(dir)
	if err != nil {
		return errors.New("merge gate revocation journal directory sync failed")
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return errors.New("merge gate revocation journal directory sync failed")
	}
	return nil
}

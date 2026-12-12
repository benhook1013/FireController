package backup

import (
	"path/filepath"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func seedRecoveredCLI(t *testing.T, f *restoreFixture) {
	t.Helper()
	bundleNativeReferencesWithCLIRecovery(t, f, 3)
}
func TestCLIRecoveryArchiveBackupRestore(t *testing.T) {
	for version, label := range map[int]string{2: "v2", 3: "v3"} {
		t.Run(label, func(t *testing.T) {
			verifyCLIRecoveryArchiveBackupRestore(t, version)
		})
	}
}
func verifyCLIRecoveryArchiveBackupRestore(t *testing.T, version int) {
	t.Helper()
	f := newRestoreFixture(t)
	bundleNativeReferencesWithCLIRecovery(t, f, version)
	bundle := restoreBundle(t, f)
	if _, e := Inspect(t.Context(), bundle.Path); e != nil {
		t.Fatal(e)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if _, e := Restore(t.Context(), bundle.Path, dest); e != nil {
		t.Fatal(e)
	}
	s, e := core.Open(t.Context(), dest)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var n int
	if e = s.DB().QueryRow(`SELECT count(*) FROM review_cli_evidence_recovery`).Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if _, e = s.DB().Exec(`DELETE FROM review_cli_evidence_recovery`); e == nil {
		t.Fatal("archive deletion allowed")
	}
}
func TestCLIRecoveryArchiveCorruptionRefused(t *testing.T) {
	f := newRestoreFixture(t)
	seedRecoveredCLI(t, f)
	copyBundle := historyInventoryBundleCopies(restoreBundle(t, f))
	for _, kind := range []string{"missing-trigger", "missing-archive", "missing-annotation"} {
		t.Run(kind, func(t *testing.T) {
			b := copyBundle(t)
			switch kind {
			case "missing-trigger":
				mutateBundleSQL(t, b.Path, `DROP TRIGGER review_cli_recovery_immutable`)
			case "bad-fingerprint":
				mutateBundleSQL(t, b.Path, `DROP TRIGGER review_cli_recovery_immutable; UPDATE review_cli_evidence_recovery SET original_fingerprint=replace(original_fingerprint,substr(original_fingerprint,1,1),'z'); CREATE TRIGGER review_cli_recovery_immutable BEFORE UPDATE ON review_cli_evidence_recovery BEGIN SELECT RAISE(ABORT,'retain CLI recovery evidence'); END`)
			case "missing-archive":
				mutateBundleSQL(t, b.Path, `DROP TRIGGER review_cli_recovery_retain; DELETE FROM review_cli_evidence_recovery; CREATE TRIGGER review_cli_recovery_retain BEFORE DELETE ON review_cli_evidence_recovery BEGIN SELECT RAISE(ABORT,'retain CLI recovery evidence'); END`)
			case "bad-source":
				mutateBundleSQL(t, b.Path, `DROP TRIGGER review_cli_recovery_immutable; UPDATE review_cli_evidence_recovery SET original_body_json=json_set(original_body_json,'$.capture.capture_bytes',9); CREATE TRIGGER review_cli_recovery_immutable BEFORE UPDATE ON review_cli_evidence_recovery BEGIN SELECT RAISE(ABORT,'retain CLI recovery evidence'); END`)
			case "missing-annotation":
				mutateBundleSQL(t, b.Path, `UPDATE review_execution_evidence SET body_json=json_remove(body_json,'$.recovery')`)
			}
			if _, e := Inspect(t.Context(), b.Path); e == nil {
				t.Fatal("accepted corruption", kind)
			}
		})
	}
}

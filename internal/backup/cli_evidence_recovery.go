package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// Validate both directions: every recovery annotation has one immutable archive,
// and every archive binds exactly the current evidence and unchanged raw source.
func validateCLIEvidenceRecovery(ctx context.Context, db sqlReader, dataDir string, refs map[string]Artifact, released captureReleases) error {
	var missing int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_execution_evidence e LEFT JOIN review_cli_evidence_recovery r ON r.evidence_id=e.id WHERE json_extract(e.body_json,'$.recovery') IS NOT NULL AND r.evidence_id IS NULL`).Scan(&missing); err != nil || missing != 0 {
		return invalid()
	}
	rows, err := db.QueryContext(ctx, `SELECT r.evidence_id,r.project_id,CASE WHEN length(CAST(r.original_body_json AS BLOB))<=2105344 THEN r.original_body_json END,CASE WHEN length(CAST(r.original_fingerprint AS BLOB))=64 THEN r.original_fingerprint END,CASE WHEN length(CAST(r.recovered_fingerprint AS BLOB))=64 THEN r.recovered_fingerprint END,CASE WHEN length(CAST(r.recovered_at AS BLOB))<=64 THEN r.recovered_at END,CASE WHEN length(CAST(e.body_json AS BLOB))<=2105344 THEN e.body_json END,e.fingerprint,e.project_id FROM review_cli_evidence_recovery r LEFT JOIN review_execution_evidence e ON e.id=r.evidence_id`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxReviewRows {
			return invalid()
		}
		if checkContext(ctx) != nil {
			return unavailable()
		}
		var id, project, body, prior, current, at, nextBody, nextFingerprint, nextProject string
		if rows.Scan(&id, &project, &body, &prior, &current, &at, &nextBody, &nextFingerprint, &nextProject) != nil {
			return invalid()
		}
		var old, next reviewexec.ReviewEvidence
		if strictjson.Decode([]byte(body), &old) != nil || strictjson.Decode([]byte(nextBody), &next) != nil {
			return invalid()
		}
		b, _ := json.Marshal(old)
		n, _ := json.Marshal(next)
		if string(b) != body || string(n) != nextBody || old.ID != id || next.ID != id || old.ProjectID != project || next.ProjectID != project || nextProject != project || old.Recovery != nil || next.Recovery == nil {
			return invalid()
		}
		if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
			return invalid()
		}
		if next.Recovery.Reason != "cli_capture_reparsed" || next.Recovery.PriorFingerprint != prior || next.Recovery.RecoveredAt != at || current != nextFingerprint || !digest.MatchString(prior) || !digest.MatchString(current) {
			return invalid()
		}
		oldCapture, _ := json.Marshal(old.Capture)
		newCapture, _ := json.Marshal(next.Capture)
		a := sha256.Sum256(oldCapture)
		z := sha256.Sum256(newCapture)
		if hex.EncodeToString(a[:]) != prior || hex.EncodeToString(z[:]) != current || reviewexec.ValidateRetainedReviewCapture(old.Capture) != nil || reviewexec.ValidateRetainedReviewCapture(next.Capture) != nil {
			return invalid()
		}
		r := old.Capture.Review
		if old.Capture.Hosted != nil || next.Capture.Hosted != nil || r.Outcome != "uncertain" || r.Complete || r.ReportedFindings != 0 || len(r.Findings) != 0 || len(r.ReviewedFiles) != 0 || len(r.CoverageLimits) != 0 || !next.Capture.Review.Complete || next.Capture.Review.Outcome != "completed" {
			return invalid()
		}
		old.Capture.Review = next.Capture.Review
		old.Recovery = next.Recovery
		if !reflect.DeepEqual(old, next) {
			return invalid()
		}
		// A released capture's recovery stays proven by the rows checked above.
		if released.cli(next.AttemptID) {
			continue
		}
		if err := validateRecoveredCLIArtifact(ctx, dataDir, refs, next); err != nil {
			return err
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// Re-derive the recovered reviewed-file projection from signed raw bytes. The
// original workspace's absolute path is not independently available here.
func validateRecoveredCLIArtifact(ctx context.Context, dataDir string, refs map[string]Artifact, e reviewexec.ReviewEvidence) error {
	name := "review-captures/" + e.AttemptID + ".json"
	a, exists := refs[name]
	projection := e.Capture
	attempt, limit, ok := artifactPath(name)
	if !exists || !ok || attempt != e.AttemptID || a.Path != name || a.Bytes <= 0 || a.Bytes > limit ||
		!reference(refs, e.AttemptID, projection.CaptureID, projection.CaptureSHA256, projection.CaptureBytes, false) {
		return invalid()
	}
	path := filepath.Join(dataDir, filepath.FromSlash(name))
	before, err := privateFile(path)
	if err != nil || before.Size() != a.Bytes {
		return invalid()
	}
	f, err := os.Open(path)
	if err != nil {
		return unavailable()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return invalid()
	}
	data, err := io.ReadAll(contextReader{ctx, io.LimitReader(f, limit+1)})
	if err != nil {
		return unavailable()
	}
	after, err := privateFile(path)
	if err != nil || !os.SameFile(before, after) || int64(len(data)) != a.Bytes {
		return invalid()
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != a.SHA256 {
		return invalid()
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	capture, err := reviewruntime.DecodeCaptureArtifact(attempt, data)
	if err != nil || !capture.Capture.Started || capture.Capture.ExitCode != 0 ||
		capture.StartedAt.Format(time.RFC3339Nano) != projection.StartedAt || capture.FinishedAt.Format(time.RFC3339Nano) != projection.FinishedAt {
		return invalid()
	}
	// Review workspaces deterministically pin this ref to the admitted base.
	parsed, err := reviewprovider.ParseCLIReviewArtifact(capture.Capture.Stdout, capture.Capture.ExitCode, "refs/firecontroller/review-base/"+attempt)
	if err != nil || !parsed.Complete || parsed.Outcome != "completed" ||
		!slices.Equal(parsed.ReviewedFiles, projection.Review.ReviewedFiles) {
		return invalid()
	}
	return checkContext(ctx)
}

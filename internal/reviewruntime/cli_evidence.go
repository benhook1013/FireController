package reviewruntime

import (
	"context"
	"errors"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprocess"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

// CapturedCLI describes retained execution evidence, not adjudication, policy
// sufficiency or merge readiness. Routine status need not expose finding text.
type CapturedCLI struct {
	Receipt  reviewexec.Receipt `json:"receipt"`
	Outcome  string             `json:"outcome"`
	Complete bool               `json:"complete"`
	Reason   string             `json:"reason"`
}

// RetainCLI connects a private process capture to its immutable admission.
// Captures are durably saved before interpretation; malformed, incomplete or
// source-mismatched results remain inspectable without completed coverage.
// This is a trusted in-process boundary, never a client evidence-upload API.
func RetainCLI(ctx context.Context, captures *CaptureStore, engine *reviewexec.Engine, manager *reviewworkspace.Manager, attempt reviewexec.Attempt, workspace reviewworkspace.Workspace, capture reviewprocess.Capture, started, finished time.Time) (CapturedCLI, error) {
	return retainCLI(ctx, captures, engine, manager, attempt, workspace, capture, started, finished, false)
}

func retainCLI(ctx context.Context, captures *CaptureStore, engine *reviewexec.Engine, manager *reviewworkspace.Manager, attempt reviewexec.Attempt, workspace reviewworkspace.Workspace, capture reviewprocess.Capture, started, finished time.Time, recovering bool) (CapturedCLI, error) {
	if captures == nil || engine == nil || manager == nil || attempt.Anchor == nil {
		return CapturedCLI{}, core.Fail("validation_failed", "Use the admitted attempt and its owned review workspace.", 400)
	}
	reference, err := captures.Save(ctx, attempt.ID, CaptureRecord{Capture: capture, StartedAt: started, FinishedAt: finished})
	if err != nil {
		return CapturedCLI{}, err
	}
	retained, readReference, err := captures.Read(ctx, attempt.ID)
	if err != nil {
		return CapturedCLI{}, err
	}
	if readReference != reference {
		return CapturedCLI{}, captureError("capture_unavailable")
	}
	capture = retained.Capture
	parse := reviewprovider.ParseCLIReview
	if recovering {
		parse = reviewprovider.ParseCLIReviewRecovery
	}
	review, parseErr := parse(capture.Stdout, capture.ExitCode, reviewprovider.CLIContext{BaseBranch: workspace.ComparisonRef, WorkingDirectory: workspace.Directory})
	reason := "capture_retained"
	if parseErr != nil {
		review = reviewprovider.ParsedReview{Outcome: "uncertain", Findings: []reviewprovider.ParsedFinding{}, ReviewedFiles: []string{}}
		reason = "capture_invalid"
	}
	if !capture.Started {
		review.Outcome, review.Complete, reason = "failed", false, "process_not_started"
	} else if capture.Interrupted {
		review.Outcome, review.Complete, reason = "uncertain", false, "execution_interrupted"
	}
	exitUnproven := capture.Started && review.Outcome == "completed" && !capture.Exited
	anchor := *attempt.Anchor
	sourceMatches := anchor.CandidateSHA == workspace.CandidateSHA && anchor.BaseSHA == workspace.BaseSHA && anchor.MergeBaseSHA == workspace.MergeBaseSHA && anchor.PatchSHA256 == workspace.PatchSHA256 && anchor.Repository == workspace.RepositoryCanonical
	if !sourceMatches {
		review.Outcome, review.Complete, reason = "uncertain", false, "source_changed"
	} else {
		var covered bool
		var sourceErr error
		if review.Complete {
			covered, sourceErr = manager.CoversChangedFiles(ctx, workspace, review.ReviewedFiles)
		} else {
			_, sourceErr = manager.ChangedFiles(ctx, workspace)
		}
		if sourceErr != nil {
			review.Outcome, review.Complete, reason = "uncertain", false, "source_unavailable"
		} else if review.Complete && !covered && !exitUnproven {
			review.Outcome, review.Complete, reason = "uncertain", false, "coverage_incomplete"
		}
	}
	input := reviewexec.ReviewEvidenceInput{CaptureID: reference.ID, CaptureSHA256: reference.SHA256, CaptureBytes: reference.Bytes, StartedAt: retained.StartedAt.Format(time.RFC3339Nano), FinishedAt: retained.FinishedAt.Format(time.RFC3339Nano), ExpectedAnchor: anchor, Review: review, CLISourceUnavailable: reason == "source_unavailable"}
	if exitUnproven && reason == "capture_retained" {
		if review.Complete {
			// Only the exact old projection may retrieve an already-retained
			// receipt. Never admit a v2 completion as newly proven.
			receipt, found, err := engine.ReplayCLIReviewEvidence(ctx, attempt.ProjectID, attempt.ID, input)
			var failure *core.Error
			if err != nil && (!errors.As(err, &failure) || failure.Code != "validation_failed") {
				return CapturedCLI{}, err
			}
			if found {
				return CapturedCLI{Receipt: receipt, Outcome: review.Outcome, Complete: true, Reason: reason}, nil
			}
		}
		review.Outcome, review.Complete, reason = "uncertain", false, "process_exit_unproven"
		input.Review = review
	}
	receipt, err := engine.RecordReviewEvidence(ctx, attempt.ProjectID, attempt.ID, input)
	var failure *core.Error
	if review.Complete && errors.As(err, &failure) && failure.Code == "review_conflict" {
		receipt, err = engine.RecoverInvalidCLIProjection(ctx, attempt.ProjectID, attempt.ID, attempt.Revision, input)
	}
	if errors.As(err, &failure) && failure.Code == "validation_failed" {
		// The raw artifact remains authoritative when parsed projection fields
		// exceed the ledger's stricter text or aggregate bounds. Retry only this
		// local recording step, retaining the original capture, anchor and times.
		review = reviewprovider.ParsedReview{Outcome: "uncertain", Findings: []reviewprovider.ParsedFinding{}, ReviewedFiles: []string{}}
		input.Review = review
		if !input.CLISourceUnavailable {
			reason = "capture_invalid"
		}
		receipt, err = engine.RecordReviewEvidence(ctx, attempt.ProjectID, attempt.ID, input)
	}
	if err != nil {
		return CapturedCLI{}, err
	}
	return CapturedCLI{Receipt: receipt, Outcome: review.Outcome, Complete: review.Complete, Reason: reason}, nil
}

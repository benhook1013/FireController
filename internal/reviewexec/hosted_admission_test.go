package reviewexec

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// These tests exercise the final local guard only. No provider allowance or
// posting authority is supplied or inferred by a successful verification.
func hostedAdmissionNoHTTP(t *testing.T) {
	t.Helper()
	trap := &cliPublicationHTTPTrap{}
	transport, client := http.DefaultTransport, http.DefaultClient
	http.DefaultTransport, http.DefaultClient = trap, &http.Client{Transport: trap}
	t.Cleanup(func() {
		http.DefaultTransport, http.DefaultClient = transport, client
		if trap.calls.Load() != 0 {
			t.Fatal("local admission contacted a provider")
		}
	})
}

func hostedAdmissionAttempt(t *testing.T, f *attemptFixture, key, channel string, configuration int64, anchor Anchor) Attempt {
	t.Helper()
	body, err := f.e.Enqueue(t.Context(), f.scope(t, attemptProject, f.writer, false), key, Request{ExpectedConfigurationRevision: configuration, PullNumber: anchor.PullNumber, Channel: channel, HeadSHA: anchor.CandidateSHA})
	if err != nil {
		t.Fatal(err)
	}
	var receipt Receipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	a := f.start(t, attemptProject, receipt)
	intent := ""
	if channel == "hosted" {
		intent, err = reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: a.OperationID, AttemptID: a.ID, HeadSHA: anchor.CandidateSHA})
		if err != nil {
			t.Fatal(err)
		}
	}
	a, err = f.e.Admit(t.Context(), attemptProject, a.ID, a.Revision, anchor, intent)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func hostedAdmissionVerify(t *testing.T, f *attemptFixture, a Attempt, code, reason string, plans ...SourcePlan) {
	t.Helper()
	before := adjudicationState(t, f, a)
	err := f.e.VerifyAction(t.Context(), attemptProject, a.ID, a.Revision, plans...)
	if code == "" {
		if err != nil {
			t.Fatal("valid local guard refused", err)
		}
	} else {
		attemptCode(t, err, code)
	}
	if reason != "" {
		var failure *core.Error
		if !errors.As(err, &failure) {
			t.Fatal("missing action hold error", err)
		}
		details, ok := failure.Details.(map[string]string)
		if !ok || details["reason"] != reason {
			t.Fatal("wrong action hold reason", err)
		}
	}
	if adjudicationState(t, f, a) != before {
		t.Fatal("final verification mutated journal, evidence, events or receipts")
	}
}

func TestHostedAdmissionTargetRequiresFinalizedCurrentFixProof(t *testing.T) {
	hostedAdmissionNoHTTP(t)
	f, prior, id, _ := hostedComparisonFixture(t, false)
	adjudicationComplete(t, f, prior)
	next := hostedAdmissionAttempt(t, f, "hosted-current-action", "hosted", 1, *prior.Anchor)
	hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
	adjudicationDecide(t, f, id, "hosted-admission-accept", 0, 0, "accepted")
	adjudicationDecide(t, f, id, "hosted-admission-reject-one", 1, 1, "rejected")
	adjudicationDecide(t, f, id, "hosted-admission-reject-two", 2, 2, "rejected")
	hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
	body, err := f.e.FinalizeReviewEvidence(t.Context(), f.scope(t, attemptProject, f.writer, false), "hosted-admission-finalize", id, FinalizeReviewRequest{ExpectedRevision: adjudicationRevision(3)})
	adjudicationReceipt(t, body, err, id, "finalized", 3)
	hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
	coverageFix(t, f, id, "hosted-admission-fix", 3, 0, "")
	hostedAdmissionVerify(t, f, next, "review_held", "target_already_covered")
}

func TestHostedAdmissionOldHeadPendingAndLateCorrection(t *testing.T) {
	hostedAdmissionNoHTTP(t)
	f, prior, id, _ := hostedComparisonFixture(t, false)
	adjudicationComplete(t, f, prior)
	anchor := *prior.Anchor
	anchor.CandidateSHA = strings.Repeat("9", 40)
	next := hostedAdmissionAttempt(t, f, "hosted-moved-action", "hosted", 1, anchor)
	hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
	for i := int64(0); i < 3; i++ {
		adjudicationDecide(t, f, id, "hosted-close-"+string(rune('a'+i)), i, i, "rejected")
	}
	body, err := f.e.FinalizeReviewEvidence(t.Context(), f.scope(t, attemptProject, f.writer, false), "hosted-close-old", id, FinalizeReviewRequest{ExpectedRevision: adjudicationRevision(3)})
	adjudicationReceipt(t, body, err, id, "finalized", 3)
	hostedAdmissionVerify(t, f, next, "review_held", "target_already_covered")
	adjudicationDecide(t, f, id, "hosted-old-correction", 3, 0, "accepted")
	hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
	coverageFix(t, f, id, "hosted-old-fix", 4, 0, "")
	hostedAdmissionVerify(t, f, next, "review_held", "target_already_covered")
	// Missing capture on an older completed intent remains a selected-channel hold.
	coverageSeedOperations(t, f, prior, 1, "completed")
	hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
}

func TestHostedAdmissionChannelsDoNotShareObligations(t *testing.T) {
	for _, history := range []string{"cli", "hosted"} {
		t.Run(history, func(t *testing.T) {
			hostedAdmissionNoHTTP(t)
			var f *attemptFixture
			var prior Attempt
			other := "cli"
			if history == "cli" {
				f, prior, _, _ = coverageFixture(t, 1, false)
				other = "hosted"
			} else {
				f, prior, _, _ = hostedComparisonFixture(t, false)
			}
			adjudicationComplete(t, f, prior)
			next := hostedAdmissionAttempt(t, f, "other-channel-action", other, 1, *prior.Anchor)
			hostedAdmissionVerify(t, f, next, "", "")
		})
	}
}

func hostedAdmissionStack(t *testing.T, f *attemptFixture, open SourcePlan) (Attempt, []SourcePlan) {
	t.Helper()
	previous := int64(1)
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "hosted-stack-config", Configuration{ExpectedRevision: &previous, CapabilityID: "test-capability", Mode: "stacked", Queue: []int64{2, 3, 4}, Channels: []string{"cli", "hosted"}}); err != nil {
		t.Fatal(err)
	}
	anchor := attemptAnchor(attemptProject, 4)
	anchor.ParentPullNumber, anchor.ParentSHA, anchor.BaseSHA, anchor.BaseRef = 2, open.Pull.HeadSHA, open.Pull.HeadSHA, "parent-branch"
	child := hostedAdmissionAttempt(t, f, "hosted-stack-child", "hosted", 2, anchor)
	open.Pull.HeadRef = "parent-branch"
	return child, []SourcePlan{open}
}

func TestHostedAdmissionStackDoesNotRequirePredecessorReviewCredit(t *testing.T) {
	hostedAdmissionNoHTTP(t)
	f, prior, id, open := coverageFixture(t, 0, false)
	coverageFinalize(t, f, prior, id, 0)
	child, plans := hostedAdmissionStack(t, f, open)
	// Ancestor channel credit does not gate Hosted discovery of the child.
	hostedAdmissionVerify(t, f, child, "", "", plans...)
}

func TestHostedAdmissionStackChecksAllFreshPlansAndLateFixCorrection(t *testing.T) {
	hostedAdmissionNoHTTP(t)
	f, prior, id, open := hostedComparisonFixture(t, false)
	for i := int64(0); i < 3; i++ {
		adjudicationDecide(t, f, id, "hosted-stack-reject-"+string(rune('a'+i)), i, i, "rejected")
	}
	coverageFinalize(t, f, prior, id, 3)
	child, plans := hostedAdmissionStack(t, f, open)
	hostedAdmissionVerify(t, f, child, "", "", plans...)
	cases := map[string]func([]SourcePlan) []SourcePlan{
		"missing":   func([]SourcePlan) []SourcePlan { return nil },
		"duplicate": func(p []SourcePlan) []SourcePlan { return append(p, p[0]) },
		"unrelated merged prefix": func(p []SourcePlan) []SourcePlan {
			unrelated := p[0]
			unrelated.Pull.Number, unrelated.Pull.Merged, unrelated.Pull.State = 3, true, "closed"
			return append(p, unrelated)
		},
		"foreign":             func(p []SourcePlan) []SourcePlan { p[0].Repository.ID++; return p },
		"closed unmerged":     func(p []SourcePlan) []SourcePlan { p[0].Pull.State = "closed"; return p },
		"merged":              func(p []SourcePlan) []SourcePlan { p[0].Pull.State, p[0].Pull.Merged = "closed", true; return p },
		"bad head":            func(p []SourcePlan) []SourcePlan { p[0].Pull.HeadSHA = "bad"; return p },
		"missing observation": func(p []SourcePlan) []SourcePlan { p[0].ObservedAt = ""; return p },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			hostedAdmissionVerify(t, f, child, "validation_failed", "", change(append([]SourcePlan(nil), plans...))...)
		})
	}
	moved := append([]SourcePlan(nil), plans...)
	moved[0].Pull.HeadSHA = strings.Repeat("9", 40)
	hostedAdmissionVerify(t, f, child, "validation_failed", "", moved...)
	adjudicationDecide(t, f, id, "hosted-stack-correct", 4, 0, "accepted")
	hostedAdmissionVerify(t, f, child, "", "", plans...)
	hostedComparisonRead(t, f, prior, plans[0], ComparisonState{Pending: true})
	coverageFix(t, f, id, "hosted-stack-fix", 5, 0, "")
	hostedAdmissionVerify(t, f, child, "", "", plans...)
	admissionPolicy(t, f, 1)
	hostedAdmissionVerify(t, f, child, "review_conflict", "", plans...)
}

func TestOutgoingRouteReleasesSourceReviewAndKeepsReceiverHold(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) {
			hostedAdmissionNoHTTP(t)
			var f *attemptFixture
			var prior Attempt
			var evidence string
			if channel == "cli" {
				f, prior, evidence, _ = coverageFixture(t, 2, false)
			} else {
				f, prior, evidence, _ = hostedComparisonFixture(t, false)
			}
			setIncomingRouteReviewHold(t, f, true)
			adjudicationComplete(t, f, prior)
			route := routeCreate(t, f, evidence, "outgoing-to-receiver", routeRequest(0, 0, 4))
			routeDecision(t, f, route.ID, "receiver-owns-open-fix", 1, "accepted")
			adjudicationDecide(t, f, evidence, "outgoing-accept-local", 1, 1, "accepted")
			revision := int64(2)
			if channel == "hosted" {
				adjudicationDecide(t, f, evidence, "outgoing-reject-extra", revision, 2, "rejected")
				revision++
			}
			body, err := f.e.FinalizeReviewEvidence(t.Context(), f.scope(t, attemptProject, f.writer, false), "outgoing-finalize", evidence, FinalizeReviewRequest{ExpectedRevision: adjudicationRevision(revision)})
			adjudicationReceipt(t, body, err, evidence, "finalized", revision)
			roundGrant(t, f, 2, channel, 0, 1, 4, "outgoing-grant")

			next := hostedAdmissionAttempt(t, f, "outgoing-source-next", channel, 1, *prior.Anchor)
			hostedAdmissionVerify(t, f, next, "review_evidence_pending", "")
			coverageFix(t, f, evidence, "outgoing-fix-local", revision, 1, "")
			hostedAdmissionVerify(t, f, next, "", "")
			for _, receivingChannel := range []string{"cli", "hosted"} {
				_, err := f.e.Enqueue(t.Context(), f.scope(t, attemptProject, f.writer, false), "outgoing-receiver-"+receivingChannel, Request{
					ExpectedConfigurationRevision: 1,
					PullNumber:                    4, Channel: receivingChannel, HeadSHA: prior.Anchor.CandidateSHA,
				})
				var held *core.Error
				if !errors.As(err, &held) || held.Code != "review_held" || !strings.Contains(encoded(held.Details), "routed_findings_pending") {
					t.Fatal("receiving PR lost its incoming review hold", err)
				}
			}
			if detail := routeRead(t, f, route.ID).Route; detail.Disposition != "accepted" || detail.FixSHA != "" || detail.Revision != 2 {
				t.Fatal("source review permission altered receiving route", detail)
			}
		})
	}
}

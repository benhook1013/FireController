package mergegate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

type ReviewStore interface {
	MergeGateProject(context.Context, string) (reviewexec.MergeGateProject, error)
	MergeGateReviewReasons(context.Context, reviewexec.MergeGateProject, []reviewexec.SourcePlan) ([]string, error)
}

type Source interface {
	Repository(context.Context, int64) (reviewprovider.Repository, error)
	Pull(context.Context, string, int64) (reviewprovider.Pull, error)
	OpenMergeGatePulls(context.Context, reviewprovider.Repository) ([]reviewprovider.MergeGatePull, error)
	PullCICandidate(context.Context, string, int64, int64, string) (reviewprovider.CICandidate, error)
	ObservePullReviewState(context.Context, reviewprovider.CITarget) (reviewprovider.PullReviewObservation, error)
	ObserveMergeGateCI(context.Context, reviewprovider.CITarget, string, []reviewprovider.RequiredCheck, string) (reviewprovider.CIObservation, error)
}

type Publisher interface {
	Publish(context.Context, string, Check) error
}

type Project struct {
	ID           string
	Repository   string
	RepositoryID int64
	Branch       string
	NativeChecks []reviewprovider.RequiredCheck
}

// Reconciler is owned by one sequential worker. Ledger tracks positive writes
// and ambiguous positive outcomes until the worker confirms their revocation.
type Reconciler struct {
	ledger    map[string]Check
	bases     map[string]string
	journal   string
	recovered bool
}

const (
	pendingEvidence = "Waiting for an exact FireController review and CI proof."
	unselected      = "FireController no longer has a current approval for this exact comparison."
	headFallback    = "The FireController decision is posted on GitHub's test-merge commit, not this head."
)

// headCheck only supersedes a red head status posted before 12 Dec 2026, when
// the gate kept every queued head red. A head with no gate status blocks just
// the same: GitHub requires the test-merge status when one exists and
// otherwise shows the head's required context as expected (sandbox-checked
// with a ruleset, 12 Dec 2026). Pending also blocks if GitHub ever reads it.
func headCheck(repo int64, sha string) Check {
	return Check{SHA: sha, ExternalID: fmt.Sprintf("fc-head-v1:%d:%s", repo, sha), Summary: headFallback, OnlyExisting: true}
}

func comparisonCheck(repo int64, number int64, sha string) Check {
	return Check{SHA: sha, ExternalID: fmt.Sprintf("fc-merge-v1:%d:%d:%s", repo, number, sha), Conclusion: "failure", Summary: pendingEvidence}
}

func targetFor(repo reviewprovider.Repository, pull reviewprovider.MergeGatePull) reviewprovider.CITarget {
	return reviewprovider.CITarget{RepositoryID: repo.ID, PullNumber: pull.Number, Repository: repo.FullName, HeadSHA: pull.HeadSHA, BaseSHA: pull.BaseSHA, BaseRef: pull.BaseRef}
}

func exactMerge(candidate reviewprovider.CICandidate, target reviewprovider.CITarget) bool {
	return candidate.State == "complete" && candidate.MergeState == "verified" && candidate.MergeSHA != "" &&
		candidate.MergeBaseParentSHA == target.BaseSHA && candidate.RepositoryID == target.RepositoryID &&
		candidate.Repository == target.Repository && candidate.PullNumber == target.PullNumber &&
		candidate.HeadSHA == target.HeadSHA && candidate.BaseSHA == target.BaseSHA && candidate.BaseRef == target.BaseRef
}

func observeCandidate(ctx context.Context, source Source, target reviewprovider.CITarget) string {
	value, err := source.PullCICandidate(ctx, target.Repository, target.RepositoryID, target.PullNumber, target.HeadSHA)
	if err != nil || !exactMerge(value, target) {
		return ""
	}
	return value.MergeSHA
}

func groupPlans(ctx context.Context, source Source, repo reviewprovider.Repository, pulls []reviewprovider.MergeGatePull) ([]reviewexec.SourcePlan, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	out := make([]reviewexec.SourcePlan, 0, len(pulls))
	for _, pull := range pulls {
		facts, err := source.Pull(ctx, repo.FullName, pull.Number)
		if err != nil || facts.RepositoryID != repo.ID || facts.Number != pull.Number || facts.HeadSHA != pull.HeadSHA ||
			facts.HeadRef != pull.HeadRef || facts.HeadRepositoryID != pull.HeadRepositoryID ||
			facts.BaseSHA != pull.BaseSHA || facts.BaseRef != pull.BaseRef || facts.State != "open" ||
			facts.Merged || facts.IsDraft == nil || *facts.IsDraft || facts.ChangedFiles < 1 {
			return nil, errors.New("pull no longer matches the merge gate inventory")
		}
		plan := reviewexec.SourcePlan{Repository: repo, ParentSHA: pull.BaseSHA, ObservedAt: now, Pull: facts}
		if len(out) != 0 {
			plan.ParentPullNumber = out[len(out)-1].Pull.Number
		}
		out = append(out, plan)
	}
	return out, nil
}

func noOpenReviewBlock(observation reviewprovider.PullReviewObservation, target reviewprovider.CITarget) bool {
	if observation.Target != target || observation.State != "complete" || observation.Reason != "" ||
		observation.PullState != "OPEN" || observation.Draft || observation.Mergeable != "MERGEABLE" ||
		observation.Threads == nil || observation.ReviewDecision != nil && *observation.ReviewDecision != "APPROVED" {
		return false
	}
	// BLOCKED may include this gate itself. UNSTABLE can be CI, which only
	// enters this decision through the selected top's explicit native contexts.
	if !slices.Contains([]string{"CLEAN", "BLOCKED", "UNSTABLE"}, observation.MergeStateStatus) {
		return false
	}
	return !slices.ContainsFunc(observation.Threads, func(thread reviewprovider.PullReviewThread) bool { return !thread.Resolved })
}

type groupDecision struct {
	pulls  []reviewprovider.MergeGatePull
	plans  []reviewexec.SourcePlan
	checks []Check
	held   string
	basis  string
}

func groupBasis(project reviewexec.MergeGateProject, cfg Project, g group) string {
	pulls := slices.Clone(g.pulls)
	for i := range pulls {
		pulls[i].MergeHint = ""
	}
	data, err := json.Marshal(struct {
		ConfigRevision int64
		PolicyRevision int64
		Checks         []reviewprovider.RequiredCheck
		Pulls          []reviewprovider.MergeGatePull
	}{project.ConfigurationRevision, project.PolicyRevision, cfg.NativeChecks, pulls})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func evaluate(ctx context.Context, store ReviewStore, source Source, project reviewexec.MergeGateProject, repo reviewprovider.Repository, config Project, g group, inventory []reviewprovider.MergeGatePull) groupDecision {
	d := groupDecision{pulls: g.pulls, held: g.held, basis: groupBasis(project, config, g)}
	for _, pull := range g.pulls {
		sha := observeCandidate(ctx, source, targetFor(repo, pull))
		if sha == "" {
			if d.held == "" {
				d.held = "an exact test-merge candidate is unavailable"
			}
			continue
		}
		check := comparisonCheck(repo.ID, pull.Number, sha)
		if checkCollision(pull, sha, inventory) {
			d.held = "the comparison SHA is shared by several active PR identities"
			// An existing owned check must be blocked, but a collision does
			// not authorize creating a competing check on that same SHA.
			check.OnlyExisting = true
		}
		d.checks = append(d.checks, check)
	}
	if d.held != "" {
		return d
	}

	plans, err := groupPlans(ctx, source, repo, g.pulls)
	if err != nil {
		d.held = "current PR metadata does not match the stack proof"
		return d
	}
	d.plans = plans
	reasons, err := store.MergeGateReviewReasons(ctx, project, d.plans)
	if err != nil || len(reasons) != 0 {
		d.held = "FireController review rounds, findings or exact comparison evidence are incomplete"
		return d
	}
	top := targetFor(repo, g.pulls[len(g.pulls)-1])
	proof, err := source.ObserveMergeGateCI(ctx, top, config.Branch, config.NativeChecks, CheckName)
	if err != nil || proof.State != "satisfied" || proof.Target != top || proof.Candidate == nil ||
		!exactMerge(*proof.Candidate, top) || proof.Candidate.MergeSHA != d.checks[len(d.checks)-1].SHA {
		d.held = fmt.Sprintf("native CI is unproven or unsatisfied for #%d", top.PullNumber)
	}
	return d
}

// Reconcile evaluates all currently open source facts, retires any old red
// head fallback, then publishes comparison-bound results. It never votes green
// on a PR head, even when exact native CI legitimately used that head.
func (r *Reconciler) Reconcile(ctx context.Context, store ReviewStore, sources func(string) Source, publisher Publisher, config Project) (err error) {
	if r.ledger == nil {
		r.ledger = map[string]Check{}
		r.bases = map[string]string{}
	}
	// Use the live caller's budget for revocation after a bounded read pass.
	defer func() {
		if err != nil {
			err = errors.Join(err, r.revoke(ctx, publisher, config.Repository, nil))
		}
	}()
	readCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	inv, err := readInventory(readCtx, store, sources, config)
	if err != nil {
		return err
	}
	project, source, repo, pulls, groups, queued := inv.project, inv.source, inv.repo, inv.pulls, inv.groups, inv.queued
	// Revoke old or colliding group approvals before spending time on new proofs.
	if err := r.revoke(ctx, publisher, repo.FullName, r.current(inv)); err != nil {
		return err
	}
	r.recovered = false
	heads := make(map[string]bool)
	for _, pull := range pulls {
		if queued[pull.Number] {
			if heads[pull.HeadSHA] {
				continue
			}
			heads[pull.HeadSHA] = true
			head := headCheck(repo.ID, pull.HeadSHA)
			if err := publisher.Publish(readCtx, repo.FullName, head); err != nil {
				return err
			}
		} else if pull.MergeHint != "" && pull.MergeHint != pull.HeadSHA {
			check := comparisonCheck(repo.ID, pull.Number, pull.MergeHint)
			check.OnlyExisting, check.Summary = true, unselected
			if err := publisher.Publish(readCtx, repo.FullName, check); err != nil {
				return err
			}
		}
	}
	var decisions []groupDecision
	for _, group := range groups {
		decisions = append(decisions, evaluate(readCtx, store, source, project, repo, config, group, pulls))
	}
	if readCtx.Err() != nil {
		return readCtx.Err()
	}
	if len(decisions) == 0 {
		return r.revoke(ctx, publisher, repo.FullName, nil)
	}
	stable, err := source.OpenMergeGatePulls(readCtx, repo)
	if err != nil {
		return err
	}
	slices.SortFunc(stable, comparePull)
	if !equalComparisons(pulls, stable) {
		return errors.New("merge gate open PR inventory changed during proof")
	}

	approvable := make(map[string]bool)
	for i := range decisions {
		d := &decisions[i]
		if d.held != "" {
			continue
		}
		for j, pull := range d.pulls {
			sha := d.checks[j].SHA
			target := targetFor(repo, pull)
			if checkCollision(pull, sha, stable) || observeCandidate(readCtx, source, target) != sha {
				d.held = "source changed or became ambiguous during proof"
				break
			}
			observation, err := source.ObservePullReviewState(readCtx, target)
			if err != nil || !noOpenReviewBlock(observation, target) {
				d.held = "GitHub PR eligibility, review decision or complete thread resolution is unproven"
				break
			}
		}
		if d.held == "" {
			reasons, err := store.MergeGateReviewReasons(readCtx, project, d.plans)
			if err != nil || len(reasons) != 0 {
				d.held = "FireController review evidence changed during proof"
			}
		}
		if d.held == "" {
			for _, check := range d.checks {
				approvable[check.SHA] = true
			}
		}
	}
	if readCtx.Err() != nil {
		return readCtx.Err()
	}
	if err := r.revoke(ctx, publisher, repo.FullName, approvable); err != nil {
		return err
	}
	for _, d := range decisions {
		if d.held == "" {
			continue
		}
		for _, check := range d.checks {
			check.Summary = "Held: " + d.held + "."
			if err := publisher.Publish(ctx, repo.FullName, check); err != nil {
				return err
			}
		}
	}
	for _, d := range decisions {
		if d.held != "" {
			continue
		}
		top := d.pulls[len(d.pulls)-1].Number
		for _, check := range d.checks {
			if r.ledger[check.SHA].ExternalID == "" {
				// Establish a stable negative status and its ownership before the
				// first success can have an ambiguous provider outcome.
				if err := publisher.Publish(ctx, repo.FullName, check); err != nil {
					return err
				}
			}
			check.Conclusion = "success"
			check.Summary = fmt.Sprintf("FireController review obligations are settled and #%d passed native CI.", top)
			if err := r.remember(check, d.basis); err != nil {
				return err
			}
			if err := publisher.Publish(ctx, repo.FullName, check); err != nil {
				return err
			}
		}
	}
	return nil
}

// inventory is one read of the open-PR source facts and the group bases they
// currently support. It spends no proof, CI or review-state requests.
type inventory struct {
	project reviewexec.MergeGateProject
	source  Source
	repo    reviewprovider.Repository
	pulls   []reviewprovider.MergeGatePull
	groups  []group
	queued  map[int64]bool
	bases   map[string]bool
	heads   map[string]bool
}

func readInventory(ctx context.Context, store ReviewStore, sources func(string) Source, config Project) (inventory, error) {
	project, err := store.MergeGateProject(ctx, config.ID)
	if err != nil {
		return inventory{}, err
	}
	if project.RepositoryID != config.RepositoryID {
		return inventory{}, errors.New("merge gate project repository changed")
	}
	source := sources(project.Configuration.CapabilityID)
	if source == nil {
		return inventory{}, errors.New("merge gate source reader is unavailable")
	}
	repo, err := source.Repository(ctx, project.RepositoryID)
	if err != nil {
		return inventory{}, err
	}
	if repo.ID != project.RepositoryID || repo.FullName != config.Repository || repo.DefaultBranch != config.Branch {
		return inventory{}, errors.New("merge gate project repository or default branch changed")
	}
	pulls, err := source.OpenMergeGatePulls(ctx, repo)
	if err != nil {
		return inventory{}, err
	}
	slices.SortFunc(pulls, comparePull)
	inv := inventory{project: project, source: source, repo: repo, pulls: pulls,
		groups: groupsFromInventory(repo, project.Configuration.Queue, pulls),
		queued: make(map[int64]bool, len(project.Configuration.Queue)), bases: map[string]bool{}, heads: map[string]bool{}}
	for _, group := range inv.groups {
		if group.held == "" {
			inv.bases[groupBasis(project, config, group)] = true
		}
		for _, pull := range group.pulls {
			inv.queued[pull.Number] = true
		}
	}
	for _, pull := range pulls {
		inv.heads[pull.HeadSHA] = true
	}
	return inv, nil
}

// current marks journaled approvals whose exact basis is still present. A
// comparison, required-check or policy change moves the basis. An approval
// recovered from the journal after a restart is kept on the same terms: the
// restart's first full pass runs at once and revokes whatever it cannot prove
// again, so a deploy does not briefly turn every approval red (Ben, 12 Dec).
func (r *Reconciler) current(inv inventory) map[string]bool {
	keep := make(map[string]bool, len(r.ledger))
	for sha := range r.ledger {
		keep[sha] = !inv.heads[sha] && inv.bases[r.bases[sha]]
	}
	return keep
}

// Sweep revokes approvals whose basis changed since publication, such as a
// front PR that was force-pushed or retargeted. It reads only the inventory,
// so the daemon runs it between full proof passes to shorten the window in
// which GitHub keeps a stale success. It spends nothing while no approval is
// published.
func (r *Reconciler) Sweep(ctx context.Context, store ReviewStore, sources func(string) Source, publisher Publisher, config Project) error {
	if len(r.ledger) == 0 || r.recovered {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	inv, err := readInventory(readCtx, store, sources, config)
	if err != nil {
		return errors.Join(err, r.revoke(ctx, publisher, config.Repository, nil))
	}
	return r.revoke(ctx, publisher, inv.repo.FullName, r.current(inv))
}

func (r *Reconciler) Revoke(ctx context.Context, publisher Publisher, repository string) error {
	return r.revoke(ctx, publisher, repository, nil)
}

func (r *Reconciler) revoke(ctx context.Context, publisher Publisher, repo string, keep map[string]bool) error {
	var failures []error
	changed := false
	for sha, check := range r.ledger {
		if keep[sha] {
			continue
		}
		check.Conclusion, check.Summary, check.OnlyExisting = "failure", unselected, true
		if err := publisher.Publish(ctx, repo, check); err != nil {
			failures = append(failures, err)
		} else {
			delete(r.ledger, sha)
			delete(r.bases, sha)
			changed = true
		}
	}
	if changed {
		failures = append(failures, r.save())
	}
	return errors.Join(failures...)
}

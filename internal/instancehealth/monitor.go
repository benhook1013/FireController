package instancehealth

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/benhook1013/FireController/internal/backuphealth"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviews"
)

const (
	Tick                = 5 * time.Minute
	unknownGrace        = time.Hour
	backupEscalate      = 24 * time.Hour
	uncleanResolveAfter = 24 * time.Hour
	crashLoopWindow     = time.Hour
	crashLoopCount      = 3
	stuckAfter          = 2 * time.Hour
	// A triggered Hosted review normally publishes in minutes. Its observer
	// keeps checking, so an unpublished one would otherwise wait the full
	// stuckAfter unnoticed (FireMUD #3544, 11 Dec).
	hostedActiveStuckAfter = time.Hour
	stuckLimit             = 50
	// An unread Hosted review is a controller fault the PR's owner cannot
	// fix, so it is reported to the operators on the next check and pushed once its issue has been open
	// unreadEscalate.
	unreadAfter    = 0
	unreadEscalate = 3 * time.Hour
	// A review lane left on a fault stop (not a normal wait) is reported once
	// it has stayed the PR lane's newest operation this long; stops older
	// than faultStopMaxAge are history, not news.
	faultStopAfter      = 15 * time.Minute
	faultStopMaxAge     = 3 * 24 * time.Hour
	diskWarnPercent     = 15
	diskCriticalPercent = 5
	memoryWarnPercent   = 85
	memoryWarnTicks     = 3
	restoreProofMaxAge  = 8 * 24 * time.Hour
	keepBoots           = 50
	reportEscalate      = 24 * time.Hour
	// A lane decision older than this means the lane stopped scanning.
	blockedLaneFresh = 30 * time.Minute
)

// Config selects the facts the monitor reads. Paths are operator files; the
// monitor never lists directories or contacts storage providers.
type Config struct {
	DataDir          string
	OffsiteFiles     []string
	RestoreProofFile string
	CgroupDir        string
	LocalBackup      func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error)
	Pusher           *Pusher
	// BranchCI returns the CI reader for a project's watched branches, or
	// nil when the project has none; nil disables the branch CI check.
	BranchCI func(context.Context, string) BranchCIReader
	Report   func(error)
	Now      func() time.Time
}

// Monitor runs the detectors on one goroutine and owns this process's boot record.
type Monitor struct {
	store  *core.Store
	config Config
	boot   string

	mu                   sync.Mutex
	unknownSince         map[string]time.Time
	memoryHigh           int
	lastTestPush         time.Time
	reviewIdleCursor     reviewIdleCursor
	reviewIdleOpenOffset int
	// lastGreen is each watched branch's last head seen green by this
	// process, to name the commit range of a break. Lost on restart.
	lastGreen map[string]string
}

func New(store *core.Store, config Config) *Monitor {
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.CgroupDir == "" {
		config.CgroupDir = "/sys/fs/cgroup"
	}
	if config.Report == nil {
		config.Report = func(error) {}
	}
	return &Monitor{store: store, config: config, unknownSince: map[string]time.Time{}}
}

// Boot records this start. A previous boot of this instance that did not
// shut down cleanly opens or bumps the unclean_restart issue.
func (m *Monitor) Boot(ctx context.Context) error {
	id, err := newIssueID()
	if err != nil {
		return err
	}
	id = "boot_" + strings.TrimPrefix(id, "health_issue_")
	now := m.config.Now().UTC()
	instance := m.store.InstanceID()
	err = m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var previous string
		var clean bool
		err := tx.QueryRowContext(ctx, `SELECT started_at,clean_shutdown FROM instance_boots WHERE instance_id=? ORDER BY started_at DESC LIMIT 1`, instance).Scan(&previous, &clean)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO instance_boots(id,instance_id,started_at,clean_shutdown,stopped_at) VALUES(?,?,?,0,'')`, id, instance, stamp(now)); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM instance_boots WHERE id IN (SELECT id FROM instance_boots ORDER BY started_at DESC LIMIT -1 OFFSET ?)`, keepBoots); err != nil {
			return err
		}
		if previous == "" || clean {
			return nil
		}
		// Each unclean boot is known only when its successor starts.
		var recent int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT clean_shutdown FROM instance_boots WHERE instance_id=? AND id<>? AND started_at>=? ORDER BY started_at DESC LIMIT 20) WHERE clean_shutdown=0`, instance, id, stamp(now.Add(-crashLoopWindow))).Scan(&recent); err != nil {
			return err
		}
		severity := "warning"
		if recent >= crashLoopCount {
			severity = "critical"
		}
		detail := fmt.Sprintf("The controller restarted without a clean shutdown; the previous start at %s did not stop cleanly (crash, OOM kill or forced stop).", previous)
		if recent > 1 {
			detail += fmt.Sprintf(" %d unclean starts in the last hour.", recent)
		}
		return reconcile(ctx, tx, now, []finding{{kind: "unclean_restart", ok: true, problems: []observation{{kind: "unclean_restart", severity: severity, detail: detail, repeat: true}}, resolveAfter: uncleanResolveAfter}})
	})
	if err == nil {
		m.boot = id
	}
	return err
}

// CleanShutdown marks this boot clean after every worker has stopped.
func (m *Monitor) CleanShutdown(ctx context.Context) error {
	if m.boot == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE instance_boots SET clean_shutdown=1,stopped_at=? WHERE id=?`, stamp(m.config.Now()), m.boot)
		return err
	})
}

// Run checks once at start and then every Tick until ctx ends.
func (m *Monitor) Run(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if err := m.Check(ctx); err != nil && ctx.Err() == nil {
				m.config.Report(err)
			}
			timer.Reset(Tick)
		}
	}()
	return done
}

// Check runs every detector once, records the result and sends due pushes.
func (m *Monitor) Check(ctx context.Context) error {
	now := m.config.Now().UTC()
	findings := []finding{m.offsite(now), m.disk(), m.memory()}
	if m.config.RestoreProofFile != "" {
		findings = append(findings, m.restoreProof(now))
	}
	if m.config.BranchCI != nil {
		findings = append(findings, m.branchCI(ctx, now))
	}
	// The owner-idle scan reads stored review results for many PRs. Do it in
	// a read snapshot so the single writer is held only for reconciliation.
	// Only this monitor writes owner-idle issues, so the snapshot's open set
	// stays current until the write below.
	idle := finding{kind: reviewIdleKind}
	if err := m.store.BackgroundRead(ctx, func(ctx context.Context, tx *sql.Tx) error {
		idle = finding{kind: reviewIdleKind}
		return m.collectReviewIdle(ctx, tx, now, &idle)
	}); err != nil {
		return err
	}
	err := m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		local, err := m.local(ctx, tx, now)
		if err != nil {
			return err
		}
		stuck, err := stuckOperations(ctx, tx, now)
		if err != nil {
			return err
		}
		blocked, err := blockedReviews(ctx, tx, now)
		if err != nil {
			return err
		}
		blocked.problems = append(blocked.problems, idle.problems...)
		if len(idle.keep) > 0 && blocked.keep == nil {
			blocked.keep = map[string]bool{}
		}
		for subject := range idle.keep {
			blocked.keep[subject] = true
		}
		all := append([]finding{local, stuck, blocked, {kind: "unclean_restart", ok: true, resolveAfter: uncleanResolveAfter}}, findings...)
		if err = reconcile(ctx, tx, now, all); err != nil {
			return err
		}
		// Reported issues are not re-observed here; escalate them by age.
		if _, err = tx.ExecContext(ctx, `UPDATE instance_health_issues SET severity='critical' WHERE state='open' AND severity='warning' AND kind IN ('wake_failed','wake_stuck','controller_fault') AND first_seen_at<=?`, stamp(now.Add(-reportEscalate))); err != nil {
			return err
		}
		return pruneResolved(ctx, tx, now)
	})
	if err != nil {
		return err
	}
	return m.push(ctx, now)
}

// backupFinding turns a backuphealth row into a finding. Unknown waits an
// hour before alerting so a stale reporter itself becomes an issue.
func (m *Monitor) backupFinding(f *finding, kind, subject string, row backuphealth.Row, now time.Time) {
	key := kind + ":" + subject
	m.mu.Lock()
	defer m.mu.Unlock()
	if row.State != "unknown" {
		delete(m.unknownSince, key)
	}
	switch row.State {
	case "healthy", "running", "unconfigured":
	case "failed", "overdue":
		f.problems = append(f.problems, observation{kind: kind, subject: subject, severity: "warning", escalate: backupEscalate, detail: backupDetail(row, now)})
	default:
		since, seen := m.unknownSince[key]
		if !seen {
			m.unknownSince[key], since = now, now
		}
		if now.Sub(since) > unknownGrace {
			f.problems = append(f.problems, observation{kind: kind, subject: subject, severity: "warning", escalate: backupEscalate, detail: backupDetail(row, now) + " Status has been unavailable for " + duration(now.Sub(since)) + "."})
		} else {
			f.keep[subject] = true
		}
	}
}

func backupDetail(row backuphealth.Row, now time.Time) string {
	detail := "State " + row.State
	if row.Reason != "" {
		detail += " (" + row.Reason + ")"
	}
	detail += "."
	if row.LastSuccessAt != "" {
		detail += " Last good copy " + ago(now, row.LastSuccessAt) + "."
	} else {
		detail += " No good copy recorded."
	}
	if row.LastAttemptAt != "" {
		detail += " Last attempt " + ago(now, row.LastAttemptAt) + "."
	}
	return detail
}

func (m *Monitor) local(ctx context.Context, tx *sql.Tx, now time.Time) (finding, error) {
	f := finding{kind: "backup_local", ok: true, keep: map[string]bool{}}
	row := backuphealth.Row{State: "unknown", Reason: "status_unavailable"}
	if m.config.LocalBackup != nil {
		record, err := m.config.LocalBackup(ctx, tx)
		if err == nil {
			row = backuphealth.Local(record, m.store.InstanceID(), now)
		} else if ctx.Err() != nil {
			return f, err
		}
	}
	m.backupFinding(&f, "backup_local", "", row, now)
	return f, nil
}

func (m *Monitor) offsite(now time.Time) finding {
	f := finding{kind: "backup_offsite", ok: true, keep: map[string]bool{}}
	if backuphealth.ValidateFiles(m.config.OffsiteFiles) != nil {
		return finding{kind: "backup_offsite"}
	}
	for i, path := range m.config.OffsiteFiles {
		row := backuphealth.Unknown()
		subject := "report " + strconv.Itoa(i+1)
		if mirror, err := backuphealth.ReadMirror(path); err == nil {
			row = backuphealth.Offsite(mirror, m.store.InstanceID(), now)
			subject = mirror.Label
		}
		m.backupFinding(&f, "backup_offsite", subject, row, now)
	}
	return f
}

func (m *Monitor) restoreProof(now time.Time) finding {
	f := finding{kind: "restore_proof", ok: true, keep: map[string]bool{}}
	proof, err := backuphealth.ReadRestoreProof(m.config.RestoreProofFile)
	if err != nil || proof.InstanceID != m.store.InstanceID() {
		f.problems = append(f.problems, observation{kind: "restore_proof", severity: "warning", detail: "No restore proof result is available for this instance; run firecontroller-restore-proof.service on the host."})
		return f
	}
	if proof.State == "failed" {
		f.problems = append(f.problems, observation{kind: "restore_proof", severity: "critical", detail: fmt.Sprintf("The last restore proof, %s, failed (%s). Last success %s.", ago(now, proof.LastAttemptAt), proof.Reason, ago(now, proof.LastSuccessAt))})
		return f
	}
	if success := parse(proof.LastSuccessAt); success.IsZero() || now.Sub(success) > restoreProofMaxAge {
		f.problems = append(f.problems, observation{kind: "restore_proof", severity: "warning", detail: fmt.Sprintf("Restore proof is overdue: no success for more than 8 days (last success %s).", ago(now, proof.LastSuccessAt))})
	}
	return f
}

// ago and duration give coarse plain wording, so a stored detail changes
// at most hourly and never shows a raw timestamp.
func ago(now time.Time, value string) string {
	if value == "" {
		return "never"
	}
	at := parse(value)
	if at.IsZero() {
		return "at an unknown time"
	}
	return duration(now.Sub(at)) + " ago"
}

func duration(d time.Duration) string {
	switch {
	case d < time.Hour:
		return "less than an hour"
	case d < 2*time.Hour:
		return "about an hour"
	case d < 48*time.Hour:
		return fmt.Sprintf("about %d hours", int(d/time.Hour))
	default:
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	}
}

func channelName(channel string) string {
	if channel == "cli" {
		return "CLI"
	}
	return "Hosted"
}

func (m *Monitor) disk() finding {
	f := finding{kind: "disk_low"}
	free, total, err := diskSpace(m.config.DataDir)
	if err != nil || total == 0 {
		return f
	}
	f.ok = true
	percent := float64(free) * 100 / float64(total)
	if percent < diskWarnPercent {
		severity := "warning"
		if percent < diskCriticalPercent {
			severity = "critical"
		}
		f.problems = append(f.problems, observation{kind: "disk_low", severity: severity, detail: fmt.Sprintf("Data volume has %.1f%% free (%d MiB of %d MiB).", percent, free>>20, total>>20)})
	}
	return f
}

func (m *Monitor) memory() finding {
	f := finding{kind: "memory_high", keep: map[string]bool{}}
	used, limit, err := cgroupMemory(m.config.CgroupDir)
	if err != nil || limit == 0 {
		return f
	}
	f.ok = true
	percent := float64(used) * 100 / float64(limit)
	m.mu.Lock()
	defer m.mu.Unlock()
	if percent <= memoryWarnPercent {
		m.memoryHigh = 0
		return f
	}
	m.memoryHigh++
	if m.memoryHigh >= memoryWarnTicks {
		f.problems = append(f.problems, observation{kind: "memory_high", severity: "warning", detail: fmt.Sprintf("Controller memory working set is %.0f%% of its limit (%d of %d MiB) for %d checks.", percent, used>>20, limit>>20, m.memoryHigh)})
	} else {
		f.keep[""] = true
	}
	return f
}

// cgroupMemory reads the cgroup v2 working set: usage minus inactive file
// cache, which the kernel reclaims before an OOM kill.
func cgroupMemory(dir string) (uint64, uint64, error) {
	read := func(name string) (string, error) {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(body) > 64 {
			return "", errors.New("unavailable")
		}
		return strings.TrimSpace(string(body)), nil
	}
	maximum, err := read("memory.max")
	if err != nil || maximum == "max" {
		return 0, 0, errors.New("unlimited")
	}
	limit, err := strconv.ParseUint(maximum, 10, 64)
	if err != nil {
		return 0, 0, err
	}
	current, err := read("memory.current")
	if err != nil {
		return 0, 0, err
	}
	used, err := strconv.ParseUint(current, 10, 64)
	if err != nil {
		return 0, 0, err
	}
	if stat, err := os.Open(filepath.Join(dir, "memory.stat")); err == nil {
		scanner := bufio.NewScanner(stat)
		for lines := 0; scanner.Scan() && lines < 64; lines++ {
			if value, ok := strings.CutPrefix(scanner.Text(), "inactive_file "); ok {
				if inactive, err := strconv.ParseUint(value, 10, 64); err == nil && inactive < used {
					used -= inactive
				}
				break
			}
		}
		stat.Close()
	}
	return used, limit, nil
}

// stuckOperations reads only the pending-state index and per-operation keys.
func stuckOperations(ctx context.Context, tx *sql.Tx, now time.Time) (finding, error) {
	f := finding{kind: "stuck_review_operation", ok: true}
	// Select on the shorter Hosted active bound, then hold every other
	// state to stuckAfter using its latest transition.
	cutoff, long := now.Add(-hostedActiveStuckAfter), now.Add(-stuckAfter)
	rows, err := tx.QueryContext(ctx, `SELECT o.id,p.name,o.pull_number,o.channel,o.state,o.updated_at,
 COALESCE((SELECT max(t.created_at) FROM review_execution_transitions t WHERE t.attempt_id=o.attempt_id),'') FROM review_operations o INDEXED BY review_operations_pending JOIN projects p ON p.id=o.project_id
 WHERE o.state IN ('preparing','posting','active','uncertain') AND o.updated_at<?
 AND NOT EXISTS(SELECT 1 FROM review_execution_transitions t WHERE t.attempt_id=o.attempt_id AND t.created_at>=?)
 AND NOT EXISTS(SELECT 1 FROM review_hosted_reply_waits w WHERE w.operation_id=o.id AND w.state='waiting' AND w.deadline_at>?)
 ORDER BY o.state,o.created_at LIMIT ?`, stamp(cutoff), stamp(cutoff), stamp(now), stuckLimit)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, project, channel, state, updated, transitioned string
		var pull int64
		if err = rows.Scan(&id, &project, &pull, &channel, &state, &updated, &transitioned); err != nil {
			return f, err
		}
		age := duration(now.Sub(parse(updated)))
		if channel == "hosted" && (state == "active" || state == "uncertain") {
			f.problems = append(f.problems, observation{kind: "stuck_review_operation", subject: id, severity: "warning", detail: fmt.Sprintf("%s PR #%d: the Hosted review has been %s for %s without a readable CodeRabbit result. Check CodeRabbit on the PR; if it dropped the review, settle the operation and request a new one.", project, pull, state, age)})
			continue
		}
		if !parse(updated).Before(long) || transitioned != "" && !parse(transitioned).Before(long) {
			continue
		}
		f.problems = append(f.problems, observation{kind: "stuck_review_operation", subject: id, severity: "warning", detail: fmt.Sprintf("%s PR #%d: the %s review has been %s with no change for %s and no live observer activity.", project, pull, channelName(channel), state, age)})
	}
	if err = rows.Err(); err != nil {
		return f, err
	}
	rows.Close()
	unread, err := tx.QueryContext(ctx, `SELECT o.id,p.name,o.pull_number,o.updated_at FROM review_operations o INDEXED BY review_operations_pending JOIN projects p ON p.id=o.project_id
 WHERE o.state='failed' AND o.updated_at<? AND `+reviewexec.HostedUnreadUndecidedSQL("o")+` AND NOT `+reviewexec.HostedPullClosedSQL("o")+`
 ORDER BY o.created_at LIMIT ?`, stamp(now.Add(-unreadAfter)), stuckLimit)
	if err != nil {
		return f, err
	}
	defer unread.Close()
	for unread.Next() {
		var id, project, updated string
		var pull int64
		if err = unread.Scan(&id, &project, &pull, &updated); err != nil {
			return f, err
		}
		f.problems = append(f.problems, observation{kind: "stuck_review_operation", subject: id, severity: "warning", escalate: unreadEscalate, detail: fmt.Sprintf("%s PR #%d: a Hosted review that finished %s could not be read. This is a FireController import fault: fix the decoder and recover the capture (review_hosted_recover); the Hosted lane is held until then or until the hold is released with a reason.", project, pull, ago(now, updated))})
	}
	if err = unread.Err(); err != nil {
		return f, err
	}
	unread.Close()
	faults, err := tx.QueryContext(ctx, `SELECT o.id,p.name,o.pull_number,o.channel,o.state,o.reason,o.updated_at FROM review_operations o JOIN projects p ON p.id=o.project_id
 WHERE `+reviewexec.FaultStopSQL("o")+` AND o.updated_at<? AND o.updated_at>=? AND NOT `+reviewexec.HostedPullClosedSQL("o")+` AND NOT (o.state='failed' AND `+reviewexec.HostedUnreadUndecidedSQL("o")+`)
 AND NOT EXISTS(SELECT 1 FROM review_operations n WHERE n.project_id=o.project_id AND n.pull_number=o.pull_number AND n.channel=o.channel AND n.id<>o.id AND (n.created_at>o.created_at OR n.created_at=o.created_at AND n.id>o.id))
 ORDER BY o.updated_at LIMIT ?`, stamp(now.Add(-faultStopAfter)), stamp(now.Add(-faultStopMaxAge)), stuckLimit)
	if err != nil {
		return f, err
	}
	defer faults.Close()
	for faults.Next() {
		var id, project, channel, state, reason, updated string
		var pull int64
		if err = faults.Scan(&id, &project, &pull, &channel, &state, &reason, &updated); err != nil {
			return f, err
		}
		f.problems = append(f.problems, observation{kind: "stuck_review_operation", subject: id, severity: "warning", detail: fmt.Sprintf("%s PR #%d: the %s review stopped %s (%s %s) and nothing newer has run. This is not a normal wait; check the operation, fix the cause and request the review again.", project, pull, channelName(channel), ago(now, updated), state, reason)})
	}
	return f, faults.Err()
}

// blockedReviews turns review lanes held on an owner-fixed reason into owned
// conditions for the PR's review owner. The subject names the PR head, so a
// new push clears the old condition and starts afresh.
func blockedReviews(ctx context.Context, tx *sql.Tx, now time.Time) (finding, error) {
	f := finding{kind: "review_blocked", ok: true}
	pulls, err := reviewexec.BlockedPulls(ctx, tx, now.Add(-blockedLaneFresh))
	if err != nil {
		return f, err
	}
	for _, p := range pulls {
		owner := p.Recipient
		if owner == "" {
			if owner, err = reviews.FollowerNoticeRecipient(ctx, tx, p.ProjectID, p.PullNumber, false); err != nil {
				return f, err
			}
		}
		lanes := strings.Join(p.Lanes, " and ")
		detail := fmt.Sprintf("%s PR #%d at %s: the %s review lane is held (%s) and cannot review it.", p.ProjectName, p.PullNumber, p.Head[:12], lanes, p.Reason)
		if p.Reason == "parent_moved" {
			detail += " The PR head does not contain its parent PR's current head, or GitHub kept an old base commit the controller's same-base repair could not refresh. Restack this PR onto its parent's current head and push (pushes resolve this), or reapply the same base if the head already contains the parent."
		}
		if conflict := reviewexec.RestackConflict(p.ProjectID, p.PullNumber, p.Head); conflict != "" {
			// Auto-restack hit a conflict: same condition, reworded in place.
			detail = fmt.Sprintf("%s PR #%d at %s: %s", p.ProjectName, p.PullNumber, p.Head[:12], conflict)
		}
		if p.Reason == "target_changed" {
			detail = fmt.Sprintf("%s PR #%d: your %s review request was for head %s, but the PR moved to a new head before the review started, so it was not run. If you still want it, ask again for the current head; nothing else will.", p.ProjectName, p.PullNumber, lanes, p.Head[:12])
		}
		if p.Reason == reviewexec.HostedReplyWaitReason {
			detail += " CodeRabbit did not answer FireController's rate-limit query through the reply wait and its one re-ask, or the retry chain reached its cap. Check CodeRabbit on the PR, then make one fresh Hosted review request; a newer request, a new push or closing the PR clears this."
		}
		if owner == "" {
			// Nobody to remind: recorded unowned, it goes straight to the
			// stuck work line, never to a notice, health issue or push.
			detail = "No review owner is assigned to this PR. " + detail
		}
		f.problems = append(f.problems, observation{kind: "review_blocked", subject: fmt.Sprintf("%s #%d %s %s", p.ProjectID, p.PullNumber, p.Head[:12], p.Reason), severity: "warning", detail: detail, project: p.ProjectID, recipient: owner})
	}
	return f, nil
}

// push sends due critical pushes and clear notices. A failed push leaves
// last_push_at unchanged so the next tick retries.
func (m *Monitor) push(ctx context.Context, now time.Time) error {
	if m.config.Pusher == nil {
		return nil
	}
	type due struct {
		issue Issue
		clear bool
	}
	var pending []due
	err := m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+issueColumns+`,clear_pushed_at FROM instance_health_issues
 WHERE `+operatorIssue+` AND (state='open' AND severity='critical' AND (last_push_at='' OR last_push_at<=?)
 OR state='resolved' AND last_push_at<>'' AND clear_pushed_at='' AND resolved_at>=?) LIMIT 20`, stamp(now.Add(-pushRepeatAfter)), stamp(now.Add(-7*24*time.Hour)))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var i Issue
			var cleared string
			if err = rows.Scan(&i.ID, &i.Kind, &i.Subject, &i.Severity, &i.State, &i.FirstSeenAt, &i.LastSeenAt, &i.Occurrences, &i.Detail, &i.ResolvedAt, &i.ResolutionNote, &i.NotifiedAt, &i.Reminders, &i.LastReminderAt, &i.LastPushAt, &i.ProjectID, &i.Recipient, &i.EscalatedAt, &cleared); err != nil {
				return err
			}
			pending = append(pending, due{i, i.State == "resolved"})
		}
		return rows.Err()
	})
	if err != nil || len(pending) == 0 {
		return err
	}
	var failed error
	for _, item := range pending {
		title, priority, body := "FireController critical: "+item.issue.Name(), "urgent", item.issue.Detail+" Issue "+item.issue.ID+" opened "+item.issue.FirstSeenAt+"."
		column := "last_push_at"
		if item.clear {
			title, priority, body, column = "FireController cleared: "+item.issue.Name(), "default", "Resolved "+item.issue.ResolvedAt+" ("+item.issue.ResolutionNote+"). Issue "+item.issue.ID+".", "clear_pushed_at"
		}
		if err := m.config.Pusher.Send(ctx, title, priority, body); err != nil {
			failed = err
			continue
		}
		at := stamp(m.config.Now())
		if err := m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE instance_health_issues SET `+column+`=? WHERE id=?`, at, item.issue.ID)
			return err
		}); err != nil {
			return err
		}
	}
	return failed
}

// TestPush sends one test notice, at most once a minute.
func (m *Monitor) TestPush(ctx context.Context) error {
	if m == nil || m.config.Pusher == nil {
		return core.Fail("health_push_unconfigured", "No health push topic is configured on this instance.", 409)
	}
	m.mu.Lock()
	if now := time.Now(); now.Sub(m.lastTestPush) < time.Minute {
		m.mu.Unlock()
		return core.Fail("rate_limited", "A test push was sent within the last minute.", 429)
	} else {
		m.lastTestPush = now
	}
	m.mu.Unlock()
	if err := m.config.Pusher.Send(ctx, "FireController test alert", "default", "Test push from FireController instance health. No action needed."); err != nil {
		return core.Fail("health_push_failed", "The test push could not be delivered.", 502)
	}
	return nil
}

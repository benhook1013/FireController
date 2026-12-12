package reviews

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

// NotificationSchemaSQL owns current worker preferences, independently of the
// immutable review-history schema and its expensive startup backfill.
func NotificationSchemaSQL() []string {
	return []string{`CREATE TABLE review_pr_followers (
 project_id TEXT NOT NULL REFERENCES projects(id),
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 worker_id TEXT NOT NULL,
 mode TEXT NOT NULL CHECK(mode IN ('auto','follow','muted')),
 revision INTEGER NOT NULL CHECK(revision>=1),
 updated_at TEXT NOT NULL,
 PRIMARY KEY(project_id,pull_number,worker_id),
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id)
);`}
}

func EnsureNotificationSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_notifications", NotificationSchemaSQL())
}

type Following struct {
	ProjectID  string `json:"project_id"`
	PullNumber int64  `json:"pull_number"`
	WorkerID   string `json:"worker_id"`
	Mode       string `json:"mode"`
	Revision   int64  `json:"revision"`
	Tracked    bool   `json:"tracked"`
}

func ReadFollowing(ctx context.Context, q HistoryQuery, project, worker string, number int64) (Following, error) {
	v := Following{ProjectID: project, PullNumber: number, WorkerID: worker, Mode: "none"}
	err := q.QueryRowContext(ctx, `SELECT mode,revision FROM review_pr_followers WHERE project_id=? AND pull_number=? AND worker_id=?`, project, number, worker).Scan(&v.Mode, &v.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err == nil && (!oneOf(v.Mode, "auto", "follow", "muted") || v.Revision < 1) {
		err = historyInconsistent()
	}
	return v, err
}

// AutoFollow records actual explicit participation and refreshes its time, so
// the latest participant owns the PR's notices. An existing explicit mute wins
// permanently until that worker deliberately follows again.
func AutoFollow(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64) error {
	if scope.WorkerID == "" {
		return nil
	}
	if number < 1 || number > 2147483647 {
		return validationError("Select a positive 32-bit PR number.")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO review_pr_followers(project_id,pull_number,worker_id,mode,revision,updated_at)
 SELECT ?,?,w.id,'auto',1,? FROM workers w WHERE w.project_id=? AND w.id=?
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)
 ON CONFLICT(project_id,pull_number,worker_id) DO UPDATE SET updated_at=excluded.updated_at WHERE mode<>'muted'`, scope.ProjectID, number, time.Now().UTC().Format(time.RFC3339Nano), scope.ProjectID, scope.WorkerID)
	return err
}

// ValidateNotificationPreferences is a read-only backup boundary; exact schema
// definitions and ordinary foreign keys remain the inspection owner's checks.
func ValidateNotificationPreferences(ctx context.Context, q HistoryQuery) error {
	var seeded string
	if err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(value)='text' AND value='1' THEN value END FROM metadata WHERE key='review_notifications:manual_seed_v1'`).Scan(&seeded); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT
 CASE WHEN typeof(f.project_id)='text' AND length(CAST(f.project_id AS BLOB)) BETWEEN 1 AND 128 THEN f.project_id END,
 CASE WHEN typeof(f.pull_number)='integer' AND f.pull_number BETWEEN 1 AND 2147483647 THEN f.pull_number END,
 CASE WHEN typeof(f.worker_id)='text' AND length(CAST(f.worker_id AS BLOB)) BETWEEN 1 AND 128 THEN f.worker_id END,
 CASE WHEN typeof(f.mode)='text' AND f.mode IN ('auto','follow','muted') THEN f.mode END,
 CASE WHEN typeof(f.revision)='integer' AND f.revision>=1 THEN f.revision END,
 CASE WHEN typeof(f.updated_at)='text' AND length(CAST(f.updated_at AS BLOB)) BETWEEN 1 AND 64 THEN f.updated_at END,
 w.id IS NOT NULL
 FROM review_pr_followers f LEFT JOIN workers w ON w.project_id=f.project_id AND w.id=f.worker_id ORDER BY f.project_id,f.pull_number,f.worker_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var project, worker, mode, updated string
		var number, revision int64
		var owner bool
		if err := rows.Scan(&project, &number, &worker, &mode, &revision, &updated, &owner); err != nil {
			return err
		}
		at, err := time.Parse(time.RFC3339Nano, updated)
		if project == "" || worker == "" || !owner || number < 1 || number > 2147483647 || !oneOf(mode, "auto", "follow", "muted") || revision < 1 || err != nil || at.IsZero() {
			return historyInconsistent()
		}
	}
	return rows.Err()
}

func publishTerminalNotices(ctx context.Context, tx *sql.Tx, scope core.Scope, snapshot, previous string, number int64, state, title string) error {
	project := scope.ProjectID
	var repository string
	if err := tx.QueryRowContext(ctx, `SELECT repository FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return err
	}
	body := fmt.Sprintf("PR #%d was %s: %s\nhttps://github.com/%s/pull/%d", number, state, title, repository, number)
	key := fmt.Sprintf("pr-terminal:%s:%d:%s", snapshot, number, state)
	attention := inbox.Attention{PullNumber: number, Kind: inbox.AttentionTerminal}
	if state != "merged" {
		return PublishFollowerNotice(ctx, tx, scope, number, key, body, attention)
	}

	// Keep the existing queue recipient, but resolve the parent and children's
	// actual PR workers independently of the project role.
	primary, err := FollowerNoticeRecipient(ctx, tx, project, number, true)
	if err != nil {
		return err
	}
	children, err := mergedNoticeChildren(ctx, tx, project, previous, snapshot, number)
	if err != nil {
		return err
	}
	sent := map[string]bool{"": true}
	send := func(worker string) error {
		if sent[worker] {
			return nil
		}
		sent[worker] = true
		_, err := inbox.PublishControllerAttention(ctx, tx, scope, key, worker, body, attention)
		return err
	}
	if err := send(primary); err != nil {
		return err
	}
	for _, pull := range append([]int64{number}, children...) {
		worker, err := ReviewOwner(ctx, tx, project, pull)
		if err != nil {
			return err
		}
		if err := send(worker); err != nil {
			return err
		}
	}
	return nil
}

// mergedNoticeChildren keeps only observed direct stack edges that survive the
// whole publication batch. The merged parent is treated as open solely for
// branch matching; the current display topology never shows it as active.
func mergedNoticeChildren(ctx context.Context, tx *sql.Tx, project, previous, current string, number int64) ([]int64, error) {
	before, repository, err := readQueueNodes(ctx, tx, project, previous)
	if err != nil {
		return nil, err
	}
	var parent PullBranches
	for i := range before {
		node := &before[i]
		if node.number == number && oneOf(node.state, "open", "closed") && node.metadata.Branches != nil {
			parent = *node.metadata.Branches
			node.state = "open"
			break
		}
	}
	if repository < 1 || parent.HeadRepositoryID != repository || parent.HeadRef == "" {
		return nil, nil
	}
	beforeParents := displayParents(before, repository)
	var candidates []int64
	for _, node := range before {
		if beforeParents[node.number] == number {
			candidates = append(candidates, node.number)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	after, currentRepository, err := readQueueNodes(ctx, tx, project, current)
	if err != nil {
		return nil, err
	}
	if currentRepository != repository {
		return nil, nil
	}
	for i := range after {
		node := &after[i]
		if node.number == number {
			if node.state != "merged" || node.metadata.Branches == nil || *node.metadata.Branches != parent {
				return nil, nil
			}
			node.state = "open"
			break
		}
	}
	afterParents := displayParents(after, repository)
	var children []int64
	for _, child := range candidates {
		if afterParents[child] == number {
			children = append(children, child)
		}
	}
	return children, nil
}

// publishCINotice tells the PR's owner that required CI finished on a head.
// The key and body depend only on the repository, PR, head and result, so a
// repeated observation of the same head result never sends a second message.
// Unowned PRs stay quiet, like merge and close notices.
// A passed result adds GitHub's merge state from the same read, so green CI
// on a PR GitHub still blocks is not reported as ready.
func publishCINotice(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64, head, state, mergeState string) error {
	result := "passed"
	if state == "failure" {
		result = "failed"
	}
	merge := ""
	if state == "success" {
		merge = mergeStateSentence(mergeState)
	}
	return publishOwnerNotice(ctx, tx, scope, number, fmt.Sprintf("pr-ci:%%s:%d:%s:%s", number, head, state), "Required CI "+result+" on PR #%d at head %s."+merge, head)
}

// publishMergeableNotice tells the PR's owner, once per head, that GitHub now
// reports a PR with passed required CI mergeable, such as after its last
// review conversation was resolved.
func publishMergeableNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64, head string) error {
	return publishOwnerNotice(ctx, tx, scope, number, fmt.Sprintf("pr-mergeable:%%s:%d:%s", number, head), "PR #%d at head %s: required CI passed and GitHub now reports it mergeable.", head)
}

// publishOwnerNotice formats key (repository) and body (PR, short head), then
// sends one Controller message to the PR's owner; unowned PRs stay quiet.
func publishOwnerNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64, key, body, head string) error {
	var repository string
	if err := tx.QueryRowContext(ctx, `SELECT repository FROM projects WHERE id=?`, scope.ProjectID).Scan(&repository); err != nil {
		return err
	}
	short := head
	if len(short) > 12 {
		short = short[:12]
	}
	body = fmt.Sprintf(body, number, short) + fmt.Sprintf("\nhttps://github.com/%s/pull/%d", repository, number)
	worker, err := FollowerNoticeRecipient(ctx, tx, scope.ProjectID, number, true)
	if err != nil || worker == "" {
		return err
	}
	_, err = inbox.PublishControllerMessageOnce(ctx, tx, scope, fmt.Sprintf(key, repository), worker, body)
	return err
}

// mergeableState is GitHub's merge-allowed states: CLEAN, plus UNSTABLE (a
// non-required check failing) and HAS_HOOKS.
func mergeableState(state string) bool {
	return state == "CLEAN" || state == "UNSTABLE" || state == "HAS_HOOKS"
}

func mergeStateSentence(state string) string {
	switch {
	case mergeableState(state):
		return " GitHub reports it mergeable."
	case state == "BLOCKED":
		return " GitHub still blocks merging (unresolved review conversations or another branch rule), so it is not ready to merge."
	case state == "DIRTY":
		return " GitHub reports merge conflicts."
	case state == "BEHIND":
		return " GitHub reports it behind its base branch."
	case state == "DRAFT":
		return " It is still a draft."
	}
	return ""
}

// metadataMergeState reads GitHub's merge state from retained pull metadata;
// unreadable metadata counts as unknown.
func metadataMergeState(raw any, state string) string {
	text, _ := raw.(string)
	m, err := ReadPullMetadata(text, state)
	if err != nil {
		return ""
	}
	return m.MergeStateStatus
}

// PublishFollowerNotice delivers a trusted transactional PR notice to one
// worker: the project's review-queue-owner role holder, else the PR's latest
// live follower (explicit review work or deliberate follow). Explicit mutes and retirement apply to
// every notice producer; the scope's acting worker never becomes an inferred
// recipient. A review notice with neither goes to the contact role holder
// unless that worker muted the PR; merge and close notices
// for unowned PRs stay quiet. See docs/review-notifications.md.
func PublishFollowerNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64, key, body string, attention ...inbox.Attention) error {
	if number < 1 || number > 2147483647 || len(attention) > 1 || len(attention) == 1 && attention[0].PullNumber != number {
		return validationError("Select a positive 32-bit PR number.")
	}
	worker, err := FollowerNoticeRecipient(ctx, tx, scope.ProjectID, number, len(attention) == 1 && attention[0].Kind == inbox.AttentionTerminal)
	if err != nil || worker == "" {
		return err
	}
	if len(attention) == 1 {
		_, err = inbox.PublishControllerAttention(ctx, tx, scope, key, worker, body, attention[0])
	} else {
		_, err = inbox.PublishControllerMessage(ctx, tx, scope, key, worker, body)
	}
	return err
}

// FollowerNoticeRecipient selects the one worker a PR review notice goes to:
// the review-queue-owner role holder, else the PR's latest live follower, else
// (except for a merged/closed notice) the contact role unless it muted the PR.
func FollowerNoticeRecipient(ctx context.Context, tx *sql.Tx, project string, number int64, terminal bool) (string, error) {
	worker, err := inbox.RoleHolder(ctx, tx, project, inbox.RoleReviewQueueOwner)
	if err != nil || worker != "" {
		return worker, err
	}
	if worker, err = ReviewOwner(ctx, tx, project, number); err != nil || worker != "" || terminal {
		return worker, err
	}
	if worker, err = inbox.RoleHolder(ctx, tx, project, inbox.RoleContact); err != nil || worker == "" {
		return worker, err
	}
	preference, err := ReadFollowing(ctx, tx, project, worker, number)
	if err != nil || preference.Mode == "muted" {
		return "", err
	}
	return worker, nil
}

// ReviewOwner returns the PR's current review owner, or "" when no live
// worker follows it.
func ReviewOwner(ctx context.Context, tx *sql.Tx, project string, number int64) (string, error) {
	// SQLite's julianday keeps only milliseconds, so two follows in the same
	// millisecond tied and the smaller worker ID won. Compare the stored
	// RFC3339Nano times in full; equal times still prefer the smaller ID.
	rows, err := tx.QueryContext(ctx, `SELECT f.worker_id,f.updated_at FROM review_pr_followers f WHERE f.project_id=? AND f.pull_number=? AND f.mode IN ('auto','follow')
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=f.project_id AND r.worker_id=f.worker_id)`, project, number)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var worker string
	var latest time.Time
	for rows.Next() {
		var id, stamp string
		if err := rows.Scan(&id, &stamp); err != nil {
			return "", err
		}
		// An unparsable legacy time ranks oldest rather than blocking notices.
		at, _ := time.Parse(time.RFC3339Nano, stamp)
		if worker == "" || at.After(latest) || at.Equal(latest) && id < worker {
			worker, latest = id, at
		}
	}
	return worker, rows.Err()
}

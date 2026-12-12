package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// A membership version is shared by execution configuration and workspace
// snapshots. References are immutable; only the version owns its ordered PRs.
func QueueMembershipSchemaSQL() []string {
	return []string{
		`CREATE TABLE review_queue_versions (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL CHECK(length(id)=64),
 queue_json TEXT NOT NULL CHECK(json_valid(queue_json) AND json_type(queue_json)='array'),
 PRIMARY KEY(project_id,id)
);`,
		`CREATE TABLE review_queue_snapshots (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 queue_version TEXT NOT NULL,
 PRIMARY KEY(project_id,snapshot_id),
 FOREIGN KEY(project_id,snapshot_id) REFERENCES review_snapshots(project_id,snapshot_id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,queue_version) REFERENCES review_queue_versions(project_id,id)
);`,
		`CREATE INDEX review_queue_snapshot_versions ON review_queue_snapshots(project_id,queue_version,snapshot_id)`,
	}
}

func EnsureQueueMembershipSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_queue_membership", QueueMembershipSchemaSQL())
}

const queueMembershipActiveKey = "review_queue_membership:active"

func QueueMembershipActive(ctx context.Context, q HistoryQuery) (bool, error) {
	var active bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM metadata WHERE key=? AND value='1')", queueMembershipActiveKey).Scan(&active)
	return active, err
}

// RetainQueueMembership deduplicates immutable orders within a project.
func RetainQueueMembership(ctx context.Context, q queueMembershipWriter, project string, numbers []int64) (string, error) {
	if numbers == nil {
		numbers = []int64{}
	}
	seen := make(map[int64]bool, len(numbers))
	for _, number := range numbers {
		if number < 1 || number > 2147483647 || seen[number] {
			return "", validationError("Queue membership must contain unique positive pull request numbers.")
		}
		seen[number] = true
	}
	body, err := json.Marshal(numbers)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(body)
	id := hex.EncodeToString(hash[:])
	if _, err = q.ExecContext(ctx, `INSERT INTO review_queue_versions(project_id,id,queue_json) VALUES(?,?,?)
 ON CONFLICT(project_id,id) DO NOTHING`, project, id, string(body)); err != nil {
		return "", err
	}
	return id, nil
}

type queueMembershipWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type queueMembershipQueryWriter interface {
	HistoryQuery
	queueMembershipWriter
}

func LinkQueueSnapshot(ctx context.Context, q queueMembershipWriter, project, snapshot, version string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO review_queue_snapshots(project_id,snapshot_id,queue_version) VALUES(?,?,?)`, project, snapshot, version)
	return err
}

// StoredQueueConfiguration replaces the wire queue array with its version
// reference. JSON field order stays stable for the historic config decoders.
func StoredQueueConfiguration(ctx context.Context, q queueMembershipQueryWriter, project, wire string, numbers []int64) (string, error) {
	active, err := QueueMembershipActive(ctx, q)
	if err != nil || !active {
		return wire, err
	}
	version, err := RetainQueueMembership(ctx, q, project, numbers)
	if err != nil {
		return "", err
	}
	var stored string
	err = q.QueryRowContext(ctx, "SELECT json_set(?, '$.queue', ?)", wire, version).Scan(&stored)
	return stored, err
}

// ResolveQueueConfiguration accepts pre-migration arrays and hydrates new
// references from the single membership store before existing validation.
func ResolveQueueConfiguration(ctx context.Context, q HistoryQuery, project, body string) (string, error) {
	var fields struct {
		Queue json.RawMessage `json:"queue"`
	}
	if json.Unmarshal([]byte(body), &fields) != nil || len(fields.Queue) == 0 || fields.Queue[0] != '"' {
		return body, nil
	}
	var version string
	if json.Unmarshal(fields.Queue, &version) != nil || len(version) != sha256.Size*2 {
		return body, nil
	}
	if _, err := hex.DecodeString(version); err != nil {
		return body, nil
	}
	active, err := QueueMembershipActive(ctx, q)
	if err != nil || !active {
		return body, err
	}
	var restored string
	err = q.QueryRowContext(ctx, `SELECT json_set(?, '$.queue', json(queue_json)) FROM review_queue_versions
 WHERE project_id=? AND id=?`, body, project, version).Scan(&restored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", historyInconsistent()
	}
	return restored, err
}

func currentExecutionQueueVersion(ctx context.Context, q HistoryQuery, project string) (string, error) {
	var version string
	err := q.QueryRowContext(ctx, `SELECT json_extract(body_json,'$.queue') FROM review_execution_config
 WHERE project_id=? ORDER BY revision DESC LIMIT 1`, project).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(version) != 64 {
		return "", historyInconsistent()
	}
	return version, nil
}

func snapshotQueue(ctx context.Context, q HistoryQuery, project, snapshot string) ([]int64, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT v.queue_json FROM review_queue_snapshots s
 JOIN review_queue_versions v ON v.project_id=s.project_id AND v.id=s.queue_version
 WHERE s.project_id=? AND s.snapshot_id=?`, project, snapshot).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var numbers []int64
	if err = json.Unmarshal([]byte(raw), &numbers); err != nil || numbers == nil {
		return nil, historyInconsistent()
	}
	return numbers, nil
}

package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"time"
)

// Legacy source keys and times have independent decoded limits. Apply
// encoding-aware SQL projections before staging each page or reading a body.
const legacyProgressID = `CASE WHEN typeof(id)='text' AND octet_length(id)<=128*octet_length('a') THEN id END`
const legacyProgressTime = `CASE WHEN typeof(created_at)='text' AND octet_length(created_at)<=64*octet_length('a') THEN created_at END`

type legacyProgressKey struct {
	seconds int64
	nanos   int
	kind    int
	id      string
}

func conversionID(project, job string, kind int, id string) string {
	sum := sha256.Sum256([]byte(project + "\x00" + job + "\x00" + strconv.Itoa(kind) + "\x00" + id))
	return "job_progress_" + hex.EncodeToString(sum[:16])
}

// Startup stages only sort keys on SQLite's temporary store. Source bodies are
// read one at a time; neither a job's lifetime archive nor all jobs enter RAM.
func migrateProgress(ctx context.Context, conn *sql.Conn) error {
	// The first job seek starts strictly after ("",""). Refuse malformed
	// storage classes or empty identities before a row can fall outside the
	// traversal. Project IDs are opaque retained identities, not route
	// selectors. For job IDs, bound encoded storage before they cross into Go;
	// the paged reader still applies the decoded UTF-8 primary-ID grammar.
	var invalidJob bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs
  WHERE typeof(project_id)!='text' OR project_id=''
     OR typeof(id)!='text' OR octet_length(id) NOT BETWEEN 1 AND 128*octet_length('a') OR instr(id,char(0))!=0
     OR typeof(revision)!='integer' OR revision<1)`).Scan(&invalidJob); err != nil {
		return err
	}
	if invalidJob {
		return progressUnavailable()
	}
	// The conversion cursor starts at zero. Reject retained source rows
	// outside that domain before a cursor could silently omit them.
	for _, table := range []string{"job_checkpoints", "job_updates"} {
		var invalid bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE typeof(sequence)!='integer' OR sequence<=0)`).Scan(&invalid); err != nil {
			return err
		}
		if invalid {
			return progressUnavailable()
		}
	}
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE job_progress_conversion(seconds INTEGER NOT NULL,nanos INTEGER NOT NULL,kind INTEGER NOT NULL,id TEXT NOT NULL,PRIMARY KEY(seconds,nanos,kind,id)) WITHOUT ROWID`); err != nil {
		return err
	}
	project, id := "", ""
	for {
		rows, err := conn.QueryContext(ctx, `SELECT project_id,id,revision FROM jobs WHERE (project_id,id)>(?,?) ORDER BY project_id,id LIMIT 64`, project, id)
		if err != nil {
			return err
		}
		var batch []job
		for rows.Next() {
			var j job
			if err = rows.Scan(&j.ProjectID, &j.ID, &j.Revision); err != nil {
				break
			}
			batch = append(batch, j)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, j := range batch {
			if !validStoredJobProjectID(j.ProjectID) || !validPrimaryID(j.ID) || j.Revision < 1 {
				return progressUnavailable()
			}
			if err := seedEmptyProgress(ctx, conn, j); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM job_progress_conversion`); err != nil {
				return err
			}
			for kind, table := range []string{"job_checkpoints", "job_updates"} {
				var after int64
				for {
					rows, err := conn.QueryContext(ctx, `SELECT sequence,`+legacyProgressID+`,`+legacyProgressTime+` FROM `+table+` WHERE project_id=? AND job_id=? AND sequence>? ORDER BY sequence LIMIT 64`, j.ProjectID, j.ID, after)
					if err != nil {
						return err
					}
					type key struct {
						sequence int64
						id, at   sql.NullString
					}
					var keys []key
					for rows.Next() {
						var k key
						if err = rows.Scan(&k.sequence, &k.id, &k.at); err != nil {
							break
						}
						keys = append(keys, k)
					}
					if err == nil {
						err = rows.Err()
					}
					rows.Close()
					if err != nil {
						return err
					}
					for _, k := range keys {
						at, err := time.Parse(time.RFC3339Nano, k.at.String)
						if !k.at.Valid || !k.id.Valid || err != nil || !contextTime(k.at.String) || !validPrimaryID(k.id.String) || k.sequence <= after {
							return progressUnavailable()
						}
						if _, err := conn.ExecContext(ctx, `INSERT INTO job_progress_conversion VALUES(?,?,?,?)`, at.Unix(), at.Nanosecond(), kind, k.id.String); err != nil {
							return err
						}
						after = k.sequence
					}
					if len(keys) < 64 {
						break
					}
				}
			}
			current := emptyProgress()
			// Numeric UTC components preserve chronological ordering even when
			// a valid source offset places the instant outside four-digit UTC years.
			after := legacyProgressKey{seconds: math.MinInt64}
			for {
				rows, err := conn.QueryContext(ctx, `SELECT seconds,nanos,kind,id FROM job_progress_conversion WHERE (seconds,nanos,kind,id)>(?,?,?,?) ORDER BY seconds,nanos,kind,id LIMIT 64`, after.seconds, after.nanos, after.kind, after.id)
				if err != nil {
					return err
				}
				var keys []legacyProgressKey
				for rows.Next() {
					var k legacyProgressKey
					if err = rows.Scan(&k.seconds, &k.nanos, &k.kind, &k.id); err != nil {
						break
					}
					keys = append(keys, k)
				}
				if err == nil {
					err = rows.Err()
				}
				rows.Close()
				if err != nil {
					return err
				}
				for _, k := range keys {
					current, err = convertLegacyProgress(ctx, conn, j, current, k.kind, k.id)
					if err != nil {
						return err
					}
					after = k
				}
				if len(keys) < 64 {
					break
				}
			}
			project, id = j.ProjectID, j.ID
		}
		if len(batch) < 64 {
			break
		}
	}
	_, err := conn.ExecContext(ctx, `DROP TABLE job_progress_conversion`)
	return err
}

func convertLegacyProgress(ctx context.Context, q progressWriter, j job, current progress, kind int, id string) (progress, error) {
	// Pre-scan bounds apply to SQLite storage bytes, which can be twice
	// the decoded UTF-8 size. Keep the exact decoded limits below.
	var actor, worker, at string
	var revision int64
	if kind == 0 {
		row := q.QueryRowContext(ctx, `SELECT sequence,id,project_id,job_id,job_revision,actor_id,worker_id,CASE WHEN typeof(done)='text' AND octet_length(done)<=8192*octet_length('a') THEN done END,CASE WHEN typeof(next)='text' AND octet_length(next)<=8192*octet_length('a') THEN next END,CASE WHEN typeof(blocker)='text' AND octet_length(blocker)<=4096*octet_length('a') THEN blocker END,CASE WHEN typeof(evidence_json)='text' AND octet_length(evidence_json)<=65536*octet_length('a') THEN evidence_json END,`+legacyProgressTime+` FROM job_checkpoints WHERE project_id=? AND job_id=? AND id=?`, j.ProjectID, j.ID, id)
		cp, err := scanCheckpoint(row)
		if err != nil {
			return current, err
		}
		if !validContextCheckpoint(cp, j) {
			return current, progressUnavailable()
		}
		current = progress{Summary: cp.Done, Next: cp.Next, Blocker: cp.Blocker, Evidence: cp.Evidence}
		revision, actor, worker, at = cp.JobRevision, cp.ActorID, cp.WorkerID, cp.CreatedAt
	} else {
		var body, refs string
		err := q.QueryRowContext(ctx, `SELECT job_revision,actor_id,worker_id,CASE WHEN typeof(body)='text' AND octet_length(body)<=8192*octet_length('a') THEN body END,CASE WHEN typeof(evidence_json)='text' AND octet_length(evidence_json)<=65536*octet_length('a') THEN evidence_json END,`+legacyProgressTime+` FROM job_updates WHERE project_id=? AND job_id=? AND id=?`, j.ProjectID, j.ID, id).Scan(&revision, &actor, &worker, &body, &refs, &at)
		if err != nil {
			return current, err
		}
		var evidence []string
		if json.Unmarshal([]byte(refs), &evidence) != nil || evidence == nil || validateUpdate(updateRequest{ExpectedJobRevision: revision, Body: body, Evidence: evidence}) != nil {
			return current, progressUnavailable()
		}
		current.Summary, current.Evidence = body, evidence
		// Valid legacy records can exceed the new aggregate when combined. Keep
		// the whole newest narrative; earlier next/blocker survive in history/source.
		if !validProgress(current) {
			current = progress{Summary: body, Evidence: evidence}
		}
	}
	if !validPrimaryID(actor) || worker != "" && !validPrimaryID(worker) || !contextTime(at) || revision < 1 || revision > j.Revision || !validProgress(current) {
		return current, progressUnavailable()
	}
	recorded := j
	recorded.Revision = revision
	return current, storeProgress(ctx, q, recorded, current, conversionID(j.ProjectID, j.ID, kind, id), actor, worker, at)
}

// Prepared imports have at most one hundred checkpoints and retain their source
// order in the archive while deriving canonical progress in actual time order.
func seedPreparedProgress(ctx context.Context, tx *sql.Tx, j job, ids []string, checkpoints []PreparedCheckpoint) error {
	if err := seedEmptyProgress(ctx, tx, j); err != nil {
		return err
	}
	type checkpointKey struct {
		at time.Time
		id string
	}
	keys := make([]checkpointKey, len(ids))
	for i, id := range ids {
		at, err := time.Parse(time.RFC3339Nano, checkpoints[i].CreatedAt)
		if err != nil {
			return preparedJobInvalid()
		}
		keys[i] = checkpointKey{at: at, id: id}
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].at.Equal(keys[j].at) {
			return keys[i].at.Before(keys[j].at)
		}
		return keys[i].id < keys[j].id
	})
	current := emptyProgress()
	for _, k := range keys {
		var err error
		current, err = convertLegacyProgress(ctx, tx, j, current, 0, k.id)
		if err != nil {
			return err
		}
	}
	return nil
}

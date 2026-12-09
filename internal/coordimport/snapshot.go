package coordimport

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/strictjson"
	"modernc.org/sqlite"
)

// Put the explicit collation on the search values: the supported SQLite
// planner can seek the verified BINARY composite key only when the row
// comparison's left side is a tuple of bare columns.
const snapshotJobMappingPageSQL = `SELECT CASE WHEN typeof(project_id)='text' AND length(CAST(project_id AS BLOB))<=128*` + importStorageTextScale + ` THEN project_id END,CASE WHEN typeof(source)='text' AND length(CAST(source AS BLOB))<=200*` + importStorageTextScale + ` THEN source END,CASE WHEN typeof(source_key)='text' AND length(CAST(source_key AS BLOB))<=200*` + importStorageTextScale + ` THEN source_key END,CASE WHEN typeof(job_id)='text' AND length(CAST(job_id AS BLOB))<=128*` + importStorageTextScale + ` THEN job_id END,import_revision,CASE WHEN typeof(item_sha256)='text' AND length(CAST(item_sha256 AS BLOB))=64*` + importStorageTextScale + ` THEN item_sha256 END,CASE WHEN typeof(source_sha256)='text' AND length(CAST(source_sha256 AS BLOB))=64*` + importStorageTextScale + ` THEN source_sha256 END,CASE WHEN typeof(item_json)='text' AND length(CAST(item_json AS BLOB))<=262144*` + importStorageTextScale + ` THEN item_json END,CASE WHEN typeof(created_at)='text' AND length(CAST(created_at AS BLOB))<=64*` + importStorageTextScale + ` THEN created_at END FROM coordination_import_records WHERE (project_id,source,source_key)>(? COLLATE BINARY,? COLLATE BINARY,? COLLATE BINARY) ORDER BY project_id COLLATE BINARY,source COLLATE BINARY,source_key COLLATE BINARY LIMIT 25`

// Materialize only bounded keys and scalar checkpoint counts. If the aggregate
// reads item_json directly, SQLite places every full body in its grouping sorter.
const snapshotJobBudgetSQL = `WITH job_checkpoint_counts AS MATERIALIZED (
	SELECT project_id,import_revision,json_array_length(item_json,'$.checkpoints') AS checkpoints FROM coordination_import_records
)
SELECT EXISTS(SELECT 1 FROM job_checkpoint_counts GROUP BY project_id COLLATE BINARY,import_revision HAVING count(*)>25 OR sum(checkpoints)>100)`

// Normalize bounds the canonical ApplyRequest as well as ReadJSON's wire limit.
const snapshotApplyRequestBytes = 256 << 10

// SQLite passes TEXT to this private scalar as a decoded UTF-8 Go string.
// Register before any store or backup reader can open a SQLite connection.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("fc_coordimport_utf8_bytes", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if value, ok := args[0].(string); ok {
			return int64(len(value)), nil
		}
		return nil, nil
	})
}

// The canonical validation has already checked these exact serialized item
// fragments. Keep the text out of the grouping sorter by passing only lengths.
const snapshotItemByteCostSQL = `CASE WHEN ?1 THEN octet_length(item.item_json) ELSE fc_coordimport_utf8_bytes(item.item_json) END`

func validateSnapshotBatchBytes(ctx context.Context, db SnapshotReader, version int) error {
	var encoding string
	if err := db.QueryRowContext(ctx, `PRAGMA encoding`).Scan(&encoding); err != nil {
		return err
	}
	switch encoding {
	case "UTF-8", "UTF-16le", "UTF-16be":
	default:
		return conflict()
	}
	if version == 1 {
		// Preserve the predecessor's existing coarse backup check, not a new
		// wire contract for its historical job-only batches.
		scale := 1
		if encoding != "UTF-8" {
			scale = 2
		}
		var oversized bool
		if err := db.QueryRowContext(ctx, `WITH item_costs(project_id,import_revision,cost) AS MATERIALIZED (
 SELECT project_id,import_revision,octet_length(item_json)/?1 FROM coordination_import_records
 )
 SELECT EXISTS(SELECT 1 FROM item_costs GROUP BY project_id COLLATE BINARY,import_revision HAVING sum(cost)>?2)`,
			scale, snapshotApplyRequestBytes).Scan(&oversized); err != nil {
			return err
		}
		if oversized {
			return conflict()
		}
		return nil
	}
	items := `SELECT project_id,import_revision,0,` + snapshotItemByteCostSQL + ` FROM coordination_import_records item
 UNION ALL SELECT project_id,import_revision,1,` + snapshotItemByteCostSQL + ` FROM coordination_import_messages item`
	rows, err := db.QueryContext(ctx, `WITH item_costs(project_id,import_revision,is_message,cost) AS MATERIALIZED (`+items+`),
 batch_costs AS (
  SELECT project_id,import_revision,count(*) AS total,sum(is_message) AS messages,
   sum(cost) AS bytes,count(cost) AS measured FROM item_costs
  GROUP BY project_id COLLATE BINARY,import_revision
 )
 SELECT b.source,b.source_sha256,c.import_revision,c.total,c.messages,c.bytes,c.measured
 FROM batch_costs c LEFT JOIN coordination_import_batches b
 ON b.project_id COLLATE BINARY=c.project_id AND b.revision=c.import_revision`, encoding == "UTF-8")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var source, sourceHash sql.NullString
		var revision, total, messages, measured int64
		var bytes sql.NullInt64
		if err := rows.Scan(&source, &sourceHash, &revision, &total, &messages, &bytes, &measured); err != nil {
			return err
		}
		if !source.Valid || !sourceHash.Valid || !bytes.Valid || total != measured || bytes.Int64 > snapshotApplyRequestBytes {
			return conflict()
		}
		wireBytes, err := retainedApplyRequestBytes(source.String, sourceHash.String, revision-1, total-messages, messages, bytes.Int64)
		if err != nil {
			return err
		}
		if wireBytes > snapshotApplyRequestBytes {
			return conflict()
		}
	}
	return rows.Err()
}

// Use the actual wire types for mandatory JSON framing. We only retain fresh
// item fragments, and a later repository binding need not match the original;
// use the smallest valid repository ID to keep this a proven lower bound.
func retainedApplyRequestBytes(source, sourceHash string, expected, jobCount, messageCount, fragmentBytes int64) (int64, error) {
	batch := Batch{
		Version: 1, RepositoryID: 1, ExpectedRevision: &expected,
		Source: source, SourceSHA256: sourceHash, Jobs: []jobs.PreparedJob{},
	}
	// Include the optional field exactly when at least one retained message
	// makes it mandatory. Remove the one placeholder's own encoded bytes.
	placeholderSize := 0
	if messageCount > 0 {
		batch.Messages = []inbox.PreparedMessage{{}}
		placeholder, err := json.Marshal(batch.Messages[0])
		if err != nil {
			return 0, err
		}
		placeholderSize = len(placeholder)
	}
	wrapper, err := json.Marshal(ApplyRequest{PreviewSHA256: strings.Repeat("0", 64), Batch: batch})
	if err != nil {
		return 0, err
	}
	return int64(len(wrapper)-placeholderSize) + fragmentBytes + max(jobCount-1, 0) + max(messageCount-1, 0), nil
}

type SnapshotReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ValidateSnapshot checks provenance and original native rows, not current
// equality: normal later edits must remain valid and must survive restore.
func ValidateSnapshot(ctx context.Context, db SnapshotReader) error {
	if err := ValidatePhysicalSchema(ctx, db); err != nil {
		return err
	}
	// Only a concrete caller-owned transaction can retain SQL programs and
	// compose independent local edges without intervening snapshot changes.
	// Other SnapshotReader implementations keep the full ancestry path.
	tx, _ := db.(*sql.Tx)
	if tx != nil {
		queries := newSnapshotQueries(tx)
		defer queries.close()
		db = queries
	}
	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN typeof(project_id)='text' AND length(CAST(project_id AS BLOB))<=128*`+importStorageTextScale+` THEN project_id END,revision FROM coordination_import_state`)
	if err != nil {
		return err
	}
	state := map[string]int64{}
	for rows.Next() {
		var project string
		var revision int64
		if err = rows.Scan(&project, &revision); err != nil {
			break
		}
		if len(project) > 128 || revision < 1 {
			err = conflict()
			break
		}
		state[project] = revision
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for project, head := range state {
		var count, maximum int64
		if err = db.QueryRowContext(ctx, `SELECT count(*),coalesce(max(revision),0) FROM coordination_import_batches WHERE project_id COLLATE BINARY=?`, project).Scan(&count, &maximum); err != nil {
			return err
		}
		if count != head || maximum != head {
			return conflict()
		}
	}
	rows, err = db.QueryContext(ctx, `SELECT CASE WHEN typeof(project_id)='text' AND length(CAST(project_id AS BLOB))<=128*`+importStorageTextScale+` THEN project_id END,revision,CASE WHEN typeof(source)='text' AND length(CAST(source AS BLOB))<=200*`+importStorageTextScale+` THEN source END,CASE WHEN typeof(source_sha256)='text' AND length(CAST(source_sha256 AS BLOB))=64*`+importStorageTextScale+` THEN source_sha256 END,CASE WHEN typeof(payload_sha256)='text' AND length(CAST(payload_sha256 AS BLOB))=64*`+importStorageTextScale+` THEN payload_sha256 END,CASE WHEN typeof(actor_id)='text' AND length(CAST(actor_id AS BLOB))<=128*`+importStorageTextScale+` THEN actor_id END,CASE WHEN typeof(worker_id)='text' AND length(CAST(worker_id AS BLOB))<=128*`+importStorageTextScale+` THEN worker_id END,CASE WHEN typeof(created_at)='text' AND length(CAST(created_at AS BLOB))<=64*`+importStorageTextScale+` THEN created_at END FROM coordination_import_batches`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var project, source, sourceHash, payloadHash, actor, worker, at string
		var revision int64
		if err = rows.Scan(&project, &revision, &source, &sourceHash, &payloadHash, &actor, &worker, &at); err != nil {
			break
		}
		parsed, e := time.Parse(time.RFC3339Nano, at)
		if len(project) > 128 || state[project] < revision || revision < 1 || source == "" || len(source) > 200 || strings.TrimSpace(source) != source || !validHash(sourceHash) || !validHash(payloadHash) || actor == "" || len(actor) > 128 || worker == "" || len(worker) > 128 || len(at) > 64 || e != nil || parsed.IsZero() {
			err = conflict()
			break
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	// Page provenance before nested original-row checks. Memory stays bounded
	// independently of retained import history, including on one SQL connection.
	type retained struct {
		project, source, key, id, hash, sourceHash, body, at string
		revision                                             int64
	}
	lastProject, lastSource, lastKey := "", "", ""
	for {
		rows, err = db.QueryContext(ctx, snapshotJobMappingPageSQL, lastProject, lastSource, lastKey)
		if err != nil {
			return err
		}
		items := make([]retained, 0, 25)
		for rows.Next() {
			var v retained
			if err = rows.Scan(&v.project, &v.source, &v.key, &v.id, &v.revision, &v.hash, &v.sourceHash, &v.body, &v.at); err != nil {
				break
			}
			items = append(items, v)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, v := range items {
			if len(v.project) > 128 || len(v.source) > 200 || len(v.key) > 200 || len(v.id) > 128 || len(v.body) > 262144 || len(v.at) > 64 || state[v.project] < 1 || v.revision < 1 || !validHash(v.sourceHash) || digest([]byte(v.body)) != v.hash || resourceID(v.project, v.source, "job", "", v.key) != v.id {
				return conflict()
			}
			var item jobs.PreparedJob
			if strictjson.Decode([]byte(v.body), &item) != nil || item.SourceKey != v.key {
				return conflict()
			}
			normalized, e := jobs.NormalizePreparedJob(item)
			if e != nil {
				return e
			}
			body, _ := json.Marshal(normalized)
			if string(body) != v.body {
				return conflict()
			}
			ids := make([]string, len(item.Checkpoints))
			for i, cp := range item.Checkpoints {
				ids[i] = resourceID(v.project, v.source, "checkpoint", item.SourceKey, cp.SourceKey)
			}
			if err = jobs.ValidatePreparedSnapshot(ctx, db, v.project, v.id, item, ids); err != nil {
				return err
			}
			var original bool
			if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM coordination_import_batches WHERE project_id COLLATE BINARY=? AND revision=? AND source COLLATE BINARY=? AND source_sha256 COLLATE BINARY=? AND created_at COLLATE BINARY=?)`, v.project, v.revision, v.source, v.sourceHash, v.at).Scan(&original); err != nil {
				return err
			}
			if !original {
				return conflict()
			}
			lastProject, lastSource, lastKey = v.project, v.source, v.key
		}
		if len(items) < 25 {
			break
		}
	}
	// Prepared job insertion is the only production writer of this reserved
	// first-revision actor. Check the reverse edge as well as each mapping's
	// original row, so a batch with other surviving items cannot conceal a
	// lost source key. Ordinary native jobs have a different first actor.
	var missingJobMapping bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_history h
 WHERE h.revision=1 AND h.actor_id COLLATE BINARY='imported-history'
 AND NOT EXISTS(SELECT 1 FROM coordination_import_records r
  WHERE r.project_id COLLATE BINARY=h.project_id AND r.job_id COLLATE BINARY=h.job_id))`).Scan(&missingJobMapping); err != nil {
		return err
	}
	if missingJobMapping {
		return conflict()
	}
	version, err := importVersion(ctx, db)
	if err != nil {
		return err
	}
	if err = validateImportedMessageCoverage(ctx, db, version); err != nil {
		return err
	}
	if version == 2 {
		if err = validateMessageSnapshot(ctx, db, state, tx); err != nil {
			return err
		}
	}
	// Every retained mapping has already been matched to its exact batch.
	// Count occupied groups once instead of scanning a project's mappings
	// from the beginning for each of its revisions.
	query := `SELECT project_id COLLATE BINARY,import_revision FROM coordination_import_records GROUP BY project_id COLLATE BINARY,import_revision`
	if version == 2 {
		query += ` UNION SELECT project_id COLLATE BINARY,import_revision FROM coordination_import_messages GROUP BY project_id COLLATE BINARY,import_revision`
	}
	var incomplete bool
	if err = db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM coordination_import_batches)<>(SELECT count(*) FROM (`+query+`))`).Scan(&incomplete); err != nil {
		return err
	}
	if incomplete {
		return conflict()
	}
	// The preceding canonical row checks make the JSON array lengths safe to
	// aggregate. Live admission uses the same limits per source revision.
	if err = db.QueryRowContext(ctx, snapshotJobBudgetSQL).Scan(&incomplete); err != nil {
		return err
	}
	if incomplete {
		return conflict()
	}
	return validateSnapshotBatchBytes(ctx, db, version)
}

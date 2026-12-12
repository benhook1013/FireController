package backup

import (
	"context"
	"database/sql"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

// Bind schema-eight keys, checks, sequence allocation and indexes to the job
// owner's exact DDL. Older bundles are inspected at their retained version.
func validateUnifiedJobProgressPhysicalSchema(ctx context.Context, db sqlReader, retentionIndex bool) error {
	mismatch := func() error {
		if ctx.Err() != nil {
			return unavailable()
		}
		return invalid()
	}

	type object struct{ kind, definition string }
	expected := map[string]object{}
	definitions := jobs.ProgressSchemaSQL()
	if retentionIndex {
		definitions = append(definitions, jobs.ProgressRetentionIndexSQL)
	}
	for _, definition := range definitions {
		fields := strings.Fields(definition)
		if len(fields) < 4 || fields[0] != "CREATE" {
			return mismatch()
		}
		var kind, name string
		switch fields[1] {
		case "TABLE":
			kind, name = "table", strings.SplitN(fields[2], "(", 2)[0]
		case "INDEX":
			kind, name = "index", fields[2]
		default:
			return mismatch()
		}
		if _, duplicate := expected[name]; duplicate {
			return mismatch()
		}
		expected[name] = object{kind, historyDefinitionSQL(definition)}
	}
	if len(expected) != len(definitions) {
		return mismatch()
	}
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name END,CASE WHEN length(CAST(sql AS BLOB))<=8192 THEN sql END FROM sqlite_schema WHERE tbl_name IN ('job_progress','job_progress_history') AND (type='table' OR (type='index' AND sql IS NOT NULL)) LIMIT ?`, len(expected)+1)
	if err != nil {
		return mismatch()
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind, name string
		var definition sql.NullString
		if rows.Scan(&kind, &name, &definition) != nil || !definition.Valid || seen[name] {
			return mismatch()
		}
		wanted, ok := expected[name]
		if !ok || kind != wanted.kind || historyDefinitionSQL(definition.String) != wanted.definition {
			return mismatch()
		}
		seen[name] = true
	}
	if rows.Err() != nil || len(seen) != len(expected) {
		return mismatch()
	}
	return nil
}

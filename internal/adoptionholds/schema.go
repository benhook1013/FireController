// Package adoptionholds retains source obligations without native review credit.
package adoptionholds

import (
	"context"
	"database/sql"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"strings"
)

func SchemaV1SQL() []string {
	return []string{
		`CREATE TABLE review_adoption_sources(project_id TEXT NOT NULL REFERENCES projects(id),namespace TEXT NOT NULL,repository_id INTEGER NOT NULL,snapshot_sha256 TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),PRIMARY KEY(project_id,namespace));`,
		`CREATE TABLE review_adoption_imports(project_id TEXT NOT NULL,namespace TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),batch_json TEXT NOT NULL,batch_sha256 TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,namespace,revision),FOREIGN KEY(project_id,namespace) REFERENCES review_adoption_sources(project_id,namespace));`,
		`CREATE TABLE review_adoption_obligations(id TEXT PRIMARY KEY,project_id TEXT NOT NULL,namespace TEXT NOT NULL,source_key TEXT NOT NULL,source_revision INTEGER NOT NULL,original_json TEXT NOT NULL,original_sha256 TEXT NOT NULL,status TEXT NOT NULL CHECK(status IN ('open','resolved')),revision INTEGER NOT NULL CHECK(revision IN (1,2)),actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(project_id,namespace,source_key),UNIQUE(id,project_id),FOREIGN KEY(project_id,namespace,source_revision) REFERENCES review_adoption_imports(project_id,namespace,revision));`,
		`CREATE TABLE review_adoption_targets(obligation_id TEXT NOT NULL,project_id TEXT NOT NULL,pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),PRIMARY KEY(obligation_id,pull_number),FOREIGN KEY(obligation_id,project_id) REFERENCES review_adoption_obligations(id,project_id));`,
		`CREATE INDEX review_adoption_targets_scope ON review_adoption_targets(project_id,pull_number,obligation_id);`,
		`CREATE INDEX review_adoption_obligations_list ON review_adoption_obligations(project_id,status,id);`,
		`CREATE TABLE review_adoption_resolutions(obligation_id TEXT PRIMARY KEY REFERENCES review_adoption_obligations(id),revision INTEGER NOT NULL CHECK(revision=2),reason TEXT NOT NULL,evidence_json TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,resolved_at TEXT NOT NULL);`,
		`CREATE TRIGGER review_adoption_targets_retain BEFORE DELETE ON review_adoption_targets BEGIN SELECT RAISE(ABORT,'retain obligation scope'); END;`,
		`CREATE TRIGGER review_adoption_targets_immutable BEFORE UPDATE ON review_adoption_targets BEGIN SELECT RAISE(ABORT,'immutable obligation scope'); END;`,
		`CREATE TRIGGER review_adoption_obligations_retain BEFORE DELETE ON review_adoption_obligations BEGIN SELECT RAISE(ABORT,'retain source obligation'); END;`,
		`CREATE TRIGGER review_adoption_originals_immutable BEFORE UPDATE OF id,project_id,namespace,source_key,source_revision,original_json,original_sha256,actor_id,worker_id,created_at ON review_adoption_obligations BEGIN SELECT RAISE(ABORT,'immutable source obligation'); END;`,
		`CREATE TRIGGER review_adoption_imports_retain BEFORE DELETE ON review_adoption_imports BEGIN SELECT RAISE(ABORT,'retain source import'); END;`,
		`CREATE TRIGGER review_adoption_imports_immutable BEFORE UPDATE ON review_adoption_imports BEGIN SELECT RAISE(ABORT,'immutable source import'); END;`,
		`CREATE TRIGGER review_adoption_resolutions_retain BEFORE DELETE ON review_adoption_resolutions BEGIN SELECT RAISE(ABORT,'retain obligation resolution'); END;`,
		`CREATE TRIGGER review_adoption_resolutions_immutable BEFORE UPDATE ON review_adoption_resolutions BEGIN SELECT RAISE(ABORT,'immutable obligation resolution'); END;`,
	}
}

func SchemaSQL() []string {
	out := SchemaV1SQL()
	out[2] = strings.Replace(out[2], "CREATE TABLE review_adoption_obligations(", `CREATE TABLE "review_adoption_obligations"(`, 1)
	out[2] = strings.Replace(out[2], "CHECK(revision IN (1,2))", "CHECK(revision>=1)", 1)
	out[6] = strings.Replace(out[6], "CREATE TABLE review_adoption_resolutions(", `CREATE TABLE "review_adoption_resolutions"(`, 1)
	out[6] = strings.Replace(out[6], "CHECK(revision=2)", "CHECK(revision>=2)", 1)
	out = append(out[:7], out[8:]...) // Current targets change only through guarded retargeting.
	return append(out,
		`CREATE TABLE review_adoption_retargets(obligation_id TEXT NOT NULL REFERENCES review_adoption_obligations(id),revision INTEGER NOT NULL CHECK(revision>=2),target_pull_number INTEGER NOT NULL CHECK(target_pull_number BETWEEN 0 AND 2147483647),targets_json TEXT NOT NULL,reason TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,changed_at TEXT NOT NULL,PRIMARY KEY(obligation_id,revision));`,
		`CREATE TRIGGER review_adoption_retargets_retain BEFORE DELETE ON review_adoption_retargets BEGIN SELECT RAISE(ABORT,'retain obligation retarget'); END;`,
		`CREATE TRIGGER review_adoption_retargets_immutable BEFORE UPDATE ON review_adoption_retargets BEGIN SELECT RAISE(ABORT,'immutable obligation retarget'); END;`,
		`CREATE TRIGGER review_adoption_targets_retain BEFORE DELETE ON review_adoption_targets WHEN NOT EXISTS(SELECT 1 FROM review_adoption_obligations o JOIN review_adoption_retargets r ON r.obligation_id=o.id AND r.revision=o.revision WHERE o.id=OLD.obligation_id AND o.project_id=OLD.project_id AND o.status='open' AND NOT EXISTS(SELECT 1 FROM json_each(r.targets_json) t WHERE t.value=OLD.pull_number)) BEGIN SELECT RAISE(ABORT,'retain current obligation scope'); END;`,
	)
}

func retargetMigrationSQL() []string {
	schema := SchemaSQL()
	return []string{
		`PRAGMA defer_foreign_keys=ON`,
		`DROP TRIGGER review_adoption_targets_retain`,
		strings.Replace(schema[2], `"review_adoption_obligations"`, "review_adoption_obligations_next", 1),
		`INSERT INTO review_adoption_obligations_next SELECT * FROM review_adoption_obligations`,
		`DROP TABLE review_adoption_obligations`,
		`ALTER TABLE review_adoption_obligations_next RENAME TO review_adoption_obligations`,
		schema[5], schema[8], schema[9],
		strings.Replace(schema[6], `"review_adoption_resolutions"`, "review_adoption_resolutions_next", 1),
		`INSERT INTO review_adoption_resolutions_next SELECT * FROM review_adoption_resolutions`,
		`DROP TABLE review_adoption_resolutions`,
		`ALTER TABLE review_adoption_resolutions_next RENAME TO review_adoption_resolutions`,
		schema[12], schema[13], schema[14], schema[15], schema[16], schema[17],
	}
}

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchemaWithBackfill(ctx, "review_adoption_obligations", [][]string{SchemaV1SQL(), retargetMigrationSQL()}, func(ctx context.Context, connection *sql.Conn) error {
		// Check the owned reference graph, including every child of the rebuilt
		// obligation and resolution parents. Unrelated domains validate their own
		// retained state; their pre-existing violations must not block this upgrade.
		for _, table := range []string{"review_adoption_sources", "review_adoption_imports", "review_adoption_obligations", "review_adoption_targets", "review_adoption_resolutions", "review_adoption_retargets"} {
			rows, err := connection.QueryContext(ctx, `PRAGMA foreign_key_check("`+table+`")`)
			if err != nil {
				return err
			}
			bad := rows.Next()
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			if bad {
				return unavailable()
			}
		}
		// Rebuilt parents satisfy the retained children. Clear SQLite's deferred
		// DROP bookkeeping only after checking the actual reference graph.
		_, err := connection.ExecContext(ctx, `PRAGMA defer_foreign_keys=OFF`)
		return err
	})
}

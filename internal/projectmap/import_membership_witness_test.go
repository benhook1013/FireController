package projectmap

import (
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestImportMembershipAloneWitnessesExactRevisionBoundaries(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, ddl := range []string{
		ImportSourceProofSchemaSQL(), ImportApprovalHistorySchemaSQL(), ImportApprovalRevisionIndexSchemaSQL(),
		ImportApprovalSchemaSQL(), ImportLatestApprovalSourceRevisionIndexSchemaSQL(),
		ImportFirstCaptureSchemaSQL(), ImportFirstCaptureSourceRevisionIndexSchemaSQL(),
		ImportInitialCaptureSchemaSQL(), ImportInitialCaptureSourceRevisionIndexSchemaSQL(),
		mapImportItemsVersionTwoDDL, ImportItemSourceRevisionIndexSchemaSQL(),
		ImportMembershipSchemaSQL(), ImportMembershipSourceRevisionIndexSchemaSQL(),
		ImportLatestOccurrenceSchemaSQL(), ImportLatestOccurrenceSourceRevisionIndexSchemaSQL(),
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	// This deliberately incomplete stored state is not reachable through a
	// successful import: only the immutable first membership survived.
	if _, err := db.ExecContext(ctx, `INSERT INTO project_map_import_membership
		VALUES('p','source','item','entry',3),('other','source','item','entry',50)`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		source, project string
		revision        int64
		boundary, want  bool
	}{
		{"source", "p", 2, false, true}, {"source", "p", 3, true, true},
		{"source", "p", 3, false, false}, {"source", "p", 4, true, false},
		{"unrelated", "p", 2, false, false}, {"source", "outside", 2, false, false},
	} {
		got, err := importRevisionWitnesses(ctx, db, c.project, c.source, c.revision, c.boundary)
		if err != nil || got != (importRevisionEvidence{membership: c.want}) || got.any() != c.want {
			t.Fatalf("membership-only boundary %+v: %+v / %v", c, got, err)
		}
	}
	checkPlan := func(query string) {
		t.Helper()
		rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, "p", "source", 2)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var id, parent, unused int
			var plan string
			if err := rows.Scan(&id, &parent, &unused, &plan); err != nil {
				t.Fatal(err)
			}
			found = found || strings.Contains(plan, "SEARCH project_map_import_membership USING COVERING INDEX project_map_import_membership_source_revision (project_id=? AND source_key=? AND source_revision>?)")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatal("membership lookup did not perform a covering project/source/revision range seek")
		}
	}
	for _, query := range []string{importWitnessAfterSQL, importWitnessAtOrAfterSQL} {
		checkPlan(query)
	}
}

func TestImportMembershipIndexRepairsOlderV11AndRefusesConflictingName(t *testing.T) {
	for _, conflicting := range []bool{false, true} {
		name := "missing"
		if conflicting {
			name = "conflicting"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			store, err := core.Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := jobs.EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			if err := EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			db := store.DB()
			if _, err := db.ExecContext(t.Context(), `DROP TABLE project_map_import_latest_occurrences;
 DROP INDEX project_map_import_membership_source_revision;
 UPDATE metadata SET value='11' WHERE key='schema:project_map'`); err != nil {
				t.Fatal(err)
			}
			if conflicting {
				if _, err := db.ExecContext(t.Context(), strings.Replace(ImportMembershipSourceRevisionIndexSchemaSQL(), "source_revision)", "item_key)", 1)); err != nil {
					t.Fatal(err)
				}
			}
			err = EnsureSchema(t.Context(), store)
			wantStamp := "12"
			if conflicting {
				var domain *core.Error
				if !errors.As(err, &domain) || domain.Code != "schema_invalid" {
					t.Fatalf("accepted incompatible name: %v", err)
				}
				wantStamp = "11"
			} else {
				if err != nil {
					t.Fatalf("old v11 without derived index: %v", err)
				}
				var ddl string
				if err := db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema WHERE name='project_map_import_membership_source_revision'`).Scan(&ddl); err != nil || !SchemaDefinitionsMatch(ddl, ImportMembershipSourceRevisionIndexSchemaSQL()) {
					t.Fatalf("startup installed wrong membership index: %q, %v", ddl, err)
				}
			}
			var stamp string
			if err := db.QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&stamp); err != nil || stamp != wantStamp {
				t.Fatalf("wrong schema version: got %q want %q, %v", stamp, wantStamp, err)
			}
		})
	}
}

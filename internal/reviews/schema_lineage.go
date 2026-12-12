package reviews

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func reviewSchemaDefinition(body string) string {
	return strings.TrimSuffix(strings.TrimSpace(body), ";")
}

// Versions 10 and 11 were assigned independently by the released main/review
// slices and the integrated development lineage. Recognize their exact physical
// prerequisites before interpreting pending version numbers. Never rewind the
// stamp or rewrite retained review bodies; ordinary migrations converge at 13 and continue from there.
func reconcileReviewSchemaLineage(ctx context.Context, conn *sql.Conn, version int) error {
	if version < 10 {
		return nil
	}
	incompatible := func() error {
		return core.Fail("schema_incompatible", "The retained reviews schema does not match a supported migration lineage; no migration was applied.", 500)
	}
	definition := func(name, kind string) (string, error) {
		var actualKind, body string
		err := conn.QueryRowContext(ctx, `SELECT type,sql FROM sqlite_schema WHERE name=?`, name).Scan(&actualKind, &body)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if actualKind != kind {
			return "", incompatible()
		}
		return reviewSchemaDefinition(body), nil
	}
	pull, err := definition("review_pull_versions", "table")
	if err != nil {
		return err
	}
	view, err := definition("review_pulls", "view")
	if err != nil {
		return err
	}
	oldPull := pull == reviewSchemaDefinition(HistorySchemaSQLV10()[0]) && view == reviewSchemaDefinition(HistoryReadViewSQLV10()["review_pulls"])
	selectedPull := pull == reviewSchemaDefinition(HistorySchemaSQL()[0]) && view == reviewSchemaDefinition(HistoryReadViewSQL()["review_pulls"])
	canonical, err := QueueMembershipActive(ctx, conn)
	if err != nil {
		return err
	}
	if canonical {
		members, err := definition("review_queue_pulls", "view")
		if err != nil {
			return err
		}
		selectedPull = version == 14 && pull == reviewSchemaDefinition(CanonicalQueuePullVersionTableSQL()) &&
			view == reviewSchemaDefinition(CanonicalQueuePullViewSQL()) && members == reviewSchemaDefinition(CanonicalQueueMembersViewSQL())
		oldPull = false
	}
	if !oldPull && !selectedPull {
		return incompatible()
	}
	table, err := definition("review_hosted_discovery_state", "table")
	if err != nil {
		return err
	}
	index, err := definition("review_run_versions_external_source", "index")
	if err != nil {
		return err
	}
	frontier := table == reviewSchemaDefinition(ExternalHostedSchemaSQL()[0]) && index == reviewSchemaDefinition(ExternalHostedSchemaSQL()[1])
	absentFrontier := table == "" && index == ""
	if !frontier && !absentFrontier {
		return incompatible()
	}
	var repair []string
	switch version {
	case 10:
		if !oldPull {
			return incompatible()
		}
		if absentFrontier {
			repair = ExternalHostedSchemaSQL()
		} // main v10: completed counters, no discovery.
	case 11:
		if !frontier {
			return incompatible()
		}
		if oldPull {
			repair = deliverySelectionMigrationSQL()
		} // review slice v11: discovery, no Delivery.
	case 12, 13, 14:
		if !frontier || !selectedPull {
			return incompatible()
		}
		type schemaObject struct{ name, kind, expected string }
		var required []schemaObject
		switch version {
		case 13:
			// The text split reads the retained operational proof column.
			// Refuse a v12 shape stamped as v13 before applying any DDL.
			for _, table := range HistorySchemaSQLV13() {
				if strings.HasPrefix(table, "CREATE TABLE review_finding_versions ") {
					required = append(required, schemaObject{"review_finding_versions", "table", table})
					break
				}
			}
			required = append(required, schemaObject{"review_findings", "view", HistoryReadViewSQLV13()["review_findings"]})
		case 14:
			required = append(required,
				schemaObject{"review_finding_texts", "table", findingTextTableSQL},
				schemaObject{"review_finding_versions", "table", findingVersionTableSQL},
				schemaObject{"review_findings", "view", HistoryReadViewSQL()["review_findings"]},
			)
		}
		if version >= 13 {
			required = append(required, schemaObject{"review_runs", "view", HistoryReadViewSQL()["review_runs"]})
		}
		for _, object := range required {
			actual, err := definition(object.name, object.kind)
			if err != nil {
				return err
			}
			if actual != reviewSchemaDefinition(object.expected) {
				return incompatible()
			}
		}
	default:
		return incompatible()
	}
	for _, statement := range repair {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

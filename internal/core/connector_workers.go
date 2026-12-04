package core

import (
	"context"
	"database/sql"
)

// MaxConnectorWorkers bounds the workers one connector may act as in one
// project, including its original bound worker.
const MaxConnectorWorkers = 16

// ConnectorWorkersDomain stores the additional workers a connector credential
// may act as in a project it is bound to. The original connector_credentials
// row stays the first worker; each call by a multi-worker connector names its
// acting worker. See docs/remote-mcp.md#several-workers.
const ConnectorWorkersDomain = "connector_workers"

const connectorWorkerGrantsV1Table = `CREATE TABLE connector_worker_grants(credential_id TEXT NOT NULL,project_id TEXT NOT NULL,worker_id TEXT NOT NULL,PRIMARY KEY(credential_id,project_id,worker_id),FOREIGN KEY(credential_id,project_id) REFERENCES grants(credential_id,project_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`

// ConnectorWorkersSchemaSQL returns the canonical domain objects. Grants are
// only ever inserted, in the transaction that issues the credential, after
// GrantConnectorWorker checks the bound worker, the bound and the bound count.
func ConnectorWorkersSchemaSQL() []string {
	return []string{connectorWorkerGrantsV1Table}
}

func (s *Store) ensureConnectorWorkers(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, ConnectorWorkersDomain, [][]string{ConnectorWorkersSchemaSQL()}, checkAdministrationVersions, nil)
}

// GrantConnectorWorker lets a connector credential also act as worker in a
// project it is already bound to. It belongs to the same write transaction
// that issues the credential.
func GrantConnectorWorker(ctx context.Context, tx *sql.Tx, id, project, worker string) error {
	if err := CheckActiveWorker(ctx, tx, project, worker); err != nil {
		return err
	}
	var bound, count int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM connector_credentials WHERE credential_id=? AND project_id=? AND worker_id=?),
		(SELECT count(*) FROM connector_worker_grants WHERE credential_id=? AND project_id=?)`, id, project, worker, id, project).Scan(&bound, &count); err != nil {
		return err
	}
	if bound != 0 || count >= MaxConnectorWorkers-1 {
		return Fail("validation_failed", "A connector may act as at most sixteen distinct workers per project.", 400)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO connector_worker_grants(credential_id,project_id,worker_id) VALUES(?,?,?)`, id, project, worker)
	return err
}

// connectorWorkers returns the bound worker first, then the additional
// active workers, for one credential binding.
func connectorWorkers(ctx context.Context, q rowsQuerier, credential, project, bound string) ([]string, error) {
	workers := []string{bound}
	rows, err := q.QueryContext(ctx, `SELECT g.worker_id FROM connector_worker_grants g
		WHERE g.credential_id=? AND g.project_id=?
		AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=g.project_id AND r.worker_id=g.worker_id)
		ORDER BY g.worker_id LIMIT ?`, credential, project, MaxConnectorWorkers)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var worker string
		if err := rows.Scan(&worker); err != nil {
			return nil, storageError(err)
		}
		workers = append(workers, worker)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	return workers, nil
}

// connectorMayActAs reports whether the credential is bound to, or was also
// granted, the worker in the project.
func connectorMayActAs(ctx context.Context, q querier, credential, project, worker string) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM connector_credentials WHERE credential_id=? AND project_id=? AND worker_id=?)
		OR EXISTS(SELECT 1 FROM connector_worker_grants WHERE credential_id=? AND project_id=? AND worker_id=?)`, credential, project, worker, credential, project, worker).Scan(&ok)
	if err != nil {
		return false, storageError(err)
	}
	return ok, nil
}

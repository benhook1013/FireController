package core

import "context"

// MaxConnectorWorkers bounds the workers one connector may act as in one
// project. A connector with several workers in a project names its acting
// worker on every call; see docs/remote-mcp.md#several-workers.
const MaxConnectorWorkers = 16

// maxActingWorkers bounds the expanded worker list of an AllWorkers binding.
const maxActingWorkers = 200

// connectorMayActAs reports whether the credential may act as the worker in
// the project.
func connectorMayActAs(ctx context.Context, q querier, credential, project, worker string) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM connector_credentials WHERE credential_id=? AND project_id=? AND worker_id IN (?,'*'))
		AND EXISTS(SELECT 1 FROM workers WHERE project_id=? AND id=?)`, credential, project, worker, project, worker).Scan(&ok)
	if err != nil {
		return false, storageError(err)
	}
	return ok, nil
}

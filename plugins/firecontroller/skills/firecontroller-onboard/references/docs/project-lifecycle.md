# Project Lifecycle

This document owns how a project manager registers, shares, archives, restores and deletes a project without the instance administrator credential. It also covers restoring a retired worker and clearing a wake claim. The server, `fc`, MCP tools and the browser settings page implement it.

## Who can do what

A manager is a credential with a `manage` grant on a project. The instance administrator can do everything below as well.

| Action | Who | fc | MCP |
| --- | --- | --- | --- |
| Register a project | A personal credential (not a connector or browser session) that manages at least one active project | `projects create` | `project_create` |
| List projects | Any bearer credential; it sees the projects it holds a grant in, the administrator sees all | `projects list [--archived]` | `project_list` |
| Archive, restore | Manager of that project | `projects archive`, `projects restore` | `project_archive`, `project_restore` |
| Follow a repository transfer or rename | Manager of that project | `projects repository-set --repository OWNER/REPO` | none |
| Delete | Manager of that project, confirming its handle | `projects delete --confirm HANDLE` | `project_delete` |
| List a project's credentials | Manager | `credentials list` | `project_credentials_list` |
| Label a credential | Manager, for a credential with access to that project | `credentials label` | `project_credential_label` |
| Add an existing credential | Manager, for their own credential or one in another project they manage | `credentials add` | `project_credential_add` |
| Restore a retired worker | Project writer | `workers restore` | `worker_restore` |
| Clear a wake claim | Project writer | `workers wake-clear` | `worker_wake_location_clear` |

The browser settings page offers archive, restore and delete, the access list with revoke and add, worker creation and worker restore to a manager's browser session. Registering a project stays an `fc` or MCP operation because a browser session is scoped to one project. A browser session reaches these routes only when it was opened with manage access; any other session gets 403, which the settings panels report as "cannot manage this project" without ending the session.

## Registering a project

`POST /api/v1/projects` with `{name, repository, handle?, worker_name?, watched_branches?}` verifies the GitHub repository and creates the project. A non-administrator creator's credential receives `manage` on the new project in the same transaction, and the receipt names it as `manager_credential_id`. An optional `worker_name` creates the first worker in the same transaction and returns `worker_id`. Optional `watched_branches` (usually `main` and `develop`) start the project's [watched branch CI](instance-health.md#watched-branch-ci) list. One repository belongs to one project; a manager who is not the administrator gets `repository_already_configured` without the other project's identity.

Setup calls in the new project use the same credential. `fc` and MCP address it with `--project PROJECT_ID` or `target_project`, which sends no acting worker there. This applies to `workers create`, `workers retire`, `workers restore`, `workers wake-clear`, `credentials grant|add|list|update|revoke`, and `projects archive|restore|delete`.

## Adding an existing login or connector

`POST /api/v1/projects/{project_id}/credentials/{credential_id}` with `{permissions, worker_ids?}` gives an existing credential access to the project and keeps its token. It works for personal logins, static connector tokens and OAuth app connectors. A connector needs `worker_ids` (one to sixteen active workers, or `["*"]` for all workers including later ones); a personal login takes none. The caller must manage the target project and either be that credential or manage another project where the credential already has access, so a manager can only extend credentials they can already see. A credential that already has access here returns `credential_already_granted`; change it with the permission or worker-list updates instead. A previously revoked grant row is reused.

`GET /api/v1/projects/{project_id}/credentials` lists active grants for a manager: ID, label, `kind` (`personal` or `connector`), permissions, connector worker IDs, OAuth app name, whether it is the caller, and the handles of the credential's other projects that the caller can also read. Credentials carry no secrets or labels in this list.

A browser sign-in fixes its project list when it signs in, so it sees a newly added project after signing in again. A connector sees it on its next call through `connector_projects`.

## Labels

`PUT /api/v1/projects/{project_id}/credentials/{credential_id}/label` with `{label}` names a login or connector that has access to the project (1-80 characters; an empty label clears it). The label is stored per credential in `credential_labels`, so every project's credential list and Access panel shows the same name. It is display text only and grants nothing.

## Repository transfer or rename

GitHub keeps a repository's ID across a transfer to another owner or a rename, and redirects the old name, but the controller compares full names on every provider read and fails closed while the stored name is stale. After moving the repository, the project's manager runs `projects repository-set --repository NEW_OWNER/NAME` (`POST /api/v1/projects/{project_id}/repository` with `{"repository":"NEW_OWNER/NAME"}`). The server resolves the new name on GitHub and records it only when it is the same repository ID as the project's; a different repository is refused with `409 repository_identity_mismatch`. The receipt names the new and previous repository, and a repeat with the name already recorded is `unchanged`. Review operations that were in flight across the move may fail closed and need a fresh request, so move a repository while its review queue is idle.

## Archive and restore

`POST /api/v1/projects/{project_id}/archive` and `/restore` with `{}` toggle a `project_archives` row. While archived:

- Every write to the project, through any credential, returns `409 project_archived`. Reads keep working.
- Project lists hide it unless `include_archived=true`; project reads show `archived_at`.
- A credential that manages only archived projects cannot register new projects.
- It keeps its repository, data, grants and workers, so restore is exact.

Archiving does not stop provider work that is already running. Pause review execution first if that matters.

## Delete

`DELETE /api/v1/projects/{project_id}` with `{"confirm_handle": HANDLE}` and an idempotency key:

1. Writes a full database snapshot with SQLite `VACUUM INTO` to `<data dir>/project-deletions/<handle>-<UTC time>.sqlite` (owner-private, newest five kept).
2. Deletes, in one transaction, every row in any table with a `project_id` column, plus child rows without one that reference those rows, then the project. Retention triggers that forbid deletes are dropped and recreated with their exact SQL inside the same transaction.
3. Revokes credentials left with no active grant anywhere.

The repository is free again afterwards. The receipt (`id`, `handle`, `rows_removed`, `snapshot`) is stored outside the deleted project, so an exact retry after success returns it. The deletion continues if the client stops waiting, and it may take minutes on a large database. Deleting the project that receives instance health alerts is refused with `project_is_operations_home`.

Restoring from a deletion snapshot uses the ordinary [restore](backups.md) path with that file as the source database.

## Reviews

A new project has no review execution configuration. A manager turns reviews on with `reviews execution-configure --project PROJECT_ID --file CONFIG_JSON --key KEY` (MCP `review_execution_configure` with `target_project`), using `expected_revision` 0 and a `capability_id` the operator marked `manager_selectable` in the [review catalog](review-execution.md#operator-capabilities-and-project-configuration). Any other capability needs the instance administrator. Configuration never enrolls PRs or requests a review; automatic scheduling stays off until enabled separately.

## Workers and wake claims

`POST /api/v1/projects/{project_id}/workers/{worker_id}/restore` removes a worker's retirement if no active worker has its name (`worker_already_configured` otherwise). `DELETE /api/v1/projects/{project_id}/workers/{worker_id}/wake-location` removes the worker's [wake claim](worker-wake.md) so wakes stop until the next claim.

## Onboarding a project end to end

With a manager's own `fc` profile:

```sh
fc projects create --name NAME --repository OWNER/REPO --worker WORKER_NAME --watch-branch main --watch-branch develop --key KEY
fc credentials grant --project PROJECT_ID --credential-file /private/worker.token --permission read --permission write --key KEY
fc credentials list                       # in a project you manage: find the connector's ID
fc credentials add CREDENTIAL_ID --project PROJECT_ID --permission read --permission write --worker WORKER_ID --key KEY
```

Then create the worker's private profile and launchers as in [onboarding](onboarding.md#private-agent-setup-commands), and have its agent claim wakes.

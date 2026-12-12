# Worker role brief

## Implementation status

The role brief store, its API, typed client, CLI, MCP tools and the doctor field are implemented. The browser shows and edits it on the worker's heading details on the Delivery board.

## Contract

Each worker has one free-text role brief: who the worker is and how it works. It holds standing instructions the human gives the worker, such as what it is responsible for or what to push back on, so they survive a chat's context. There are no enforced sections; the worker keeps it tidy and may use light headings such as "Who I am" and "How I work".

`GET /api/v1/projects/{project_id}/workers/{worker_id}/role-brief` (read access) returns `{worker_id, revision, body, updated_at}`; revision 0 means none has been written. `PUT` on the same path (write access, `Idempotency-Key` required) takes `{expected_revision, body}` and replaces the whole text. The body is UTF-8 of at most 8 KiB; only TAB and newline controls are allowed. A revision conflict returns `409 role_brief_revision_conflict` with `current_revision`. Writing the current text again is `unchanged`. The current value lives in `worker_role_briefs` (jobs schema 12) with the acting principal and worker.

MCP `worker_role_read` and `worker_role_replace`, and CLI `workers role` and `workers role-set --expect-revision N (--body TEXT | --body-file PATH) --key KEY`, take an optional same-project worker (`worker_id`, `--worker`). `doctor` (CLI and MCP) includes the acting worker's `role_brief`, so an agent that starts a chat with `doctor` loads it. The brief is coordination context, never authorization.

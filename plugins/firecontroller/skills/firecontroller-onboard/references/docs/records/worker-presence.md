# Worker contact and attached clients: proof records

Executed proof, QA and validation records moved out of the [Worker contact and attached clients](../worker-presence.md) contract. They describe what was checked at the time and are not part of the contract.

## Focused proof

Prove independent projects and principals, browser exclusion, invalid and duplicate connection headers, old clients without a header, overlapping requests from one client, simultaneous distinct clients, cancellation, quiet wait lifetime, revocation, restart and bounded-capacity behavior. Verify that requests, presence reads and long waits leave durable state and message acknowledgment unchanged. The browser must handle unknown/incomplete contact, pause/job-state independence, visibility and project switches, late responses, authorization failure and cancellation. Packaged client/server proof must demonstrate contact during a real quiet wait without adding model-visible heartbeat output.

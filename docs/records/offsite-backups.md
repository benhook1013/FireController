# Offsite backups: proof records

Executed proof, QA and validation records moved out of the [Offsite backups](../offsite-backups.md) contract. They describe what was checked at the time and are not part of the contract.

## Operator commands

### Local qualification

After building `bin/fcd`, run `make offsite-smoke RCLONE=/absolute/path/to/rclone`. The workload creates a disposable loopback S3 server and synthetic credentials, invokes the actual packaged push/status/fetch commands, verifies independent cloud retention, rejected-credential retry and corrupted-download refusal, and downloads/restores both plain and crypt-wrapped bundles after removing the source database and local backup root. CI runs this workload with the pinned transport; ordinary focused Go tests cover uncertain publication, corruption, cancellation, ownership and state binding without external tools.

To check an independent local S3 implementation, supply `FC_TEST_S3_ENDPOINT=http://127.0.0.1:PORT` and synthetic `FC_TEST_S3_ACCESS_KEY`/`FC_TEST_S3_SECRET_KEY` for a disposable MinIO or equivalent fixture before invoking the same target. The workload refuses non-loopback external fixture endpoints. Bind Docker ports to loopback and remove the owned fixture afterward; no real account or hosted-controller data is needed. The integration test does not claim a provider passed merely because its backend appears in rclone's supported list.

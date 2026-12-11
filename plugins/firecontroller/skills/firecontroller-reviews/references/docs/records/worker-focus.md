# Worker Primary Job: proof records

Executed proof, QA and validation records moved out of the [Worker Primary Job](../worker-focus.md) contract. They describe what was checked at the time and are not part of the contract.

## Executed proof and limits

At clean source `93ad696dbd09d46506e4f6a4ebe3e891e170e957`, full `make check build` passed: browser type/format/lint checks and 182 tests, all Go race tests, vet, documentation checks and 19 link-checker tests, generated browser assets and all three binaries. The built binaries matched those used in the separate actual packaged proof.

Six packaged API/CLI/official-SDK MCP groups passed in 2.815 seconds using isolated local state. They exercised selection, switching, clearing, no-op and original-key replay, a lost committed response recovered across adapters, zero-revision conflicts, bounded history, status independence, atomic reassignment clearing, authorization and instance isolation, restart, and verified backup/inspection/inactive restore preserving two focus rows and nine history rows. The proof used 60 subprocesses and 103 HTTP requests; it made no external provider calls. These small local timings do not establish fleet performance.

Independent functional review also reproduced a rehashed backup with a malformed focus-table key that passed inspection and failed on a later mutation. The corrected registry rejects missing or misplaced primary keys, incorrect types, nullable required columns and unexpected defaults in both focus tables before restore writes. Ten malformed variants and valid current/older-schema controls passed focused normal/race tests.

Separate [installed QA checks](hosting.md#job-progress-qa-upgrade) verify default reads and the deployed job-progress browser. The local checkpoint does not establish physical-phone behavior, accessibility, model-host wakeup/resume or fleet guarantees. The browser displays job progress; an explicit [worker-details view](../browser-coordination.md) also reads current primary focus and deliberately opened history. Primary selection remains an API and agent-tool mutation. The predecessor was primary at that historical checkpoint. Current operational authority is recorded in [development runtime](../delivery.md#development-runtime).

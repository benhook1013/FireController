# AI Usability: proof records

Executed proof, QA and validation records moved out of the [AI Usability](../ai-usability.md) contract. They describe what was checked at the time and are not part of the contract.

## Blocked provider collection and coordination

A separate check used clean packaged runtime `923bf9c4a14517f85ceb7dc9a5739fbac318ef44` with one synthetic project and two workers. The actual CLI queued history collection in the daemon, while an owned loopback provider held its second review page closed. Four concurrent send/read lanes and four quiet typed-client waits continued during five seconds of blocked provider I/O. Twelve HTTP message creations and twelve selected inbox reads completed without errors; send p95/maximum was 14.94 ms and read p95/maximum was 6.45 ms. The four waits returned their selected quiet timeouts normally. Every message remained unseen and unacknowledged.

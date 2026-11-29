# Job Progress History

[Unified job state](job-state.md) owns current progress and the one normal update operation. Default reads contain the current progress record; older progress requires an explicit `jobs progress-history` / `job_progress_history` read. Agents do not choose between narrative updates and checkpoints or maintain both.

Schema-eight migration converts earlier checkpoint and narrative records into the canonical progress archive, retaining original source records for historical inspection. Those source archives are not another current-state authority or everyday write interface.

## Proof records

Executed proof, QA and validation records for this contract are in [records/job-checkpoints.md](records/job-checkpoints.md).

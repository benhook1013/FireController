package core

// baselineSchema creates the whole database in one step, in dependency order.
// It replaced the step-by-step migration history on 12 Dec 2026. To change the
// schema, pass the change as a step to Store.EnsureSchema for its domain (the
// version after the baseline) and make the same change here. Backup checks
// require these statements to produce exactly the sqlite_schema text that the
// steps leave behind, so copy that text back from an upgraded database.
var baselineSchema = []string{
	`CREATE TABLE metadata(key TEXT PRIMARY KEY,value TEXT NOT NULL)`,
	`CREATE TABLE projects(id TEXT PRIMARY KEY,name TEXT NOT NULL,github_repository_id INTEGER NOT NULL UNIQUE CHECK(github_repository_id>0),repository TEXT NOT NULL)`,
	`CREATE TABLE "workers"(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(project_id,id))`,
	`CREATE TABLE credentials(id TEXT PRIMARY KEY,principal_id TEXT NOT NULL UNIQUE,token_sha256 TEXT NOT NULL UNIQUE,is_admin INTEGER NOT NULL CHECK(is_admin IN(0,1)),revoked INTEGER NOT NULL CHECK(revoked IN(0,1)))`,
	`CREATE TABLE grants(credential_id TEXT NOT NULL REFERENCES credentials(id),project_id TEXT NOT NULL REFERENCES projects(id),can_read INTEGER NOT NULL CHECK(can_read IN(0,1)),can_write INTEGER NOT NULL CHECK(can_write IN(0,1)), can_manage INTEGER NOT NULL DEFAULT 0 CHECK(can_manage IN(0,1) AND (can_manage=0 OR (can_read=1 AND can_write=1))),PRIMARY KEY(credential_id,project_id))`,
	`CREATE TABLE "receipts"(instance_id TEXT NOT NULL,principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT '',PRIMARY KEY(instance_id,principal_id,project_id,operation,target,key))`,
	`CREATE TABLE events(sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),event_type TEXT NOT NULL,resource_id TEXT NOT NULL,revision INTEGER NOT NULL,actor_id TEXT NOT NULL,payload_json TEXT NOT NULL,created_at TEXT NOT NULL)`,
	`CREATE TABLE connector_credentials (
		credential_id TEXT NOT NULL REFERENCES credentials(id),
		project_id TEXT NOT NULL CHECK(project_id<>''),
		worker_id TEXT NOT NULL CHECK(worker_id<>''),
		PRIMARY KEY (credential_id,project_id,worker_id),
		FOREIGN KEY (credential_id,project_id) REFERENCES grants(credential_id,project_id)
	)`,
	`CREATE TABLE project_handles(project_id TEXT PRIMARY KEY REFERENCES projects(id),handle TEXT NOT NULL UNIQUE CHECK(length(handle) BETWEEN 1 AND 63 AND handle=lower(handle) AND handle NOT GLOB '*[^a-z0-9-]*' AND substr(handle,1,1)<>'-' AND substr(handle,-1,1)<>'-'))`,
	`CREATE TABLE worker_retirements(project_id TEXT NOT NULL REFERENCES projects(id),worker_id TEXT NOT NULL,retired_at TEXT NOT NULL,actor_id TEXT NOT NULL,PRIMARY KEY(project_id,worker_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
	`CREATE TABLE project_archives(project_id TEXT PRIMARY KEY REFERENCES projects(id),archived_at TEXT NOT NULL,actor_id TEXT NOT NULL)`,
	`CREATE TABLE credential_labels(credential_id TEXT PRIMARY KEY REFERENCES credentials(id),label TEXT NOT NULL CHECK(length(label) BETWEEN 1 AND 80),updated_at TEXT NOT NULL,actor_id TEXT NOT NULL)`,
	`CREATE TABLE project_watched_branches(project_id TEXT PRIMARY KEY REFERENCES projects(id),branches_json TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL)`,
	`CREATE TABLE jobs (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 title TEXT NOT NULL,
 brief TEXT NOT NULL,
 worker_id TEXT,
 status TEXT NOT NULL CHECK (status IN ('active', 'parked', 'blocked', 'completed')),
 revision INTEGER NOT NULL CHECK (revision >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY (project_id, id),
 FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
 FOREIGN KEY (project_id, worker_id) REFERENCES workers(project_id, id)
)`,
	`CREATE TABLE job_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id, job_id, revision),
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
)`,
	`CREATE TABLE job_checkpoints (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 done TEXT NOT NULL,
 next TEXT NOT NULL,
 blocker TEXT NOT NULL,
 evidence_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
)`,
	`CREATE TABLE job_updates (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 body TEXT NOT NULL,
 evidence_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
)`,
	`CREATE TABLE job_checklists (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 items_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id),
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
)`,
	`CREATE TABLE job_checklist_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 items_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id,revision),
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
)`,
	`CREATE TABLE worker_primary_jobs (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_id TEXT,
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
)`,
	`CREATE TABLE worker_primary_job_history (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_id TEXT,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 reason TEXT NOT NULL CHECK (reason IN ('selected','cleared','job_reassigned')),
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id,revision),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
)`,
	`CREATE TABLE worker_pause_state (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 paused INTEGER NOT NULL CHECK (paused IN (0,1)),
 reason TEXT NOT NULL CHECK (paused = 1 OR reason = ''),
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE TABLE worker_pause_history (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 paused INTEGER NOT NULL CHECK (paused IN (0,1)),
 reason TEXT NOT NULL CHECK (paused = 1 OR reason = ''),
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id,revision),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE TABLE notes (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 worker_id TEXT,
 job_id TEXT,
 phase TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('reminder','source')),
 body TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('pending','consumed','dismissed')),
 status_reason TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY (project_id,id),
 FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
)`,
	`CREATE TABLE note_revisions (
 project_id TEXT NOT NULL,
 note_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 worker_id TEXT,
 job_id TEXT,
 phase TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('reminder','source')),
 body TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('pending','consumed','dismissed')),
 status_reason TEXT NOT NULL,
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 recorded_at TEXT NOT NULL,
 PRIMARY KEY (project_id,note_id,revision),
 FOREIGN KEY (project_id,note_id) REFERENCES notes(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
)`,
	`CREATE TABLE job_summaries (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 title TEXT NOT NULL,
 body TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
)`,
	`CREATE TABLE job_summary_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 title TEXT NOT NULL,
 body TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id,revision),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
)`,
	`CREATE TABLE job_progress(project_id TEXT NOT NULL,job_id TEXT NOT NULL,job_revision INTEGER NOT NULL CHECK(job_revision>=1),summary TEXT NOT NULL,next TEXT NOT NULL,blocker TEXT NOT NULL,evidence_json TEXT NOT NULL,PRIMARY KEY(project_id,job_id),FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE)`,
	`CREATE TABLE job_progress_history(sequence INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,project_id TEXT NOT NULL,job_id TEXT NOT NULL,job_revision INTEGER NOT NULL CHECK(job_revision>=1),actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,summary TEXT NOT NULL,next TEXT NOT NULL,blocker TEXT NOT NULL,evidence_json TEXT NOT NULL,created_at TEXT NOT NULL,FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE)`,
	`CREATE TABLE job_blockers (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 blocker_job_id TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id,blocker_job_id),
 CHECK (job_id <> blocker_job_id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY (project_id,blocker_job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
)`,
	`CREATE TABLE worker_wake_locations (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 kind TEXT NOT NULL CHECK (kind IN ('codex','claude','routine')),
 host TEXT NOT NULL,
 target TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 claimed_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE TABLE worker_role_briefs (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 body TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE TABLE worker_host_wake_claims (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 generation INTEGER NOT NULL CHECK (generation >= 1),
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES worker_wake_locations(project_id,worker_id) ON DELETE CASCADE
)`,
	`CREATE TABLE worker_launches (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 instance_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 host TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('codex','claude')),
 state TEXT NOT NULL CHECK(state IN ('pending','claimed','started','failed','unknown')),
 reason TEXT NOT NULL DEFAULT '',
 chat_id TEXT NOT NULL DEFAULT '',
 launch_json TEXT NOT NULL,
 claim_key TEXT NOT NULL DEFAULT '',
 created_unix INTEGER NOT NULL,
 claimed_unix INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(project_id,id),
 UNIQUE(project_id,worker_id),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
)`,
	`CREATE INDEX worker_launch_queue ON worker_launches(project_id,instance_id,host,created_unix,id) WHERE state='pending'`,
	`CREATE TABLE project_map_import_sources (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 record_json TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 )`,
	`CREATE TABLE project_map_import_history (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 record_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key,revision),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE
 )`,
	`CREATE TABLE project_map_entries (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('workstream','return_point','section')),
 title TEXT NOT NULL,
 state TEXT NOT NULL,
 archived INTEGER NOT NULL CHECK(archived IN (0,1)),
 revision INTEGER NOT NULL CHECK(revision>=1),
 state_json TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 )`,
	`CREATE TABLE project_map_entry_history (
 project_id TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,entry_id,revision),
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 )`,
	`CREATE TABLE job_workstreams (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 )`,
	`CREATE TABLE job_workstream_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK(job_revision>=1),
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id,revision),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 )`,
	`CREATE TABLE project_map_import_items (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision)
 )`,
	`CREATE TABLE project_map_import_identities (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key,item_key),
 UNIQUE(project_id,entry_id),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 )`,
	`CREATE TABLE project_map_import_approvals (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key,item_key) REFERENCES project_map_import_identities(project_id,source_key,item_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision)
 )`,
	`CREATE TABLE project_map_import_membership (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 UNIQUE(project_id,entry_id),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE
 )`,
	`CREATE TABLE project_map_import_approval_history (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key,source_revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision)
 )`,
	`CREATE TABLE tracking_milestones (project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,key TEXT NOT NULL,state TEXT NOT NULL CHECK(state IN ('open','closed')),revision INTEGER NOT NULL CHECK(revision>=1),record_json TEXT NOT NULL,PRIMARY KEY(project_id,key))`,
	`CREATE TABLE tracking_milestone_history (project_id TEXT NOT NULL,milestone_key TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,record_json TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,milestone_key,revision),FOREIGN KEY(project_id,milestone_key) REFERENCES tracking_milestones(project_id,key) ON DELETE CASCADE)`,
	`CREATE TABLE tracking_items (project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,key TEXT NOT NULL,status TEXT NOT NULL CHECK(status IN ('planned','active','blocked','deferred','done','dropped')),milestone_key TEXT,parent_key TEXT,position INTEGER NOT NULL CHECK(position>=0),revision INTEGER NOT NULL CHECK(revision>=1),record_json TEXT NOT NULL,PRIMARY KEY(project_id,key),FOREIGN KEY(project_id,milestone_key) REFERENCES tracking_milestones(project_id,key),FOREIGN KEY(project_id,parent_key) REFERENCES tracking_items(project_id,key))`,
	`CREATE TABLE tracking_item_history (project_id TEXT NOT NULL,item_key TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,record_json TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,item_key,revision),FOREIGN KEY(project_id,item_key) REFERENCES tracking_items(project_id,key) ON DELETE CASCADE)`,
	`CREATE TABLE tracking_item_links (project_id TEXT NOT NULL,item_key TEXT NOT NULL,target_type TEXT NOT NULL CHECK(target_type IN ('job','pr','route','note','item','url')),target_ref TEXT NOT NULL,role TEXT NOT NULL CHECK(role IN ('delivers','proof','blocks','related')),PRIMARY KEY(project_id,item_key,target_type,target_ref,role),FOREIGN KEY(project_id,item_key) REFERENCES tracking_items(project_id,key) ON DELETE CASCADE)`,
	`CREATE TABLE project_presentations (
 project_id TEXT PRIMARY KEY NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 state_json TEXT NOT NULL,
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 )`,
	`CREATE TABLE project_presentation_history (
 project_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,revision),
 FOREIGN KEY(project_id) REFERENCES project_presentations(project_id) ON DELETE CASCADE
 )`,
	`CREATE TABLE operator_variable_history (
 project_id TEXT NOT NULL,
 key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 value TEXT,
 actor_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,key,revision)
 )`,
	`CREATE TABLE inbox_conversations (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL,
 root_message_id TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id,root_message_id) REFERENCES inbox_messages(project_id,id) DEFERRABLE INITIALLY DEFERRED
)`,
	`CREATE TABLE inbox_recipient_state (
 project_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 seen INTEGER NOT NULL DEFAULT 0 CHECK(seen IN (0,1)),
 acknowledged INTEGER NOT NULL DEFAULT 0 CHECK(acknowledged IN (0,1) AND acknowledged <= seen),
 revision INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
 PRIMARY KEY(project_id,message_id,worker_id),
 FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE TABLE "inbox_messages" (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL,
 conversation_id TEXT NOT NULL,
 sender_worker_id TEXT,
 origin_kind TEXT NOT NULL DEFAULT 'worker' CHECK((origin_kind='worker' AND sender_worker_id IS NOT NULL) OR (origin_kind='controller' AND sender_worker_id IS NULL AND reply_to_message_id IS NULL)),
 recipient_worker_id TEXT NOT NULL,
 reply_to_message_id TEXT,
 body TEXT NOT NULL CHECK(length(CAST(body AS BLOB)) BETWEEN 1 AND 16384),
 created_at TEXT NOT NULL, outbox_state INTEGER NOT NULL DEFAULT 0 CHECK(outbox_state BETWEEN 0 AND 3),
 UNIQUE(project_id,id),
 FOREIGN KEY(project_id,conversation_id) REFERENCES inbox_conversations(project_id,id),
 FOREIGN KEY(project_id,sender_worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(project_id,recipient_worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(project_id,reply_to_message_id) REFERENCES inbox_messages(project_id,id)
)`,
	`CREATE TABLE inbox_attention (
 project_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 0 AND 2147483647),
 lane TEXT NOT NULL CHECK(lane IN ('','cli','hosted')),
 kind TEXT NOT NULL CHECK(kind IN ('pull_terminal','automatic_stop','stop','capture','evidence','health','rounds')),
 operation_id TEXT NOT NULL,
 evidence_id TEXT NOT NULL,
 inactive INTEGER NOT NULL CHECK(inactive IN (0,1)),
 PRIMARY KEY(project_id,message_id),
 FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),
 CHECK((kind='health' AND pull_number=0 AND lane='' AND operation_id<>'' AND evidence_id='') OR
   (kind='pull_terminal' AND pull_number>0 AND lane='' AND operation_id='' AND evidence_id='') OR
   (kind='rounds' AND pull_number>0 AND lane<>'' AND operation_id='' AND evidence_id='') OR
   (kind NOT IN ('pull_terminal','health','rounds') AND pull_number>0 AND lane<>'' AND operation_id<>'' AND ((kind='evidence')=(evidence_id<>''))))
)`,
	`CREATE TABLE project_roles (project_id TEXT NOT NULL REFERENCES projects(id),role TEXT NOT NULL CHECK(length(role) BETWEEN 1 AND 63),worker_id TEXT,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL,PRIMARY KEY(project_id,role),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
	`CREATE TABLE project_role_history (sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),role TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),worker_id TEXT,actor_id TEXT NOT NULL,actor_worker_id TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(project_id,role,revision),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
	`CREATE TABLE coordination_import_state(project_id TEXT PRIMARY KEY REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>=1))`,
	`CREATE TABLE coordination_import_records(project_id TEXT NOT NULL,source TEXT NOT NULL,source_key TEXT NOT NULL,job_id TEXT NOT NULL,import_revision INTEGER NOT NULL,item_sha256 TEXT NOT NULL,source_sha256 TEXT NOT NULL,item_json TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,source,source_key),UNIQUE(project_id,job_id),FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id),FOREIGN KEY(project_id,import_revision) REFERENCES coordination_import_batches(project_id,revision) DEFERRABLE INITIALLY DEFERRED)`,
	`CREATE TABLE coordination_import_batches(project_id TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),source TEXT NOT NULL,source_sha256 TEXT NOT NULL,payload_sha256 TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,revision),FOREIGN KEY(project_id) REFERENCES projects(id))`,
	`CREATE TABLE coordination_import_messages(project_id TEXT NOT NULL,source TEXT NOT NULL,source_key TEXT NOT NULL,message_id TEXT NOT NULL,conversation_id TEXT NOT NULL,reply_message_id TEXT NOT NULL,import_revision INTEGER NOT NULL,item_sha256 TEXT NOT NULL,source_sha256 TEXT NOT NULL,item_json TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,source,source_key),UNIQUE(project_id,message_id),FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),FOREIGN KEY(project_id,conversation_id) REFERENCES inbox_conversations(project_id,id),FOREIGN KEY(project_id,import_revision) REFERENCES coordination_import_batches(project_id,revision) DEFERRABLE INITIALLY DEFERRED)`,
	`CREATE TABLE review_snapshots (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 snapshot_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 repository_id INTEGER NOT NULL CHECK (repository_id > 0),
 source TEXT NOT NULL,
 observed_at TEXT NOT NULL,
 recorded_at TEXT NOT NULL,
 payload_sha256 TEXT NOT NULL,
 PRIMARY KEY (project_id, snapshot_id),
 UNIQUE (project_id, revision)
)`,
	`CREATE TABLE review_workspace (
 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 snapshot_id TEXT NOT NULL,
 FOREIGN KEY (project_id, snapshot_id) REFERENCES review_snapshots(project_id, snapshot_id)
)`,
	`CREATE TABLE review_pull_versions (
 project_id TEXT NOT NULL,
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1),
 title TEXT NOT NULL,
 state TEXT NOT NULL,
 head_sha TEXT NOT NULL,
 base_ref TEXT NOT NULL,
 base_sha TEXT NOT NULL,
 ci_state TEXT NOT NULL,
 mergeability TEXT NOT NULL,
 complete INTEGER NOT NULL CHECK (complete IN (0,1)),
 run_count INTEGER NOT NULL CHECK (run_count >= 0),
 attempt_count INTEGER NOT NULL CHECK (attempt_count >= 0),
 recent_runs_json TEXT NOT NULL,
 latest_attempts_json TEXT NOT NULL, metadata_json TEXT NOT NULL DEFAULT '{}' CHECK (length(CAST(metadata_json AS BLOB)) <= 512),
 PRIMARY KEY (project_id,number,version_revision),
 FOREIGN KEY (project_id,version_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_run_versions (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 source TEXT NOT NULL,
 source_run_id TEXT NOT NULL,
 channel TEXT NOT NULL,
 head_sha TEXT NOT NULL,
 reviewer TEXT NOT NULL,
 scope TEXT NOT NULL,
 outcome TEXT NOT NULL,
 attributable INTEGER NOT NULL CHECK (attributable IN (0,1)),
 complete INTEGER NOT NULL CHECK (complete IN (0,1)),
 started_at TEXT NOT NULL,
 finished_at TEXT NOT NULL,
 found INTEGER NOT NULL CHECK (found >= 0),
 accepted INTEGER NOT NULL CHECK (accepted >= 0),
 routed INTEGER NOT NULL CHECK (routed >= 0),
 finalized INTEGER NOT NULL CHECK (finalized IN (0,1)),
 fixed INTEGER NOT NULL CHECK (fixed >= 0),
 coverage_limits_json TEXT NOT NULL,
 PRIMARY KEY (project_id,id,version_revision),
 UNIQUE (project_id,source,source_run_id,version_revision),
 UNIQUE (project_id,id,version_revision,pull_number),
 FOREIGN KEY (project_id,version_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_attempt_versions (
 project_id TEXT NOT NULL,
 source TEXT NOT NULL,
 source_attempt_id TEXT NOT NULL,
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 channel TEXT NOT NULL,
 head_sha TEXT NOT NULL,
 state TEXT NOT NULL,
 started_at TEXT NOT NULL,
 finished_at TEXT NOT NULL,
 duration_seconds INTEGER CHECK (duration_seconds IS NULL OR duration_seconds >= 0),
 source_run_id TEXT NOT NULL,
 trigger_id TEXT NOT NULL,
 provider_review_id TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '' CHECK (length(CAST(reason AS BLOB)) <= 128),
 PRIMARY KEY (project_id,source,source_attempt_id,version_revision),
 UNIQUE (project_id,source,source_attempt_id,version_revision,pull_number),
 FOREIGN KEY (project_id,version_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_retired_versions (
 project_id TEXT NOT NULL,
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1),
 reason TEXT NOT NULL CHECK (reason IN ('superseded','defunct')),
 PRIMARY KEY (project_id,number,version_revision),
 FOREIGN KEY (project_id,version_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_pull_memberships (
 project_id TEXT NOT NULL,
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 end_revision INTEGER CHECK (end_revision IS NULL OR end_revision > start_revision),
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1 AND version_revision <= start_revision),
 position INTEGER NOT NULL CHECK (position >= 0),
 PRIMARY KEY (project_id,number,start_revision),
 UNIQUE (project_id,number,start_revision,position),
 FOREIGN KEY (project_id,start_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,end_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,number,version_revision) REFERENCES review_pull_versions(project_id,number,version_revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_run_memberships (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 end_revision INTEGER CHECK (end_revision IS NULL OR end_revision > start_revision),
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1 AND version_revision <= start_revision),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 run_order INTEGER NOT NULL CHECK (run_order >= 0),
 PRIMARY KEY (project_id,id,start_revision),
 UNIQUE (project_id,id,start_revision,pull_number,run_order),
 FOREIGN KEY (project_id,start_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,end_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,id,version_revision,pull_number) REFERENCES review_run_versions(project_id,id,version_revision,pull_number) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_attempt_memberships (
 project_id TEXT NOT NULL,
 source TEXT NOT NULL,
 source_attempt_id TEXT NOT NULL,
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 end_revision INTEGER CHECK (end_revision IS NULL OR end_revision > start_revision),
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1 AND version_revision <= start_revision),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 position INTEGER NOT NULL CHECK (position >= 0),
 PRIMARY KEY (project_id,source,source_attempt_id,start_revision),
 UNIQUE (project_id,source,source_attempt_id,start_revision,pull_number,position),
 FOREIGN KEY (project_id,start_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,end_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,source,source_attempt_id,version_revision,pull_number) REFERENCES review_attempt_versions(project_id,source,source_attempt_id,version_revision,pull_number) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_retired_memberships (
 project_id TEXT NOT NULL,
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 end_revision INTEGER CHECK (end_revision IS NULL OR end_revision > start_revision),
 version_revision INTEGER NOT NULL CHECK (version_revision >= 1 AND version_revision <= start_revision),
 position INTEGER NOT NULL CHECK (position >= 0),
 PRIMARY KEY (project_id,number,start_revision),
 UNIQUE (project_id,number,start_revision,position),
 FOREIGN KEY (project_id,start_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,end_revision) REFERENCES review_snapshots(project_id,revision) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,number,version_revision) REFERENCES review_retired_versions(project_id,number,version_revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_current_pulls (
 project_id TEXT NOT NULL,
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 position INTEGER NOT NULL CHECK (position >= 0),
 PRIMARY KEY (project_id,number),
 UNIQUE (project_id,position),
 FOREIGN KEY (project_id,number,start_revision,position) REFERENCES review_pull_memberships(project_id,number,start_revision,position) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_current_runs (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 run_order INTEGER NOT NULL CHECK (run_order >= 0),
 PRIMARY KEY (project_id,id),
 UNIQUE (project_id,pull_number,run_order),
 FOREIGN KEY (project_id,id,start_revision,pull_number,run_order) REFERENCES review_run_memberships(project_id,id,start_revision,pull_number,run_order) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_current_attempts (
 project_id TEXT NOT NULL,
 source TEXT NOT NULL,
 source_attempt_id TEXT NOT NULL,
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 position INTEGER NOT NULL CHECK (position >= 0),
 PRIMARY KEY (project_id,source,source_attempt_id),
 UNIQUE (project_id,pull_number,position),
 FOREIGN KEY (project_id,source,source_attempt_id,start_revision,pull_number,position) REFERENCES review_attempt_memberships(project_id,source,source_attempt_id,start_revision,pull_number,position) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_current_retired (
 project_id TEXT NOT NULL,
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 start_revision INTEGER NOT NULL CHECK (start_revision >= 1),
 position INTEGER NOT NULL CHECK (position >= 0),
 PRIMARY KEY (project_id,number),
 UNIQUE (project_id,position),
 FOREIGN KEY (project_id,number,start_revision,position) REFERENCES review_retired_memberships(project_id,number,start_revision,position) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_current_totals (
 project_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 run_count INTEGER NOT NULL CHECK(run_count>=0),
 attempt_count INTEGER NOT NULL CHECK(attempt_count>=0),
 incomplete_run_count INTEGER NOT NULL CHECK(incomplete_run_count>=0 AND incomplete_run_count<=run_count), hosted_run_count INTEGER NOT NULL DEFAULT 0 CHECK(hosted_run_count>=0), cli_run_count INTEGER NOT NULL DEFAULT 0 CHECK(cli_run_count>=0), subagent_run_count INTEGER NOT NULL DEFAULT 0 CHECK(subagent_run_count>=0), manual_run_count INTEGER NOT NULL DEFAULT 0 CHECK(manual_run_count>=0),
 PRIMARY KEY(project_id,pull_number),
 FOREIGN KEY(project_id,pull_number) REFERENCES review_current_pulls(project_id,number) ON DELETE CASCADE
)`,
	`CREATE TABLE review_current_attempt_order (
 project_id TEXT NOT NULL,
 source TEXT NOT NULL,
 source_attempt_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 channel TEXT NOT NULL,
 sort_key TEXT NOT NULL,
 position INTEGER NOT NULL CHECK(position>=0),
 PRIMARY KEY(project_id,source,source_attempt_id),
 FOREIGN KEY(project_id,source,source_attempt_id) REFERENCES review_current_attempts(project_id,source,source_attempt_id) ON DELETE CASCADE
)`,
	`CREATE TABLE review_current_run_order (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 channel TEXT NOT NULL,
 outcome TEXT NOT NULL,
 finalized INTEGER NOT NULL CHECK(finalized IN(0,1)),
 run_order INTEGER NOT NULL CHECK(run_order>=0),
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id,id) REFERENCES review_current_runs(project_id,id) ON DELETE CASCADE
)`,
	`CREATE TABLE review_hosted_discovery_state (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 repository_id INTEGER NOT NULL CHECK(repository_id>0),
 pull_number INTEGER NOT NULL CHECK(pull_number>0 AND pull_number<=2147483647),
 cutoff_at TEXT NOT NULL,
 initialized_at TEXT NOT NULL,
 PRIMARY KEY(project_id,pull_number)
)`,
	`CREATE TABLE review_finding_texts (
 project_id TEXT NOT NULL,
 run_id TEXT NOT NULL,
 source_finding_id TEXT NOT NULL,
 text_revision INTEGER NOT NULL CHECK (text_revision >= 1),
 title TEXT NOT NULL,
 detail TEXT NOT NULL,
 severity TEXT NOT NULL,
 PRIMARY KEY (project_id,run_id,source_finding_id,text_revision)
)`,
	`CREATE TABLE review_finding_versions (
 project_id TEXT NOT NULL,
 run_id TEXT NOT NULL,
 run_version_revision INTEGER NOT NULL CHECK (run_version_revision >= 1),
 pull_number INTEGER NOT NULL CHECK (pull_number > 0 AND pull_number <= 2147483647),
 position INTEGER NOT NULL CHECK (position >= 0),
 source_finding_id TEXT NOT NULL,
 text_revision INTEGER NOT NULL CHECK (text_revision >= 1 AND text_revision <= run_version_revision),
 disposition TEXT NOT NULL,
 decision_reason TEXT NOT NULL,
 actor TEXT NOT NULL,
 decided_at TEXT NOT NULL,
 fix_sha TEXT NOT NULL,
 proof_note TEXT NOT NULL,
 resolved_at TEXT NOT NULL,
 route_json TEXT NOT NULL DEFAULT 'null',
 operational_proof_json TEXT NOT NULL DEFAULT 'null',
 PRIMARY KEY (project_id,run_id,run_version_revision,source_finding_id),
 UNIQUE (project_id,run_id,run_version_revision,position),
 FOREIGN KEY (project_id,run_id,run_version_revision,pull_number) REFERENCES review_run_versions(project_id,id,version_revision,pull_number) ON UPDATE NO ACTION ON DELETE NO ACTION,
 FOREIGN KEY (project_id,run_id,source_finding_id,text_revision) REFERENCES review_finding_texts(project_id,run_id,source_finding_id,text_revision) ON UPDATE NO ACTION ON DELETE NO ACTION
)`,
	`CREATE TABLE review_activity_current (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('run','attempt')),
 source TEXT NOT NULL,
 identity TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number>0),
 finish_seconds INTEGER,
 finish_nanos INTEGER,
 channel TEXT NOT NULL CHECK(channel IN ('hosted','cli')),
 classification TEXT NOT NULL CHECK(classification IN ('complete','incomplete','failed','held','interrupted','unproven','undated')),
 PRIMARY KEY(project_id,kind,source,identity),
 CHECK((classification='undated' AND finish_seconds IS NULL AND finish_nanos IS NULL) OR
       (classification<>'undated' AND finish_seconds IS NOT NULL AND finish_nanos IS NOT NULL AND finish_nanos BETWEEN 0 AND 999999999))
 )`,
	`CREATE TABLE review_activity_undated (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('run','attempt')),
 pull_number INTEGER NOT NULL CHECK(pull_number>=0),
 count INTEGER NOT NULL CHECK(count>0),
 PRIMARY KEY(project_id,kind,pull_number)
 )`,
	`CREATE TABLE review_hosted_request_times (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 run_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number>0),
 head_sha TEXT NOT NULL,
 source_run_id TEXT NOT NULL,
 requested_at TEXT NOT NULL,
 PRIMARY KEY(project_id,run_id)
)`,
	`CREATE TABLE review_pr_followers (
 project_id TEXT NOT NULL REFERENCES projects(id),
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 worker_id TEXT NOT NULL,
 mode TEXT NOT NULL CHECK(mode IN ('auto','follow','muted')),
 revision INTEGER NOT NULL CHECK(revision>=1),
 updated_at TEXT NOT NULL,
 PRIMARY KEY(project_id,pull_number,worker_id),
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE TABLE project_publications (
 project_id TEXT PRIMARY KEY NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 slug TEXT NOT NULL UNIQUE,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 manifest_json TEXT NOT NULL,
 round_salt TEXT NOT NULL,
 generation TEXT NOT NULL,
 public_revision INTEGER NOT NULL CHECK(public_revision>=0),
 public_updated_at TEXT NOT NULL,
 refresh_error TEXT NOT NULL,
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 )`,
	`CREATE TABLE public_project_snapshots (
 project_id TEXT NOT NULL,
 generation TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 content_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,generation,revision),
 FOREIGN KEY(project_id) REFERENCES project_publications(project_id) ON DELETE CASCADE
 )`,
	`CREATE TABLE review_adoption_sources(project_id TEXT NOT NULL REFERENCES projects(id),namespace TEXT NOT NULL,repository_id INTEGER NOT NULL,snapshot_sha256 TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),PRIMARY KEY(project_id,namespace))`,
	`CREATE TABLE review_adoption_imports(project_id TEXT NOT NULL,namespace TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),batch_json TEXT NOT NULL,batch_sha256 TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,namespace,revision),FOREIGN KEY(project_id,namespace) REFERENCES review_adoption_sources(project_id,namespace))`,
	`CREATE TABLE review_adoption_targets(obligation_id TEXT NOT NULL,project_id TEXT NOT NULL,pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),PRIMARY KEY(obligation_id,pull_number),FOREIGN KEY(obligation_id,project_id) REFERENCES review_adoption_obligations(id,project_id))`,
	`CREATE TABLE "review_adoption_obligations"(id TEXT PRIMARY KEY,project_id TEXT NOT NULL,namespace TEXT NOT NULL,source_key TEXT NOT NULL,source_revision INTEGER NOT NULL,original_json TEXT NOT NULL,original_sha256 TEXT NOT NULL,status TEXT NOT NULL CHECK(status IN ('open','resolved')),revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(project_id,namespace,source_key),UNIQUE(id,project_id),FOREIGN KEY(project_id,namespace,source_revision) REFERENCES review_adoption_imports(project_id,namespace,revision))`,
	`CREATE TABLE "review_adoption_resolutions"(obligation_id TEXT PRIMARY KEY REFERENCES review_adoption_obligations(id),revision INTEGER NOT NULL CHECK(revision>=2),reason TEXT NOT NULL,evidence_json TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,resolved_at TEXT NOT NULL)`,
	`CREATE TABLE review_adoption_retargets(obligation_id TEXT NOT NULL REFERENCES review_adoption_obligations(id),revision INTEGER NOT NULL CHECK(revision>=2),target_pull_number INTEGER NOT NULL CHECK(target_pull_number BETWEEN 0 AND 2147483647),targets_json TEXT NOT NULL,reason TEXT NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,changed_at TEXT NOT NULL,PRIMARY KEY(obligation_id,revision))`,
	`CREATE TABLE review_policy_config(project_id TEXT NOT NULL REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),body_json TEXT NOT NULL,actor_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,revision))`,
	`CREATE TABLE review_execution_config(project_id TEXT NOT NULL REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),body_json TEXT NOT NULL,PRIMARY KEY(project_id,revision))`,
	`CREATE TABLE review_operations(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,configuration_revision INTEGER NOT NULL,pull_number INTEGER NOT NULL,channel TEXT NOT NULL,head_sha TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL,reason TEXT NOT NULL,attempt_id TEXT NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL, capability_fingerprint TEXT NOT NULL DEFAULT '', policy_revision INTEGER NOT NULL DEFAULT 0, allow_out_of_order INTEGER NOT NULL DEFAULT 0 CHECK(allow_out_of_order IN (0,1)), override_file_limit INTEGER NOT NULL DEFAULT 0 CHECK(override_file_limit IN (0,1)), intent_predecessor_id TEXT REFERENCES review_operations(id),FOREIGN KEY(project_id,configuration_revision) REFERENCES review_execution_config(project_id,revision))`,
	`CREATE TABLE review_execution_transitions(attempt_id TEXT NOT NULL REFERENCES review_execution_attempts(id),revision INTEGER NOT NULL,state TEXT NOT NULL,reason TEXT NOT NULL,external_id TEXT NOT NULL,created_at TEXT NOT NULL, source_refusal_json TEXT NOT NULL DEFAULT 'null' CHECK(length(CAST(source_refusal_json AS BLOB))<=512),PRIMARY KEY(attempt_id,revision))`,
	`CREATE TABLE review_cli_preflight(attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),body_json TEXT NOT NULL)`,
	`CREATE TABLE review_hosted_preflight(attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),body_json TEXT NOT NULL)`,
	`CREATE TABLE review_hosted_allowance_queries(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id),operation_id TEXT NOT NULL REFERENCES review_operations(id),capability_fingerprint TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision IN (1,2)),body_json TEXT NOT NULL)`,
	`CREATE TABLE "review_execution_attempts"(id TEXT PRIMARY KEY,operation_id TEXT NOT NULL REFERENCES review_operations(id),project_id TEXT NOT NULL REFERENCES projects(id),provider TEXT NOT NULL,account TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL,anchor_json TEXT NOT NULL,intent TEXT NOT NULL,external_id TEXT NOT NULL)`,
	`CREATE TABLE review_operation_waits(operation_id TEXT PRIMARY KEY REFERENCES review_operations(id),baseline_attempt_id TEXT REFERENCES review_execution_attempts(id),retry_not_before TEXT NOT NULL DEFAULT '',paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN(0,1)),CHECK((baseline_attempt_id IS NULL AND retry_not_before='') OR (baseline_attempt_id IS NOT NULL AND retry_not_before<>'')))`,
	`CREATE TABLE "review_execution_reservations"(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id), execution_ended_at TEXT NOT NULL DEFAULT '',PRIMARY KEY(provider,repository_id,pull_number,action_class))`,
	`CREATE TABLE review_execution_evidence(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id),operation_id TEXT NOT NULL REFERENCES review_operations(id),body_json TEXT NOT NULL,fingerprint TEXT NOT NULL)`,
	`CREATE TABLE review_hosted_observations(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),attempt_id TEXT NOT NULL REFERENCES review_execution_attempts(id),operation_id TEXT NOT NULL REFERENCES review_operations(id),position INTEGER NOT NULL CHECK(position BETWEEN 1 AND 200),capture_sha256 TEXT NOT NULL,capture_bytes INTEGER NOT NULL CHECK(capture_bytes BETWEEN 1 AND 50331648),body_json TEXT NOT NULL,UNIQUE(attempt_id,capture_sha256),UNIQUE(attempt_id,position))`,
	`CREATE TABLE review_activity_evidence(attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),body_json TEXT NOT NULL CHECK(length(CAST(body_json AS BLOB))<=2048))`,
	`CREATE TABLE review_cli_evidence_recovery(evidence_id TEXT PRIMARY KEY REFERENCES review_execution_evidence(id),project_id TEXT NOT NULL REFERENCES projects(id),original_body_json TEXT NOT NULL,original_fingerprint TEXT NOT NULL,recovered_fingerprint TEXT NOT NULL,recovered_at TEXT NOT NULL)`,
	`CREATE TABLE review_hosted_submission_evidence(attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),head_sha TEXT NOT NULL CHECK(length(head_sha)=40),trigger_id TEXT NOT NULL CHECK(length(trigger_id) BETWEEN 1 AND 19),submitted_at TEXT NOT NULL CHECK(length(submitted_at) BETWEEN 20 AND 30),observed_at TEXT NOT NULL CHECK(length(observed_at) BETWEEN 20 AND 30))`,
	`CREATE TABLE review_adjudication_state(evidence_id TEXT PRIMARY KEY REFERENCES review_execution_evidence(id),project_id TEXT NOT NULL REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),body_json TEXT NOT NULL)`,
	`CREATE TABLE review_adjudication_changes(evidence_id TEXT NOT NULL REFERENCES review_execution_evidence(id),revision INTEGER NOT NULL CHECK(revision>0),project_id TEXT NOT NULL REFERENCES projects(id),actor_id TEXT NOT NULL,kind TEXT NOT NULL,finding_index INTEGER NOT NULL,input_json TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(evidence_id,revision))`,
	`CREATE TABLE review_finding_routes(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),repository_id INTEGER NOT NULL,source_evidence_id TEXT NOT NULL REFERENCES review_execution_evidence(id),finding_index INTEGER NOT NULL,source_pull_number INTEGER NOT NULL,source_head_sha TEXT NOT NULL,target_pull_number INTEGER NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>0),disposition TEXT NOT NULL,has_fix INTEGER NOT NULL CHECK(has_fix IN (0,1)),created_at TEXT NOT NULL,body_json TEXT NOT NULL)`,
	`CREATE TABLE review_finding_route_revisions(route_id TEXT NOT NULL REFERENCES review_finding_routes(id),project_id TEXT NOT NULL REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),actor_id TEXT NOT NULL,kind TEXT NOT NULL,created_at TEXT NOT NULL,body_json TEXT NOT NULL,PRIMARY KEY(route_id,revision))`,
	`CREATE TABLE review_source_refreshes(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),repository_id INTEGER NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,configuration_revision INTEGER NOT NULL,capability_id TEXT NOT NULL,capability_fingerprint TEXT NOT NULL,pull_number INTEGER NOT NULL,head_sha TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL,reason TEXT NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL,observation_json TEXT NOT NULL, include_ci INTEGER NOT NULL DEFAULT 0 CHECK(include_ci IN (0,1)), ci_observation_json TEXT NOT NULL DEFAULT 'null', include_readiness INTEGER NOT NULL DEFAULT 0 CHECK(include_readiness IN (0,1)), review_state_json TEXT NOT NULL DEFAULT 'null',FOREIGN KEY(project_id,configuration_revision) REFERENCES review_execution_config(project_id,revision))`,
	`CREATE TABLE review_checkpoint_publications(id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),evidence_id TEXT NOT NULL REFERENCES review_execution_evidence(id),state TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>0),created_at TEXT NOT NULL,body_json TEXT NOT NULL,UNIQUE(project_id,evidence_id))`,
	`CREATE TABLE review_checkpoint_revisions(publication_id TEXT NOT NULL REFERENCES review_checkpoint_publications(id),revision INTEGER NOT NULL,actor_id TEXT NOT NULL,created_at TEXT NOT NULL,body_json TEXT NOT NULL,PRIMARY KEY(publication_id,revision))`,
	`CREATE TABLE review_checkpoint_intents(publication_id TEXT NOT NULL REFERENCES review_checkpoint_publications(id),revision INTEGER NOT NULL,body_json TEXT NOT NULL,PRIMARY KEY(publication_id,revision))`,
	`CREATE TABLE review_comparison_proofs (
 operation_id TEXT NOT NULL PRIMARY KEY REFERENCES review_operations(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 pull_number INTEGER NOT NULL CHECK(pull_number>0),
 channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),
 state TEXT NOT NULL CHECK(state IN ('dirty','pending','ready')),
 repository_id INTEGER NOT NULL DEFAULT 0 CHECK(repository_id>=0),
 candidate_sha TEXT NOT NULL DEFAULT '',
 base_sha TEXT NOT NULL DEFAULT '',
 parent_sha TEXT NOT NULL DEFAULT '',
 parent_pull_number INTEGER NOT NULL DEFAULT 0 CHECK(parent_pull_number>=0),
 base_ref TEXT NOT NULL DEFAULT '',
 evidence_id TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE review_applicability(id TEXT PRIMARY KEY NOT NULL,project_id TEXT NOT NULL REFERENCES projects(id),evidence_id TEXT NOT NULL REFERENCES review_execution_evidence(id),repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,channel TEXT NOT NULL,candidate_sha TEXT NOT NULL,base_sha TEXT NOT NULL,parent_sha TEXT NOT NULL,parent_pull_number INTEGER NOT NULL,base_ref TEXT NOT NULL,body_json TEXT NOT NULL)`,
	`CREATE TABLE review_route_policy_facts (
 route_id TEXT NOT NULL PRIMARY KEY REFERENCES review_finding_routes(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 target_pull_number INTEGER NOT NULL CHECK(target_pull_number>=0),
 revision INTEGER NOT NULL CHECK(revision>0),
 active INTEGER NOT NULL CHECK(active IN (0,1)),
 pending INTEGER NOT NULL CHECK(pending IN (0,1) AND pending<=active)
)`,
	`CREATE TABLE review_route_policy_invalidations (
 project_id TEXT NOT NULL REFERENCES projects(id),
 target_pull_number INTEGER NOT NULL CHECK(target_pull_number>=0),
 route_id TEXT NOT NULL,
 PRIMARY KEY(project_id,target_pull_number,route_id)
)`,
	`CREATE TABLE review_round_operation_bindings(
 operation_id TEXT NOT NULL PRIMARY KEY REFERENCES review_operations(id),project_id TEXT NOT NULL,pull_number INTEGER NOT NULL,channel TEXT NOT NULL,epoch INTEGER NOT NULL,grant_revision INTEGER NOT NULL,
 UNIQUE(operation_id,project_id,pull_number,channel,epoch),FOREIGN KEY(project_id,pull_number,channel,grant_revision,epoch) REFERENCES review_round_changes(project_id,pull_number,channel,revision,epoch))`,
	`CREATE TABLE review_round_completions(
 operation_id TEXT NOT NULL PRIMARY KEY,evidence_id TEXT NOT NULL UNIQUE REFERENCES review_execution_evidence(id),project_id TEXT NOT NULL,pull_number INTEGER NOT NULL,channel TEXT NOT NULL,epoch INTEGER NOT NULL,
 ordinal INTEGER NOT NULL CHECK(ordinal BETWEEN 1 AND 9007199254740991),accepted INTEGER NOT NULL CHECK(accepted BETWEEN 0 AND 100),completed_at TEXT NOT NULL,
 UNIQUE(project_id,pull_number,channel,epoch,ordinal),FOREIGN KEY(operation_id,project_id,pull_number,channel,epoch) REFERENCES review_round_operation_bindings(operation_id,project_id,pull_number,channel,epoch))`,
	`CREATE TABLE review_round_controls(
 project_id TEXT NOT NULL REFERENCES projects(id),pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),
 revision INTEGER NOT NULL CHECK(revision>=1),epoch INTEGER NOT NULL CHECK(epoch>=1),grant_revision INTEGER NOT NULL CHECK(grant_revision>=1 AND grant_revision<=revision),
 closed INTEGER NOT NULL CHECK(closed IN (0,1)),minimum INTEGER NOT NULL CHECK(minimum BETWEEN 0 AND 9007199254740991),maximum INTEGER NOT NULL CHECK((maximum_unbounded=0 AND maximum BETWEEN 0 AND 9007199254740991 AND minimum<=maximum) OR (maximum_unbounded=1 AND maximum=0)),
 taper INTEGER NOT NULL CHECK(taper BETWEEN 1 AND 1000),used INTEGER NOT NULL CHECK(used BETWEEN 0 AND 9007199254740991 AND (maximum_unbounded=1 OR used<=maximum)),dry INTEGER NOT NULL CHECK(dry BETWEEN 0 AND used+initial_dry AND dry<=9007199254740991),tapered INTEGER NOT NULL CHECK(tapered IN (0,1)),
 initial_dry INTEGER NOT NULL CHECK(initial_dry BETWEEN 0 AND 1000),initially_tapered INTEGER NOT NULL CHECK(initially_tapered IN (0,1)),origin_source TEXT NOT NULL,origin_key TEXT NOT NULL,origin_sha256 TEXT NOT NULL,maximum_unbounded INTEGER NOT NULL CHECK(maximum_unbounded IN (0,1)),actor_id TEXT NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL,PRIMARY KEY(project_id,pull_number,channel),
 FOREIGN KEY(project_id,pull_number,channel,grant_revision,epoch) REFERENCES review_round_changes(project_id,pull_number,channel,revision,epoch) DEFERRABLE INITIALLY DEFERRED)`,
	`CREATE TABLE review_round_changes(
 project_id TEXT NOT NULL REFERENCES projects(id),pull_number INTEGER NOT NULL,channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),revision INTEGER NOT NULL CHECK(revision>=1),epoch INTEGER NOT NULL CHECK(epoch>=1),
 action TEXT NOT NULL CHECK(action IN ('grant','close','taper')),body_json TEXT NOT NULL,worker_id TEXT NOT NULL,
 PRIMARY KEY(project_id,pull_number,channel,revision),UNIQUE(project_id,pull_number,channel,revision,epoch))`,
	`CREATE TABLE review_round_external_credits(
 batch_id TEXT NOT NULL PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),pull_number INTEGER NOT NULL,channel TEXT NOT NULL CHECK(channel='hosted'),
 epoch INTEGER NOT NULL,revision INTEGER NOT NULL,ordinal INTEGER NOT NULL CHECK(ordinal BETWEEN 1 AND 9007199254740991),
 accepted INTEGER NOT NULL CHECK(accepted BETWEEN 0 AND 100),completed_at TEXT NOT NULL,
 UNIQUE(project_id,pull_number,channel,epoch,ordinal),FOREIGN KEY(project_id,pull_number,channel,revision,epoch) REFERENCES review_round_changes(project_id,pull_number,channel,revision,epoch))`,
	`CREATE TABLE review_round_external_members(
 project_id TEXT NOT NULL REFERENCES projects(id),run_id TEXT NOT NULL,batch_id TEXT NOT NULL REFERENCES review_round_external_credits(batch_id),PRIMARY KEY(project_id,run_id))`,
	`CREATE TABLE review_round_adoptions(
 project_id TEXT NOT NULL REFERENCES projects(id),pull_number INTEGER NOT NULL,channel TEXT NOT NULL,grant_revision INTEGER NOT NULL CHECK(grant_revision=1),epoch INTEGER NOT NULL CHECK(epoch=1),
 source TEXT NOT NULL,source_key TEXT NOT NULL,source_sha256 TEXT NOT NULL,prepared_json TEXT NOT NULL,
 PRIMARY KEY(project_id,pull_number,channel),UNIQUE(project_id,source,source_key),
 FOREIGN KEY(project_id,pull_number,channel,grant_revision,epoch) REFERENCES review_round_changes(project_id,pull_number,channel,revision,epoch))`,
	`CREATE TABLE review_selection_decision_history(sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),phase TEXT NOT NULL CHECK(phase IN ('selection','automatic_plan')),fingerprint TEXT NOT NULL,body TEXT NOT NULL CHECK(length(CAST(body AS BLOB))<=65536),first_seen_at TEXT NOT NULL,last_seen_at TEXT NOT NULL,occurrences INTEGER NOT NULL CHECK(occurrences>=1))`,
	`CREATE TABLE review_selections(
 id TEXT NOT NULL PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),
 configuration_revision INTEGER NOT NULL CHECK(configuration_revision>=1),policy_revision INTEGER NOT NULL CHECK(policy_revision>=1),capability_fingerprint TEXT NOT NULL,
 expected_pull_number INTEGER NOT NULL CHECK(expected_pull_number BETWEEN 0 AND 2147483647),state TEXT NOT NULL CHECK(state IN ('queued','selecting','selected','held','empty')),
 reason TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),operation_id TEXT UNIQUE REFERENCES review_operations(id),created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 CHECK((state='selected' AND operation_id IS NOT NULL) OR (state<>'selected' AND operation_id IS NULL)),
 FOREIGN KEY(project_id,configuration_revision) REFERENCES review_execution_config(project_id,revision),FOREIGN KEY(project_id,policy_revision) REFERENCES review_policy_config(project_id,revision))`,
	`CREATE TABLE review_front_frames(
 project_id TEXT NOT NULL REFERENCES projects(id),channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),
 repository_id INTEGER NOT NULL CHECK(repository_id>0),configuration_revision INTEGER NOT NULL CHECK(configuration_revision>0),
 checked_at TEXT NOT NULL,source_observed_at TEXT NOT NULL,complete INTEGER NOT NULL CHECK(complete IN (0,1)),source_reason TEXT NOT NULL,prefix_json TEXT NOT NULL,
 PRIMARY KEY(project_id,channel),FOREIGN KEY(project_id,configuration_revision) REFERENCES review_execution_config(project_id,revision))`,
	`CREATE TABLE review_source_retries(attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),operation_id TEXT NOT NULL REFERENCES review_operations(id),source_group TEXT NOT NULL,observed_at TEXT NOT NULL,retry_not_before TEXT NOT NULL,sequence INTEGER NOT NULL CHECK(sequence BETWEEN 1 AND 3), timing_state TEXT NOT NULL DEFAULT 'proven' CHECK(timing_state IN ('proven','conservative')),UNIQUE(operation_id,sequence))`,
	`CREATE TABLE review_hosted_reply_waits (operation_id TEXT PRIMARY KEY REFERENCES review_operations(id),project_id TEXT NOT NULL,attempt_id TEXT NOT NULL,pull_number INTEGER NOT NULL,head_sha TEXT NOT NULL,capability_fingerprint TEXT NOT NULL,generation INTEGER NOT NULL CHECK(generation>=0),state TEXT NOT NULL CHECK(state IN ('waiting','replied','expired','abandoned','superseded')),checks INTEGER NOT NULL CHECK(checks>=0),next_check_at TEXT NOT NULL,deadline_at TEXT NOT NULL,replacement_operation_id TEXT NOT NULL DEFAULT '',outcome TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL)`,
	`CREATE TABLE review_scheduling(project_id TEXT PRIMARY KEY REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),automatic_hosted INTEGER NOT NULL CHECK(automatic_hosted IN(0,1)),actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,credential_id TEXT NOT NULL,updated_at TEXT NOT NULL, automatic_cli INTEGER NOT NULL DEFAULT 0 CHECK(automatic_cli IN(0,1)))`,
	`CREATE TABLE review_pull_scheduling(project_id TEXT NOT NULL REFERENCES projects(id),pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),revision INTEGER NOT NULL CHECK(revision>0),paused INTEGER NOT NULL CHECK(paused IN(0,1)),reason TEXT NOT NULL,actor_id TEXT NOT NULL,updated_at TEXT NOT NULL,PRIMARY KEY(project_id,pull_number))`,
	`CREATE TABLE review_automatic_selections(selection_id TEXT PRIMARY KEY REFERENCES review_selections(id),project_id TEXT NOT NULL REFERENCES projects(id),scheduling_revision INTEGER NOT NULL CHECK(scheduling_revision>0),basis_sha256 TEXT NOT NULL CHECK(length(basis_sha256)=64),settled_basis_sha256 TEXT NOT NULL DEFAULT '',pull_number INTEGER NOT NULL DEFAULT 0 CHECK(pull_number BETWEEN 0 AND 2147483647),pull_basis_sha256 TEXT NOT NULL DEFAULT '',actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,credential_id TEXT NOT NULL,UNIQUE(project_id,basis_sha256))`,
	`CREATE TABLE review_queue_priority (project_id TEXT PRIMARY KEY NOT NULL REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),pulls_json TEXT NOT NULL)`,
	`CREATE TABLE review_intent_rebindings(successor_operation_id TEXT PRIMARY KEY REFERENCES review_operations(id),predecessor_operation_id TEXT NOT NULL UNIQUE REFERENCES review_operations(id),root_operation_id TEXT NOT NULL REFERENCES review_operations(id),project_id TEXT NOT NULL REFERENCES projects(id),intent_created_at TEXT NOT NULL,not_before TEXT NOT NULL,cli_exhaustions INTEGER NOT NULL CHECK(cli_exhaustions BETWEEN 0 AND 3),source_retries INTEGER NOT NULL CHECK(source_retries BETWEEN 0 AND 3),depth INTEGER NOT NULL CHECK(depth BETWEEN 1 AND 1000),rebound_at TEXT NOT NULL,source_json TEXT NOT NULL CHECK(length(CAST(source_json AS BLOB))<=4096),CHECK(successor_operation_id<>predecessor_operation_id))`,
	`CREATE TABLE review_hosted_continuations(root_attempt TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),root_operation TEXT NOT NULL UNIQUE REFERENCES review_operations(id),release_revision INTEGER NOT NULL CHECK(release_revision>2),capture_sha256 TEXT NOT NULL,anchor_json TEXT NOT NULL,scheduling_revision INTEGER NOT NULL CHECK(scheduling_revision>0),configuration_revision INTEGER NOT NULL CHECK(configuration_revision>0),policy_revision INTEGER NOT NULL CHECK(policy_revision>0),accepted_sequence INTEGER NOT NULL CHECK(accepted_sequence>0),not_before TEXT NOT NULL,child_selection TEXT UNIQUE REFERENCES review_selections(id),child_operation TEXT UNIQUE REFERENCES review_operations(id),CHECK(child_operation IS NULL OR child_selection IS NOT NULL))`,
	`CREATE TABLE review_hosted_capture_releases (attempt_id TEXT NOT NULL,capture_sha256 TEXT NOT NULL,released_at TEXT NOT NULL,PRIMARY KEY(attempt_id,capture_sha256),FOREIGN KEY(attempt_id,capture_sha256) REFERENCES review_hosted_observations(attempt_id,capture_sha256))`,
	`CREATE TABLE review_cli_capture_releases (attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),released_at TEXT NOT NULL)`,
	`CREATE TABLE review_hosted_unread_releases (attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),operation_id TEXT NOT NULL UNIQUE REFERENCES review_operations(id),reason TEXT NOT NULL CHECK(length(CAST(reason AS BLOB)) BETWEEN 1 AND 1024),actor_id TEXT NOT NULL,released_at TEXT NOT NULL)`,
	`CREATE TABLE review_hosted_observation_prunes (attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),pruned_through INTEGER NOT NULL CHECK(pruned_through BETWEEN 1 AND 199),pruned_at TEXT NOT NULL)`,
	`CREATE TABLE review_queue_versions (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL CHECK(length(id)=64),
 queue_json TEXT NOT NULL CHECK(json_valid(queue_json) AND json_type(queue_json)='array'),
 PRIMARY KEY(project_id,id)
)`,
	`CREATE TABLE review_queue_snapshots (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 queue_version TEXT NOT NULL,
 PRIMARY KEY(project_id,snapshot_id),
 FOREIGN KEY(project_id,snapshot_id) REFERENCES review_snapshots(project_id,snapshot_id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,queue_version) REFERENCES review_queue_versions(project_id,id)
)`,
	`CREATE TABLE review_active_queue_versions (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL CHECK(length(id)=64),
 member_count INTEGER NOT NULL CHECK(member_count>=0),
 gc_pending INTEGER NOT NULL DEFAULT 0 CHECK(gc_pending IN (0,1)),
 PRIMARY KEY(project_id,id)
) WITHOUT ROWID`,
	`CREATE TABLE review_active_queue_positions (
 project_id TEXT NOT NULL,
 version_id TEXT NOT NULL,
 position INTEGER NOT NULL CHECK(position>=0),
 number INTEGER NOT NULL CHECK(number>0 AND number<=2147483647),
 PRIMARY KEY(project_id,version_id,position),
 UNIQUE(project_id,version_id,number),
 FOREIGN KEY(project_id,version_id) REFERENCES review_active_queue_versions(project_id,id) ON DELETE CASCADE
) WITHOUT ROWID`,
	`CREATE TABLE review_active_queue_snapshots (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 version_id TEXT NOT NULL,
 PRIMARY KEY(project_id,snapshot_id),
 FOREIGN KEY(project_id,snapshot_id) REFERENCES review_snapshots(project_id,snapshot_id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,version_id) REFERENCES review_active_queue_versions(project_id,id)
) WITHOUT ROWID`,
	`CREATE TABLE managed_backup_state(singleton INTEGER PRIMARY KEY CHECK(singleton=1),body_json TEXT NOT NULL)`,
	`CREATE TABLE managed_backup_bundles(sequence INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,destination TEXT NOT NULL,source_instance_id TEXT NOT NULL,manifest_sha256 TEXT NOT NULL,created_at TEXT NOT NULL,state TEXT NOT NULL CHECK(state IN ('retained','deleting','cleanup_failed','deleted')))`,
	`CREATE TABLE managed_backup_unusable(bundle_id TEXT PRIMARY KEY,destination TEXT NOT NULL,source_instance_id TEXT NOT NULL,manifest_sha256 TEXT NOT NULL,reason TEXT NOT NULL CHECK(reason IN ('missing','corrupt')),recorded_at TEXT NOT NULL)`,
	`CREATE TABLE managed_backup_publication_holds(bundle_id TEXT PRIMARY KEY,destination TEXT NOT NULL,source_instance_id TEXT NOT NULL,manifest_sha256 TEXT NOT NULL,summary_json TEXT NOT NULL)`,
	`CREATE TABLE history_collections(id TEXT NOT NULL PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id),repository_id INTEGER NOT NULL,actor_id TEXT NOT NULL,worker_id TEXT NOT NULL,reader_fingerprint TEXT NOT NULL,selection_json TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>0),reason TEXT NOT NULL,position_json TEXT NOT NULL,pass_number INTEGER NOT NULL CHECK(pass_number>0),page_count INTEGER NOT NULL CHECK(page_count>=0),record_count INTEGER NOT NULL CHECK(record_count>=0),created_at TEXT NOT NULL,updated_at TEXT NOT NULL,UNIQUE(project_id,id))`,
	`CREATE TABLE history_collection_pages(id TEXT NOT NULL PRIMARY KEY,project_id TEXT NOT NULL,collection_id TEXT NOT NULL,sequence INTEGER NOT NULL CHECK(sequence>0),pass_number INTEGER NOT NULL CHECK(pass_number>0),reader_fingerprint TEXT NOT NULL,pull_number INTEGER NOT NULL,resource TEXT NOT NULL,page_number INTEGER NOT NULL CHECK(page_number>0),record_count INTEGER NOT NULL CHECK(record_count>=0),body_sha256 TEXT NOT NULL,body_json TEXT NOT NULL,created_at TEXT NOT NULL,FOREIGN KEY(project_id,collection_id) REFERENCES history_collections(project_id,id),UNIQUE(project_id,collection_id,id),UNIQUE(collection_id,sequence),UNIQUE(collection_id,pass_number,page_number))`,
	`CREATE TABLE history_collection_seen(project_id TEXT NOT NULL,collection_id TEXT NOT NULL,pass_number INTEGER NOT NULL CHECK(pass_number>0),record_id TEXT NOT NULL,page_id TEXT NOT NULL,PRIMARY KEY(collection_id,pass_number,record_id),FOREIGN KEY(project_id,collection_id,page_id) REFERENCES history_collection_pages(project_id,collection_id,id))`,
	`CREATE TABLE instance_health_settings (id INTEGER PRIMARY KEY CHECK(id=1),operations_home_project_id TEXT NOT NULL REFERENCES projects(id),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL)`,
	`CREATE TABLE instance_operators (project_id TEXT NOT NULL,worker_id TEXT NOT NULL,PRIMARY KEY(project_id,worker_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
	`CREATE TABLE instance_boots (id TEXT PRIMARY KEY,instance_id TEXT NOT NULL,started_at TEXT NOT NULL,clean_shutdown INTEGER NOT NULL CHECK(clean_shutdown IN (0,1)),stopped_at TEXT NOT NULL)`,
	`CREATE TABLE instance_health_issues (id TEXT PRIMARY KEY,kind TEXT NOT NULL CHECK(kind IN ('backup_local','backup_offsite','unclean_restart','stuck_review_operation','disk_low','memory_high','restore_proof','wake_failed','wake_stuck','controller_fault','review_blocked','branch_ci_failed')),subject TEXT NOT NULL CHECK(length(CAST(subject AS BLOB))<=160),severity TEXT NOT NULL CHECK(severity IN ('warning','critical')),state TEXT NOT NULL CHECK(state IN ('open','resolved')),first_seen_at TEXT NOT NULL,last_seen_at TEXT NOT NULL,occurrences INTEGER NOT NULL CHECK(occurrences>=1),detail TEXT NOT NULL CHECK(length(CAST(detail AS BLOB))<=400),resolved_at TEXT NOT NULL,resolution_note TEXT NOT NULL CHECK(length(CAST(resolution_note AS BLOB))<=400),notified_at TEXT NOT NULL,reminders INTEGER NOT NULL CHECK(reminders BETWEEN 0 AND 3),last_reminder_at TEXT NOT NULL,last_push_at TEXT NOT NULL,clear_pushed_at TEXT NOT NULL,project_id TEXT NOT NULL DEFAULT '',recipient TEXT NOT NULL DEFAULT '',escalated_at TEXT NOT NULL DEFAULT '',CHECK((state='open')=(resolved_at='')),CHECK((project_id='')=(recipient='')))`,
	`CREATE TABLE oauth_clients(client_id TEXT PRIMARY KEY,secret_sha256 TEXT NOT NULL,auth_method TEXT NOT NULL CHECK(auth_method IN('none','client_secret_post','client_secret_basic')),client_name TEXT NOT NULL,redirect_uris_json TEXT NOT NULL,created_at TEXT NOT NULL)`,
	`CREATE TABLE oauth_grants(id TEXT PRIMARY KEY,client_id TEXT NOT NULL REFERENCES oauth_clients(client_id),credential_id TEXT NOT NULL UNIQUE REFERENCES credentials(id),refresh_sha256 TEXT NOT NULL UNIQUE,previous_refresh_sha256 TEXT NOT NULL,rotated_at TEXT NOT NULL,refresh_expires_at TEXT NOT NULL,created_at TEXT NOT NULL,last_used_at TEXT NOT NULL,revoked INTEGER NOT NULL CHECK(revoked IN(0,1)))`,
	`CREATE TABLE oauth_access_tokens(token_sha256 TEXT PRIMARY KEY,grant_id TEXT NOT NULL REFERENCES oauth_grants(id),expires_at TEXT NOT NULL)`,
	`CREATE TABLE connector_event_subscriptions(
 id TEXT PRIMARY KEY,
 credential_id TEXT NOT NULL REFERENCES credentials(id),
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 event_name TEXT NOT NULL,
 arguments_json TEXT NOT NULL,
 callback_url TEXT NOT NULL,
 secret TEXT NOT NULL,
 previous_secret TEXT NOT NULL,
 rotated_at TEXT NOT NULL,
 expires_at TEXT NOT NULL,
 after_sequence INTEGER NOT NULL CHECK (after_sequence >= 0),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
)`,
	`CREATE INDEX workers_project_name ON workers(project_id,name)`,
	`CREATE INDEX events_project_sequence ON events(project_id,sequence)`,
	`CREATE INDEX jobs_project_order ON jobs(project_id, id)`,
	`CREATE INDEX jobs_project_worker_order ON jobs(project_id, worker_id, id)`,
	`CREATE INDEX jobs_project_status_order ON jobs(project_id, status, id)`,
	`CREATE INDEX job_checkpoints_project_job_sequence ON job_checkpoints(project_id, job_id, sequence DESC)`,
	`CREATE INDEX job_updates_project_job_sequence ON job_updates(project_id,job_id,sequence DESC)`,
	`CREATE INDEX notes_project_created ON notes(project_id,created_at DESC,id DESC)`,
	`CREATE INDEX notes_project_status_created ON notes(project_id,status,created_at DESC,id DESC)`,
	`CREATE INDEX notes_project_worker_created ON notes(project_id,worker_id,created_at DESC,id DESC)`,
	`CREATE INDEX notes_project_job_created ON notes(project_id,job_id,created_at DESC,id DESC)`,
	`CREATE INDEX job_progress_history_project_job_sequence ON job_progress_history(project_id,job_id,sequence DESC)`,
	`CREATE INDEX job_blockers_project_blocker ON job_blockers(project_id,blocker_job_id)`,
	`CREATE INDEX jobs_project_worker_status_order ON jobs(project_id,worker_id,status,id)`,
	`CREATE INDEX job_progress_history_retention ON job_progress_history(project_id,job_id,job_revision,COALESCE(unixepoch(substr(created_at,1,19)||substr(created_at,-(CASE WHEN substr(created_at,-1)='Z' THEN 1 ELSE 6 END))),253402300800) DESC,CAST(substr((CASE WHEN substr(created_at,20,1)='.' THEN substr(created_at,21,length(created_at)-20-(CASE WHEN substr(created_at,-1)='Z' THEN 1 ELSE 6 END)) ELSE '' END)||'000000000',1,9) AS INTEGER) DESC)`,
	`CREATE INDEX project_map_entries_order ON project_map_entries(project_id,archived,id)`,
	`CREATE INDEX project_map_entries_kind_order ON project_map_entries(project_id,archived,kind,id)`,
	`CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id)`,
	`CREATE INDEX tracking_items_order ON tracking_items(project_id,position,key)`,
	`CREATE INDEX tracking_items_milestone ON tracking_items(project_id,milestone_key,status)`,
	`CREATE INDEX tracking_items_parent ON tracking_items(project_id,parent_key,status)`,
	`CREATE INDEX tracking_item_links_target ON tracking_item_links(project_id,target_type,target_ref,item_key)`,
	`CREATE INDEX inbox_recipient_page ON inbox_messages(project_id,recipient_worker_id,sequence)`,
	`CREATE INDEX inbox_conversation_page ON inbox_messages(project_id,conversation_id,sequence)`,
	`CREATE INDEX inbox_sender_page ON inbox_messages(project_id,sender_worker_id,sequence)`,
	`CREATE INDEX inbox_sender_unread_page ON inbox_messages(project_id,sender_worker_id,sequence) WHERE origin_kind='worker' AND outbox_state<2`,
	`CREATE INDEX inbox_sender_unacknowledged_page ON inbox_messages(project_id,sender_worker_id,sequence) WHERE origin_kind='worker' AND outbox_state<3`,
	`CREATE INDEX inbox_conversation_roots ON inbox_messages(project_id,conversation_id) WHERE reply_to_message_id IS NULL`,
	`CREATE INDEX inbox_recipient_worker_page ON inbox_messages(project_id,recipient_worker_id,sequence) WHERE origin_kind='worker'`,
	`CREATE INDEX inbox_attention_observed_snapshot ON events(project_id,resource_id,revision) WHERE event_type='review.observed'`,
	`CREATE INDEX inbox_attention_subject ON inbox_attention(project_id,pull_number,kind,lane) WHERE inactive=0`,
	`CREATE INDEX inbox_attention_pull_evidence ON inbox_attention(project_id,pull_number,evidence_id) WHERE kind='evidence'`,
	`CREATE INDEX inbox_attention_operation ON inbox_attention(project_id,operation_id) WHERE operation_id<>''`,
	`CREATE INDEX inbox_attention_evidence ON inbox_attention(project_id,evidence_id) WHERE kind='evidence'`,
	`CREATE INDEX review_run_versions_source_revision ON review_run_versions(project_id,source,source_run_id,finalized,version_revision DESC)`,
	`CREATE UNIQUE INDEX review_pull_memberships_open ON review_pull_memberships(project_id,number) WHERE end_revision IS NULL`,
	`CREATE INDEX review_pull_memberships_page ON review_pull_memberships(project_id,position,start_revision DESC)`,
	`CREATE UNIQUE INDEX review_run_memberships_open ON review_run_memberships(project_id,id) WHERE end_revision IS NULL`,
	`CREATE INDEX review_run_memberships_page ON review_run_memberships(project_id,pull_number,run_order DESC,start_revision DESC)`,
	`CREATE UNIQUE INDEX review_attempt_memberships_open ON review_attempt_memberships(project_id,source,source_attempt_id) WHERE end_revision IS NULL`,
	`CREATE INDEX review_attempt_memberships_page ON review_attempt_memberships(project_id,pull_number,position DESC,start_revision DESC)`,
	`CREATE UNIQUE INDEX review_retired_memberships_open ON review_retired_memberships(project_id,number) WHERE end_revision IS NULL`,
	`CREATE INDEX review_retired_memberships_page ON review_retired_memberships(project_id,position,start_revision DESC)`,
	`CREATE INDEX review_current_attempt_order_latest ON review_current_attempt_order(project_id,pull_number,channel,sort_key DESC,position DESC)`,
	`CREATE INDEX review_current_run_order_eligible ON review_current_run_order(project_id,pull_number,channel,run_order DESC) WHERE outcome='completed' AND finalized=1`,
	`CREATE INDEX review_run_versions_external_source ON review_run_versions(project_id,source_run_id)`,
	`CREATE INDEX review_activity_project_time ON review_activity_current(project_id,kind,finish_seconds,finish_nanos) WHERE finish_seconds IS NOT NULL`,
	`CREATE INDEX review_activity_pull_time ON review_activity_current(project_id,kind,pull_number,finish_seconds,finish_nanos) WHERE finish_seconds IS NOT NULL`,
	`CREATE INDEX review_pull_versions_snapshot ON review_pull_versions(project_id,version_revision)`,
	`CREATE INDEX review_run_versions_snapshot ON review_run_versions(project_id,version_revision)`,
	`CREATE INDEX review_attempt_versions_snapshot ON review_attempt_versions(project_id,version_revision)`,
	`CREATE INDEX review_retired_versions_snapshot ON review_retired_versions(project_id,version_revision)`,
	`CREATE INDEX review_pull_memberships_snapshot_start ON review_pull_memberships(project_id,start_revision)`,
	`CREATE INDEX review_run_memberships_snapshot_start ON review_run_memberships(project_id,start_revision)`,
	`CREATE INDEX review_attempt_memberships_snapshot_start ON review_attempt_memberships(project_id,start_revision)`,
	`CREATE INDEX review_retired_memberships_snapshot_start ON review_retired_memberships(project_id,start_revision)`,
	`CREATE INDEX review_pull_memberships_snapshot_end ON review_pull_memberships(project_id,end_revision)`,
	`CREATE INDEX review_run_memberships_snapshot_end ON review_run_memberships(project_id,end_revision)`,
	`CREATE INDEX review_attempt_memberships_snapshot_end ON review_attempt_memberships(project_id,end_revision)`,
	`CREATE INDEX review_retired_memberships_snapshot_end ON review_retired_memberships(project_id,end_revision)`,
	`CREATE INDEX review_adoption_targets_scope ON review_adoption_targets(project_id,pull_number,obligation_id)`,
	`CREATE INDEX review_adoption_obligations_list ON review_adoption_obligations(project_id,status,id)`,
	`CREATE INDEX review_operations_pending ON review_operations(state,created_at,id)`,
	`CREATE INDEX review_operations_completed_comparison ON review_operations(project_id,channel,pull_number,id) WHERE state='completed'`,
	`CREATE INDEX review_attempts_operation ON review_execution_attempts(operation_id,id)`,
	`CREATE UNIQUE INDEX review_attempts_live_operation ON review_execution_attempts(operation_id) WHERE state IN ('preparing','posting','active','uncertain')`,
	`CREATE INDEX review_reservations_hosted_live ON review_execution_reservations(provider,account,repository_id) WHERE action_class='hosted'`,
	`CREATE INDEX review_reservations_cli_live ON review_execution_reservations(provider,account) WHERE action_class='cli' AND execution_ended_at=''`,
	`CREATE INDEX review_operations_listing ON review_operations(project_id,created_at DESC,id DESC)`,
	`CREATE INDEX review_waits_live_retry ON review_operation_waits(rtrim(retry_not_before,'Z') DESC,operation_id,baseline_attempt_id) WHERE retry_not_before<>''`,
	`CREATE INDEX review_transitions_exhaustion_time ON review_execution_transitions(rtrim(created_at,'Z') DESC,attempt_id,revision) WHERE state='held' AND reason='allowance_exhausted'`,
	`CREATE INDEX review_transitions_exhaustion_attempt ON review_execution_transitions(attempt_id,rtrim(created_at,'Z')) WHERE state='held' AND reason='allowance_exhausted'`,
	`CREATE INDEX review_evidence_operation ON review_execution_evidence(project_id,operation_id,id)`,
	`CREATE INDEX review_hosted_observation_attempt ON review_hosted_observations(project_id,attempt_id,position)`,
	`CREATE INDEX review_evidence_hosted_publication ON review_execution_evidence(project_id,json_extract(body_json,'$.capture.hosted.publication_id'))`,
	`CREATE INDEX review_evidence_hosted_run ON review_execution_evidence(project_id,coalesce(json_extract(body_json,'$.capture.hosted.submitted_review.provider_run_id'),json_extract(body_json,'$.capture.hosted.standing_summary.provider_run_id')))`,
	`CREATE UNIQUE INDEX review_finding_routes_source_active ON review_finding_routes(project_id,source_evidence_id,finding_index) WHERE state='active'`,
	`CREATE INDEX review_finding_routes_incoming ON review_finding_routes(project_id,target_pull_number,state,created_at DESC,id DESC)`,
	`CREATE INDEX review_source_refresh_pending ON review_source_refreshes(state,created_at,id)`,
	`CREATE INDEX review_source_refresh_project_pending ON review_source_refreshes(project_id,state) WHERE state IN ('queued','running')`,
	`CREATE INDEX review_source_refresh_target ON review_source_refreshes(project_id,pull_number,state,created_at DESC,id DESC)`,
	`CREATE INDEX review_source_refresh_ci_target ON review_source_refreshes(project_id,pull_number,state,include_ci,created_at DESC,id DESC)`,
	`CREATE INDEX review_source_refresh_coalesce ON review_source_refreshes(project_id,repository_id,pull_number,head_sha,configuration_revision,capability_fingerprint,actor_id,worker_id,include_ci,include_readiness,state) WHERE state IN ('queued','running')`,
	`CREATE INDEX review_source_refresh_ci_latest ON review_source_refreshes(project_id,pull_number,created_at DESC,id DESC) WHERE state='completed' AND (include_ci=1 OR include_readiness=1)`,
	`CREATE INDEX review_source_refresh_readiness ON review_source_refreshes(project_id,pull_number,created_at DESC,id DESC) WHERE state='completed' AND include_readiness=1`,
	`CREATE INDEX review_checkpoint_pending ON review_checkpoint_publications(state,created_at,id)`,
	`CREATE INDEX review_checkpoint_project_pending ON review_checkpoint_publications(project_id,state)`,
	`CREATE INDEX review_comparison_proofs_state ON review_comparison_proofs(project_id,pull_number,channel,state,operation_id)`,
	`CREATE INDEX review_comparison_proofs_anchor ON review_comparison_proofs(project_id,pull_number,channel,state,repository_id,candidate_sha,base_sha,parent_sha,parent_pull_number,base_ref,operation_id)`,
	`CREATE INDEX review_applicability_target ON review_applicability(project_id,pull_number,channel,repository_id,candidate_sha,base_sha,parent_sha,parent_pull_number,base_ref,evidence_id)`,
	`CREATE INDEX review_route_policy_facts_pending ON review_route_policy_facts(project_id,target_pull_number,active,pending,route_id)`,
	`CREATE INDEX review_route_policy_invalidations_route ON review_route_policy_invalidations(route_id)`,
	`CREATE INDEX review_round_bindings_scope ON review_round_operation_bindings(project_id,pull_number,channel,epoch,operation_id)`,
	`CREATE INDEX review_round_operations_scope ON review_operations(project_id,pull_number,channel,state,id)`,
	`CREATE INDEX review_round_external_members_batch ON review_round_external_members(batch_id,run_id)`,
	`CREATE INDEX review_selection_decision_lane ON review_selection_decision_history(project_id,channel,sequence DESC)`,
	`CREATE UNIQUE INDEX review_selections_pending_channel ON review_selections(project_id,channel) WHERE state IN ('queued','selecting')`,
	`CREATE INDEX review_selections_pending ON review_selections(state,created_at,id)`,
	`CREATE INDEX review_source_retries_group ON review_source_retries(source_group,substr(retry_not_before,1,19) DESC,CASE WHEN substr(retry_not_before,20,1)='.' THEN substr(substr(retry_not_before,21,length(retry_not_before)-21)||'000000000',1,9) ELSE '000000000' END DESC)`,
	`CREATE INDEX review_source_retries_due ON review_source_retries(julianday(retry_not_before))`,
	`CREATE INDEX review_hosted_reply_waits_pull ON review_hosted_reply_waits(project_id,pull_number,state)`,
	`CREATE INDEX review_hosted_reply_waits_replacement ON review_hosted_reply_waits(replacement_operation_id)`,
	`CREATE INDEX review_automatic_selections_settled ON review_automatic_selections(project_id,settled_basis_sha256)`,
	`CREATE INDEX review_automatic_selections_pull ON review_automatic_selections(project_id,pull_number,pull_basis_sha256)`,
	`CREATE INDEX review_intent_root ON review_intent_rebindings(root_operation_id,depth)`,
	`CREATE INDEX review_queue_snapshot_versions ON review_queue_snapshots(project_id,queue_version,snapshot_id)`,
	`CREATE INDEX review_active_queue_snapshot_versions ON review_active_queue_snapshots(project_id,version_id)`,
	`CREATE INDEX review_active_queue_gc_versions ON review_active_queue_versions(project_id,gc_pending,id)`,
	`CREATE INDEX managed_backup_retention ON managed_backup_bundles(destination,source_instance_id,state,sequence DESC)`,
	`CREATE INDEX managed_backup_publication_destination ON managed_backup_publication_holds(destination,source_instance_id)`,
	`CREATE INDEX history_collection_pending ON history_collections(state,updated_at,id)`,
	`CREATE INDEX history_collection_project_pending ON history_collections(project_id,state)`,
	`CREATE INDEX instance_boots_started ON instance_boots(started_at)`,
	`CREATE UNIQUE INDEX instance_health_issues_open ON instance_health_issues(kind,subject) WHERE state='open'`,
	`CREATE INDEX instance_health_issues_recent ON instance_health_issues(state,last_seen_at)`,
	`CREATE INDEX oauth_grants_previous ON oauth_grants(previous_refresh_sha256)`,
	`CREATE INDEX oauth_access_expiry ON oauth_access_tokens(expires_at)`,
	`CREATE INDEX connector_event_subscriptions_credential ON connector_event_subscriptions(credential_id)`,
	`CREATE TRIGGER connector_binding_update BEFORE UPDATE ON connector_credentials
	BEGIN SELECT RAISE(ABORT, 'immutable connector binding'); END`,
	`CREATE TRIGGER connector_binding_insert BEFORE INSERT ON connector_credentials
	WHEN EXISTS (SELECT 1 FROM connector_credentials WHERE credential_id=NEW.credential_id AND project_id=NEW.project_id AND (worker_id=NEW.worker_id OR worker_id='*' OR NEW.worker_id='*'))
	OR (SELECT count(*) FROM connector_credentials WHERE credential_id=NEW.credential_id AND project_id=NEW.project_id)>=16
	OR NOT EXISTS (SELECT 1 FROM connector_credentials WHERE credential_id=NEW.credential_id AND project_id=NEW.project_id)
	AND (SELECT count(DISTINCT project_id) FROM connector_credentials WHERE credential_id=NEW.credential_id)>=16
	OR NEW.worker_id<>'*' AND NOT EXISTS (SELECT 1 FROM workers WHERE project_id=NEW.project_id AND id=NEW.worker_id)
	OR NOT EXISTS (SELECT 1 FROM credentials WHERE id=NEW.credential_id AND is_admin=0 AND revoked=0)
	BEGIN SELECT RAISE(ABORT, 'invalid connector binding'); END`,
	`CREATE TRIGGER inbox_outbox_receipt_insert AFTER INSERT ON inbox_recipient_state BEGIN UPDATE inbox_messages SET outbox_state=CASE WHEN NEW.acknowledged=1 THEN 3 WHEN NEW.seen=1 THEN 2 ELSE 1 END WHERE project_id=NEW.project_id AND id=NEW.message_id AND recipient_worker_id=NEW.worker_id; END`,
	`CREATE TRIGGER inbox_outbox_receipt_update AFTER UPDATE OF project_id,message_id,worker_id,seen,acknowledged ON inbox_recipient_state BEGIN UPDATE inbox_messages SET outbox_state=0 WHERE project_id=OLD.project_id AND id=OLD.message_id AND recipient_worker_id=OLD.worker_id AND (OLD.project_id<>NEW.project_id OR OLD.message_id<>NEW.message_id OR OLD.worker_id<>NEW.worker_id); UPDATE inbox_messages SET outbox_state=CASE WHEN NEW.acknowledged=1 THEN 3 WHEN NEW.seen=1 THEN 2 ELSE 1 END WHERE project_id=NEW.project_id AND id=NEW.message_id AND recipient_worker_id=NEW.worker_id; END`,
	`CREATE TRIGGER inbox_outbox_receipt_delete AFTER DELETE ON inbox_recipient_state BEGIN UPDATE inbox_messages SET outbox_state=0 WHERE project_id=OLD.project_id AND id=OLD.message_id AND recipient_worker_id=OLD.worker_id; END`,
	`CREATE VIEW review_runs AS SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,c.pull_number AS pull_number,c.run_order AS run_order,c.id AS id,v.source AS source,v.source_run_id AS source_run_id,v.channel AS channel,v.head_sha AS head_sha,v.reviewer AS reviewer,v.scope AS scope,v.outcome AS outcome,v.attributable AS attributable,v.complete AS complete,v.started_at AS started_at,v.finished_at AS finished_at,v.found AS found,v.accepted AS accepted,v.routed AS routed,v.finalized AS finalized,v.fixed AS fixed,v.coverage_limits_json AS coverage_limits_json,s.revision AS snapshot_revision,v.version_revision AS version_revision FROM review_snapshots s CROSS JOIN review_workspace w ON w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id CROSS JOIN review_current_runs c ON c.project_id=s.project_id CROSS JOIN review_run_memberships m ON c.project_id=m.project_id AND c.id=m.id AND c.start_revision=m.start_revision AND c.pull_number=m.pull_number AND c.run_order=m.run_order CROSS JOIN review_run_versions v ON m.project_id=v.project_id AND m.id=v.id AND m.version_revision=v.version_revision AND m.pull_number=v.pull_number UNION ALL SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,m.pull_number AS pull_number,m.run_order AS run_order,m.id AS id,v.source AS source,v.source_run_id AS source_run_id,v.channel AS channel,v.head_sha AS head_sha,v.reviewer AS reviewer,v.scope AS scope,v.outcome AS outcome,v.attributable AS attributable,v.complete AS complete,v.started_at AS started_at,v.finished_at AS finished_at,v.found AS found,v.accepted AS accepted,v.routed AS routed,v.finalized AS finalized,v.fixed AS fixed,v.coverage_limits_json AS coverage_limits_json,s.revision AS snapshot_revision,v.version_revision AS version_revision FROM review_snapshots s CROSS JOIN review_run_memberships m ON m.project_id=s.project_id AND m.start_revision<=s.revision AND (m.end_revision IS NULL OR s.revision<m.end_revision) CROSS JOIN review_run_versions v ON m.project_id=v.project_id AND m.id=v.id AND m.version_revision=v.version_revision AND m.pull_number=v.pull_number WHERE NOT EXISTS(SELECT 1 FROM review_workspace w WHERE w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id)`,
	`CREATE VIEW review_retired_pulls AS SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,c.position AS position,c.number AS number,v.reason AS reason FROM review_snapshots s CROSS JOIN review_workspace w ON w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id CROSS JOIN review_current_retired c ON c.project_id=s.project_id CROSS JOIN review_retired_memberships m ON c.project_id=m.project_id AND c.number=m.number AND c.start_revision=m.start_revision AND c.position=m.position CROSS JOIN review_retired_versions v ON m.project_id=v.project_id AND m.number=v.number AND m.version_revision=v.version_revision UNION ALL SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,m.position AS position,m.number AS number,v.reason AS reason FROM review_snapshots s CROSS JOIN review_retired_memberships m ON m.project_id=s.project_id AND m.start_revision<=s.revision AND (m.end_revision IS NULL OR s.revision<m.end_revision) CROSS JOIN review_retired_versions v ON m.project_id=v.project_id AND m.number=v.number AND m.version_revision=v.version_revision WHERE NOT EXISTS(SELECT 1 FROM review_workspace w WHERE w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id)`,
	`CREATE VIEW review_attempts AS SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,c.pull_number AS pull_number,c.position AS position,c.source AS source,c.source_attempt_id AS source_attempt_id,v.channel AS channel,v.head_sha AS head_sha,v.state AS state,v.started_at AS started_at,v.finished_at AS finished_at,v.duration_seconds AS duration_seconds,v.source_run_id AS source_run_id,v.trigger_id AS trigger_id,v.provider_review_id AS provider_review_id,v.reason AS reason FROM review_snapshots s CROSS JOIN review_workspace w ON w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id CROSS JOIN review_current_attempts c ON c.project_id=s.project_id CROSS JOIN review_attempt_memberships m ON c.project_id=m.project_id AND c.source=m.source AND c.source_attempt_id=m.source_attempt_id AND c.start_revision=m.start_revision AND c.pull_number=m.pull_number AND c.position=m.position CROSS JOIN review_attempt_versions v ON m.project_id=v.project_id AND m.source=v.source AND m.source_attempt_id=v.source_attempt_id AND m.version_revision=v.version_revision AND m.pull_number=v.pull_number UNION ALL SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,m.pull_number AS pull_number,m.position AS position,m.source AS source,m.source_attempt_id AS source_attempt_id,v.channel AS channel,v.head_sha AS head_sha,v.state AS state,v.started_at AS started_at,v.finished_at AS finished_at,v.duration_seconds AS duration_seconds,v.source_run_id AS source_run_id,v.trigger_id AS trigger_id,v.provider_review_id AS provider_review_id,v.reason AS reason FROM review_snapshots s CROSS JOIN review_attempt_memberships m ON m.project_id=s.project_id AND m.start_revision<=s.revision AND (m.end_revision IS NULL OR s.revision<m.end_revision) CROSS JOIN review_attempt_versions v ON m.project_id=v.project_id AND m.source=v.source AND m.source_attempt_id=v.source_attempt_id AND m.version_revision=v.version_revision AND m.pull_number=v.pull_number WHERE NOT EXISTS(SELECT 1 FROM review_workspace w WHERE w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id)`,
	`CREATE VIEW review_findings AS SELECT r.project_id,r.snapshot_id,r.pull_number,r.id AS run_id,f.position,f.source_finding_id,t.title,t.detail,t.severity,f.disposition,f.decision_reason,f.actor,f.decided_at,f.fix_sha,f.proof_note,f.resolved_at,f.route_json,f.operational_proof_json FROM review_runs r JOIN review_finding_versions f ON f.project_id=r.project_id AND f.run_id=r.id AND f.run_version_revision=r.version_revision AND f.pull_number=r.pull_number JOIN review_finding_texts t ON t.project_id=f.project_id AND t.run_id=f.run_id AND t.source_finding_id=f.source_finding_id AND t.text_revision=f.text_revision`,
	`CREATE TRIGGER review_adoption_targets_immutable BEFORE UPDATE ON review_adoption_targets BEGIN SELECT RAISE(ABORT,'immutable obligation scope'); END`,
	`CREATE TRIGGER review_adoption_imports_retain BEFORE DELETE ON review_adoption_imports BEGIN SELECT RAISE(ABORT,'retain source import'); END`,
	`CREATE TRIGGER review_adoption_imports_immutable BEFORE UPDATE ON review_adoption_imports BEGIN SELECT RAISE(ABORT,'immutable source import'); END`,
	`CREATE TRIGGER review_adoption_obligations_retain BEFORE DELETE ON review_adoption_obligations BEGIN SELECT RAISE(ABORT,'retain source obligation'); END`,
	`CREATE TRIGGER review_adoption_originals_immutable BEFORE UPDATE OF id,project_id,namespace,source_key,source_revision,original_json,original_sha256,actor_id,worker_id,created_at ON review_adoption_obligations BEGIN SELECT RAISE(ABORT,'immutable source obligation'); END`,
	`CREATE TRIGGER review_adoption_resolutions_retain BEFORE DELETE ON review_adoption_resolutions BEGIN SELECT RAISE(ABORT,'retain obligation resolution'); END`,
	`CREATE TRIGGER review_adoption_resolutions_immutable BEFORE UPDATE ON review_adoption_resolutions BEGIN SELECT RAISE(ABORT,'immutable obligation resolution'); END`,
	`CREATE TRIGGER review_adoption_retargets_retain BEFORE DELETE ON review_adoption_retargets BEGIN SELECT RAISE(ABORT,'retain obligation retarget'); END`,
	`CREATE TRIGGER review_adoption_retargets_immutable BEFORE UPDATE ON review_adoption_retargets BEGIN SELECT RAISE(ABORT,'immutable obligation retarget'); END`,
	`CREATE TRIGGER review_adoption_targets_retain BEFORE DELETE ON review_adoption_targets WHEN NOT EXISTS(SELECT 1 FROM review_adoption_obligations o JOIN review_adoption_retargets r ON r.obligation_id=o.id AND r.revision=o.revision WHERE o.id=OLD.obligation_id AND o.project_id=OLD.project_id AND o.status='open' AND NOT EXISTS(SELECT 1 FROM json_each(r.targets_json) t WHERE t.value=OLD.pull_number)) BEGIN SELECT RAISE(ABORT,'retain current obligation scope'); END`,
	`CREATE TRIGGER review_cli_recovery_retain BEFORE DELETE ON review_cli_evidence_recovery BEGIN SELECT RAISE(ABORT,'retain CLI recovery evidence'); END`,
	`CREATE TRIGGER review_cli_recovery_immutable BEFORE UPDATE ON review_cli_evidence_recovery BEGIN SELECT RAISE(ABORT,'retain CLI recovery evidence'); END`,
	`CREATE TRIGGER review_comparison_proofs_retain BEFORE DELETE ON review_comparison_proofs BEGIN SELECT RAISE(ABORT,'retain native comparison proof'); END`,
	`CREATE TRIGGER review_comparison_dirty_review_operations_insert AFTER INSERT ON review_operations BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT NEW.id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_operations_update AFTER UPDATE ON review_operations BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT OLD.id UNION SELECT NEW.id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_operations_delete AFTER DELETE ON review_operations BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT OLD.id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_execution_attempts_insert AFTER INSERT ON review_execution_attempts BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT NEW.operation_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_execution_attempts_update AFTER UPDATE ON review_execution_attempts BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT OLD.operation_id UNION SELECT NEW.operation_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_execution_attempts_delete AFTER DELETE ON review_execution_attempts BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT OLD.operation_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_execution_evidence_insert AFTER INSERT ON review_execution_evidence BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT NEW.operation_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_execution_evidence_update AFTER UPDATE ON review_execution_evidence BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT OLD.operation_id UNION SELECT NEW.operation_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_execution_evidence_delete AFTER DELETE ON review_execution_evidence BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT OLD.operation_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_adjudication_state_insert AFTER INSERT ON review_adjudication_state BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT operation_id FROM review_execution_evidence WHERE id=NEW.evidence_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_adjudication_state_update AFTER UPDATE ON review_adjudication_state BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT operation_id FROM review_execution_evidence WHERE id=OLD.evidence_id UNION SELECT operation_id FROM review_execution_evidence WHERE id=NEW.evidence_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_adjudication_state_delete AFTER DELETE ON review_adjudication_state BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT operation_id FROM review_execution_evidence WHERE id=OLD.evidence_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_finding_routes_insert AFTER INSERT ON review_finding_routes BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT operation_id FROM review_execution_evidence WHERE id=NEW.source_evidence_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_finding_routes_update AFTER UPDATE ON review_finding_routes BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT operation_id FROM review_execution_evidence WHERE id=OLD.source_evidence_id UNION SELECT operation_id FROM review_execution_evidence WHERE id=NEW.source_evidence_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_finding_routes_delete AFTER DELETE ON review_finding_routes BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT operation_id FROM review_execution_evidence WHERE id=OLD.source_evidence_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_finding_route_revisions_insert AFTER INSERT ON review_finding_route_revisions BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT e.operation_id FROM review_finding_routes r JOIN review_execution_evidence e ON e.id=r.source_evidence_id WHERE r.id=NEW.route_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_finding_route_revisions_update AFTER UPDATE ON review_finding_route_revisions BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT e.operation_id FROM review_finding_routes r JOIN review_execution_evidence e ON e.id=r.source_evidence_id WHERE r.id=OLD.route_id UNION SELECT e.operation_id FROM review_finding_routes r JOIN review_execution_evidence e ON e.id=r.source_evidence_id WHERE r.id=NEW.route_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_dirty_review_finding_route_revisions_delete AFTER DELETE ON review_finding_route_revisions BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (SELECT e.operation_id FROM review_finding_routes r JOIN review_execution_evidence e ON e.id=r.source_evidence_id WHERE r.id=OLD.route_id) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END`,
	`CREATE TRIGGER review_comparison_repository_changed AFTER UPDATE OF github_repository_id ON projects WHEN OLD.github_repository_id IS NOT NEW.github_repository_id BEGIN UPDATE review_comparison_proofs SET state='dirty' WHERE project_id=OLD.id OR project_id=NEW.id; END`,
	`CREATE TRIGGER review_applicability_retain BEFORE DELETE ON review_applicability BEGIN SELECT RAISE(ABORT,'retain review applicability'); END`,
	`CREATE TRIGGER review_applicability_immutable BEFORE UPDATE ON review_applicability BEGIN SELECT RAISE(ABORT,'retain original review applicability'); END`,
	`CREATE TRIGGER review_route_policy_facts_retain BEFORE DELETE ON review_route_policy_facts BEGIN SELECT RAISE(ABORT,'retain receiving route policy fact'); END`,
	`CREATE TRIGGER review_route_policy_dirty_review_finding_routes_insert AFTER INSERT ON review_finding_routes BEGIN
 INSERT OR IGNORE INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) SELECT NEW.project_id,NEW.target_pull_number,NEW.id; END`,
	`CREATE TRIGGER review_route_policy_dirty_review_finding_routes_update AFTER UPDATE ON review_finding_routes BEGIN
 INSERT OR IGNORE INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) SELECT OLD.project_id,OLD.target_pull_number,OLD.id UNION SELECT NEW.project_id,NEW.target_pull_number,NEW.id; END`,
	`CREATE TRIGGER review_route_policy_dirty_review_finding_routes_delete AFTER DELETE ON review_finding_routes BEGIN
 INSERT OR IGNORE INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) SELECT OLD.project_id,OLD.target_pull_number,OLD.id; END`,
	`CREATE TRIGGER review_route_policy_dirty_review_finding_route_revisions_insert AFTER INSERT ON review_finding_route_revisions BEGIN
 INSERT OR IGNORE INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) SELECT project_id,target_pull_number,id FROM review_finding_routes WHERE id=NEW.route_id UNION SELECT project_id,target_pull_number,route_id FROM review_route_policy_facts WHERE route_id=NEW.route_id; END`,
	`CREATE TRIGGER review_route_policy_dirty_review_finding_route_revisions_update AFTER UPDATE ON review_finding_route_revisions BEGIN
 INSERT OR IGNORE INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) SELECT project_id,target_pull_number,id FROM review_finding_routes WHERE id=OLD.route_id UNION SELECT project_id,target_pull_number,route_id FROM review_route_policy_facts WHERE route_id=OLD.route_id UNION SELECT project_id,target_pull_number,id FROM review_finding_routes WHERE id=NEW.route_id UNION SELECT project_id,target_pull_number,route_id FROM review_route_policy_facts WHERE route_id=NEW.route_id; END`,
	`CREATE TRIGGER review_route_policy_dirty_review_finding_route_revisions_delete AFTER DELETE ON review_finding_route_revisions BEGIN
 INSERT OR IGNORE INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) SELECT project_id,target_pull_number,id FROM review_finding_routes WHERE id=OLD.route_id UNION SELECT project_id,target_pull_number,route_id FROM review_route_policy_facts WHERE route_id=OLD.route_id; END`,
	`CREATE VIEW review_pulls AS SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,c.position AS position,c.number AS number,v.title AS title,v.state AS state,v.head_sha AS head_sha,v.base_ref AS base_ref,v.base_sha AS base_sha,v.ci_state AS ci_state,v.mergeability AS mergeability,v.complete AS complete,v.run_count AS run_count,v.attempt_count AS attempt_count,v.recent_runs_json AS recent_runs_json,v.latest_attempts_json AS latest_attempts_json,v.metadata_json AS metadata_json FROM review_snapshots s CROSS JOIN review_workspace w ON w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id CROSS JOIN review_current_pulls c ON c.project_id=s.project_id CROSS JOIN review_pull_memberships m ON c.project_id=m.project_id AND c.number=m.number AND c.start_revision=m.start_revision AND c.position=m.position CROSS JOIN review_pull_versions v ON m.project_id=v.project_id AND m.number=v.number AND m.version_revision=v.version_revision UNION ALL SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,m.position AS position,m.number AS number,v.title AS title,v.state AS state,v.head_sha AS head_sha,v.base_ref AS base_ref,v.base_sha AS base_sha,v.ci_state AS ci_state,v.mergeability AS mergeability,v.complete AS complete,v.run_count AS run_count,v.attempt_count AS attempt_count,v.recent_runs_json AS recent_runs_json,v.latest_attempts_json AS latest_attempts_json,v.metadata_json AS metadata_json FROM review_snapshots s CROSS JOIN review_pull_memberships m ON m.project_id=s.project_id AND m.start_revision<=s.revision AND (m.end_revision IS NULL OR s.revision<m.end_revision) CROSS JOIN review_pull_versions v ON m.project_id=v.project_id AND m.number=v.number AND m.version_revision=v.version_revision WHERE NOT EXISTS(SELECT 1 FROM review_workspace w WHERE w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id)`,
	`CREATE VIEW review_queue_pulls AS SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,CASE WHEN s.revision<=CAST(legacy.value AS INTEGER) THEN c.position ELSE q.key END AS position,c.number AS number,v.title AS title,v.state AS state,v.head_sha AS head_sha,v.base_ref AS base_ref,v.base_sha AS base_sha,v.ci_state AS ci_state,v.mergeability AS mergeability,v.complete AS complete,v.run_count AS run_count,v.attempt_count AS attempt_count,v.recent_runs_json AS recent_runs_json,v.latest_attempts_json AS latest_attempts_json,v.metadata_json AS metadata_json FROM review_snapshots s CROSS JOIN review_workspace w ON w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id CROSS JOIN review_queue_snapshots qs ON qs.project_id=s.project_id AND qs.snapshot_id=s.snapshot_id CROSS JOIN review_queue_versions qv ON qv.project_id=qs.project_id AND qv.id=qs.queue_version CROSS JOIN json_each(qv.queue_json) q LEFT JOIN metadata legacy ON legacy.key='review_queue_membership:legacy_positions:'||s.project_id CROSS JOIN review_current_pulls c ON c.project_id=s.project_id AND c.number=q.value CROSS JOIN review_pull_memberships m ON c.project_id=m.project_id AND c.number=m.number AND c.start_revision=m.start_revision AND c.position=m.position CROSS JOIN review_pull_versions v ON m.project_id=v.project_id AND m.number=v.number AND m.version_revision=v.version_revision UNION ALL SELECT s.project_id AS project_id,s.snapshot_id AS snapshot_id,CASE WHEN s.revision<=CAST(legacy.value AS INTEGER) THEN m.position ELSE q.key END AS position,m.number AS number,v.title AS title,v.state AS state,v.head_sha AS head_sha,v.base_ref AS base_ref,v.base_sha AS base_sha,v.ci_state AS ci_state,v.mergeability AS mergeability,v.complete AS complete,v.run_count AS run_count,v.attempt_count AS attempt_count,v.recent_runs_json AS recent_runs_json,v.latest_attempts_json AS latest_attempts_json,v.metadata_json AS metadata_json FROM review_snapshots s CROSS JOIN review_queue_snapshots qs ON qs.project_id=s.project_id AND qs.snapshot_id=s.snapshot_id CROSS JOIN review_queue_versions qv ON qv.project_id=qs.project_id AND qv.id=qs.queue_version CROSS JOIN json_each(qv.queue_json) q LEFT JOIN metadata legacy ON legacy.key='review_queue_membership:legacy_positions:'||s.project_id CROSS JOIN review_pull_memberships m ON m.project_id=s.project_id AND m.number=q.value AND m.start_revision<=s.revision AND (m.end_revision IS NULL OR s.revision<m.end_revision) CROSS JOIN review_pull_versions v ON m.project_id=v.project_id AND m.number=v.number AND m.version_revision=v.version_revision WHERE NOT EXISTS(SELECT 1 FROM review_workspace w WHERE w.project_id=s.project_id AND w.snapshot_id=s.snapshot_id)`,
}

// baselineDomainVersions is the schema version recorded for each storage domain.
var baselineDomainVersions = map[string]int{
	"connector_events":                  1,
	"coordination_import":               2,
	"credential_labels":                 1,
	"history_collection":                1,
	"inbox":                             6,
	"inbox_attention":                   4,
	"instance_health":                   5,
	"job_progress_retention":            1,
	"jobs":                              14,
	"managed_backup_publications":       1,
	"managed_backup_unusable":           1,
	"managed_backups":                   1,
	"oauth":                             1,
	"operator_variables":                1,
	"project_archives":                  1,
	"project_handles":                   1,
	"project_management":                1,
	"project_map":                       7,
	"project_presentation":              1,
	"project_roles":                     1,
	"project_tracking":                  1,
	"project_watched_branches":          1,
	"public_site":                       1,
	"review_active_queue_projection":    1,
	"review_activity_index":             1,
	"review_adjudication":               2,
	"review_adoption_obligations":       2,
	"review_applicability":              1,
	"review_checkpoint_publication":     1,
	"review_cli_capture_releases":       1,
	"review_comparison":                 2,
	"review_evidence":                   6,
	"review_execution":                  13,
	"review_execution_indexes":          3,
	"review_fronts":                     1,
	"review_hosted_capture_releases":    1,
	"review_hosted_continuations":       1,
	"review_hosted_observation_prunes":  1,
	"review_hosted_reply_waits":         1,
	"review_hosted_request_times":       1,
	"review_hosted_submission_evidence": 1,
	"review_hosted_unread_releases":     1,
	"review_intent_rebindings":          1,
	"review_notifications":              1,
	"review_policy":                     2,
	"review_queue_membership":           2,
	"review_queue_priority":             1,
	"review_retention_indexes":          1,
	"review_round_adoption":             1,
	"review_rounds":                     6,
	"review_route_policy":               2,
	"review_scheduling":                 2,
	"review_selection":                  1,
	"review_selection_decision_history": 1,
	"review_source_refresh":             3,
	"review_source_refusals":            4,
	"review_source_retries":             2,
	"reviews":                           14,
	"worker_retirements":                1,
}

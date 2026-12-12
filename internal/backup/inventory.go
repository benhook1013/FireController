package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/adoptionholds"
	"github.com/benhook1013/FireController/internal/coordimport"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/opvars"
	"github.com/benhook1013/FireController/internal/presentation"
	"github.com/benhook1013/FireController/internal/projectmap"
	"github.com/benhook1013/FireController/internal/publicsite"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewruntime"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/benhook1013/FireController/internal/strictjson"
	"github.com/benhook1013/FireController/internal/tracking"
	sqlite3 "modernc.org/sqlite/lib"
)

const maxCLIExhaustionArtifactBytes int64 = reviewruntime.MaxCLIExhaustionArtifactBytes

var cliName = regexp.MustCompile(`^review_attempt_[0-9a-f]{32}\.json$`)
var hostedName = regexp.MustCompile(`^review_attempt_[0-9a-f]{32}-hosted-[0-9a-f]{64}\.json$`)

func artifactPath(path string) (string, int64, bool) {
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		return "", 0, false
	}
	switch parts[0] {
	case "cli-exhaustion-captures":
		if cliName.MatchString(parts[1]) {
			return strings.TrimSuffix(parts[1], ".json"), maxCLIExhaustionArtifactBytes, true
		}
	case "review-captures":
		if cliName.MatchString(parts[1]) {
			return strings.TrimSuffix(parts[1], ".json"), maxCLICaptureBytes, true
		}
	case "hosted-review-captures":
		if hostedName.MatchString(parts[1]) {
			return parts[1][:len("review_attempt_")+32], maxHostedCaptureBytes, true
		}
	}
	return "", 0, false
}

// Each managed-directory walk is bounded to maxArtifacts entries, including
// ignored temporary/unrelated names; the combined retained inventory has the
// same bound. Database bytes and artifact sums stream without a deployment cap.
func copyInventory(ctx context.Context, source, destination string) ([]Artifact, error) {
	items := make([]Artifact, 0)
	for _, name := range []string{"review-captures", "hosted-review-captures", "cli-exhaustion-captures"} {
		dir := filepath.Join(source, name)
		_, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || privateDirectory(dir, false) != nil {
			return nil, invalid()
		}
		f, err := os.Open(dir)
		if err != nil {
			return nil, unavailable()
		}
		entries := 0
		for {
			batch, e := f.ReadDir(512)
			if e != nil && e != io.EOF {
				f.Close()
				return nil, unavailable()
			}
			for _, entry := range batch {
				entries++
				if entries > maxArtifacts || checkContext(ctx) != nil {
					f.Close()
					return nil, unavailable()
				}
				relative := name + "/" + entry.Name()
				_, limit, recognized := artifactPath(relative)
				if !recognized {
					continue
				}
				info, err := entry.Info()
				if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
					f.Close()
					return nil, invalid()
				}
				if len(items) >= maxArtifacts {
					f.Close()
					return nil, invalid()
				}
				if privateDirectory(filepath.Join(destination, name), true) != nil {
					f.Close()
					return nil, invalid()
				}
				a, err := copyPrivate(ctx, filepath.Join(dir, entry.Name()), filepath.Join(destination, name, entry.Name()), limit)
				if err != nil {
					f.Close()
					return nil, err
				}
				a.Path = relative
				if name == "hosted-review-captures" && !strings.HasSuffix(relative, "-"+a.SHA256+".json") {
					f.Close()
					return nil, invalid()
				}
				items = append(items, a)
			}
			if e == io.EOF {
				break
			}
		}
		f.Close()
		if len(items) > 0 {
			if _, err := os.Lstat(filepath.Join(destination, name)); err == nil {
				if err = syncDirectory(filepath.Join(destination, name)); err != nil {
					return nil, err
				}
			}
		}
	}
	return items, nil
}
func checkBundleFiles(ctx context.Context, root string, expected map[string]bool) error {
	directory, err := os.Open(root)
	if err != nil {
		return unavailable()
	}
	var entries []os.DirEntry
	for {
		batch, e := directory.ReadDir(7)
		entries = append(entries, batch...)
		if len(entries) > 6 {
			directory.Close()
			return invalid()
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			directory.Close()
			return unavailable()
		}
		if checkContext(ctx) != nil {
			directory.Close()
			return unavailable()
		}
	}
	directory.Close()
	found := map[string]bool{}
	for _, entry := range entries {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		name := entry.Name()
		if name == "review-captures" || name == "hosted-review-captures" || name == "cli-exhaustion-captures" {
			dir := filepath.Join(root, name)
			if privateDirectory(dir, false) != nil {
				return invalid()
			}
			f, err := os.Open(dir)
			if err != nil {
				return unavailable()
			}
			count := 0
			for {
				batch, e := f.ReadDir(512)
				if e != nil && e != io.EOF {
					f.Close()
					return unavailable()
				}
				for _, child := range batch {
					count++
					if checkContext(ctx) != nil {
						f.Close()
						return unavailable()
					}
					if count > maxArtifacts {
						f.Close()
						return invalid()
					}
					relative := name + "/" + child.Name()
					if !expected[relative] {
						f.Close()
						return invalid()
					}
					if _, err = privateFile(filepath.Join(dir, child.Name())); err != nil {
						f.Close()
						return err
					}
					found[relative] = true
				}
				if e == io.EOF {
					break
				}
			}
			f.Close()
		} else {
			if !expected[name] {
				return invalid()
			}
			if _, err = privateFile(filepath.Join(root, name)); err != nil {
				return err
			}
			found[name] = true
		}
	}
	for path := range expected {
		if !found[path] {
			return invalid()
		}
	}
	return nil
}

type sqlReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type tableVersion struct {
	domain  string
	since   int
	columns string
}

// Fixed application schema bounds are intentionally independent of migration
// execution. Inspection never opens a Store or installs/rewrites a schema.
var supportedDomains = map[string]int{"event_assignment_index": core.EventAssignmentIndexSchemaVersion, "event_assignment_expiry_index": core.EventAssignmentExpiryIndexSchemaVersion, "event_message_send_index": core.EventMessageSendIndexSchemaVersion, "event_review_observed_index": core.EventReviewObservedIndexSchemaVersion, reviewexec.ReviewObservedEventIndexDomain: 1, "review_queue_priority": 1, "review_scheduling": 2, "review_intent_rebindings": 1, "review_selection_decision_history": 1, "review_hosted_continuations": 1, "review_source_retries": 2, reviews.ExternalHostedIdentityDomain: 1, "coordination_import": 2, opvars.Domain: 1, tracking.Domain: 1, reviews.ActiveQueueProjectionDomain: 3, reviews.ActivityIndexDomain: 1, reviews.RunOrderBasisDomain: 1, reviews.CurrentNonworkerFrontDomain: 1, reviews.QueueWindowCacheDomain: 1, "review_retention_indexes": 1, "review_hosted_request_times": 1, "review_notifications": 1, "project_handles": 1, "worker_display_order": 1, "review_fronts": 1, "project_management": 1, "worker_retirements": 1, "review_selection": 1, "review_adoption_obligations": 2, "review_round_adoption": 1, "review_rounds": 6, "review_comparison": 2, "review_route_policy": 2, "review_applicability": 1, "public_site": 1, "project_presentation": 3, "project_map": 12, "jobs": 10, jobs.ProgressRetentionDomain: 1, jobs.AssignmentProvenanceDomain: 1, "inbox": inbox.WorkerCreationSchemaVersion, "reviews": reviews.ReviewTopologySchemaVersion, "review_policy": 1, "review_execution": 12, "review_source_refusals": 4, "review_execution_indexes": 4, "review_evidence": 6, "review_hosted_submission_evidence": 1, "review_adjudication": 2, "review_source_refresh": 3, "review_checkpoint_publication": 1, "managed_backups": 1, "managed_backup_publications": 1, "recovery_history": 1, managedRetentionDomain: 1, managedUnusableDomain: 1}
var tables = map[string]tableVersion{
	"review_external_hosted_identities": {reviews.ExternalHostedIdentityDomain, 1, "project_id run_id origin_snapshot_id origin_revision origin_event_sequence repository_id pull_number source_run_id head_sha provider_attempt_id review_ids_json"},
	"operator_variable_history":         {"operator_variables", 1, "project_id key revision value actor_id created_at"},
	"tracking_milestones":               {"project_tracking", 1, "project_id key state revision record_json"},
	"tracking_milestone_history":        {"project_tracking", 1, "project_id milestone_key revision actor_id record_json created_at"},
	"tracking_items":                    {"project_tracking", 1, "project_id key status milestone_key parent_key position revision record_json"},
	"tracking_item_history":             {"project_tracking", 1, "project_id item_key revision actor_id record_json created_at"},
	"tracking_item_links":               {"project_tracking", 1, "project_id item_key target_type target_ref role"},
	"job_summaries":                     {"jobs", 7, "project_id job_id revision job_revision title body actor_id worker_id created_at"},
	"job_summary_history":               {"jobs", 7, "project_id job_id revision job_revision title body actor_id worker_id created_at"},
	"job_progress":                      {"jobs", 8, "project_id job_id job_revision summary next blocker evidence_json"},
	"job_progress_history":              {"jobs", 8, "sequence id project_id job_id job_revision actor_id worker_id summary next blocker evidence_json created_at"},
	"job_blockers":                      {"jobs", 9, "project_id job_id blocker_job_id"},
	"job_assignment_cutover":            {jobs.AssignmentProvenanceDomain, 1, "singleton legacy_through_sequence"},
	"job_assignment_provenance":         {jobs.AssignmentProvenanceDomain, 1, "project_id job_id revision actor_principal_id actor_worker_id previous_worker_id next_worker_id sender_omitted"},
	"review_active_queue_versions":      {reviews.ActiveQueueProjectionDomain, 1, "project_id id member_count gc_pending"},
	"review_active_queue_positions":     {reviews.ActiveQueueProjectionDomain, 1, "project_id version_id position number"},
	"review_active_queue_snapshots":     {reviews.ActiveQueueProjectionDomain, 1, "project_id snapshot_id version_id"},
	"review_active_queue_nodes":         {reviews.ActiveQueueProjectionDomain, 3, "project_id id left_id right_id contents"},
	"review_active_queue_roots":         {reviews.ActiveQueueProjectionDomain, 3, "project_id version_id root_id"},
	"review_active_queue_node_gc":       {reviews.ActiveQueueProjectionDomain, 3, "project_id node_id"},

	"review_finding_texts":             {"reviews", 14, "project_id run_id source_finding_id text_revision title detail severity"},
	"review_size_completions":          {"reviews", reviews.ReviewSizeCompletionSchemaVersion, "project_id pull_number start_revision end_revision completed_count"},
	"review_topology_claims":           {"reviews", reviews.ReviewTopologySchemaVersion, "project_id kind repository_id ref start_revision end_revision claims sum_open_pull_numbers"},
	"review_activity_current":          {reviews.ActivityIndexDomain, 1, "project_id kind source identity pull_number finish_seconds finish_nanos channel classification"},
	"review_activity_undated":          {reviews.ActivityIndexDomain, 1, "project_id kind pull_number count"},
	"review_run_order_bases":           {reviews.RunOrderBasisDomain, 1, "project_id pull_number effective_revision prefix_end_order"},
	"review_run_order_transitions":     {reviews.RunOrderBasisDomain, 1, "project_id pull_number effective_revision prefix_end_order"},
	"review_worker_run_front":          {reviews.RunOrderBasisDomain, 1, "project_id id pull_number start_revision physical_order event_known event_seconds event_nanos"},
	"review_worker_run_totals":         {reviews.RunOrderBasisDomain, 1, "project_id pull_number count"},
	"review_delivery_child_candidates": {reviews.RunOrderBasisDomain, 1, "project_id id pull_number"},
	"review_nonworker_front_pulls":     {reviews.CurrentNonworkerFrontDomain, 1, "project_id pull_number indexed"},
	"review_nonworker_run_front":       {reviews.CurrentNonworkerFrontDomain, 1, "project_id pull_number id start_revision physical_order event_known event_seconds event_nanos"},
	"review_hosted_request_times":      {"review_hosted_request_times", 1, "project_id run_id pull_number head_sha source_run_id requested_at"},
	"review_pr_followers":              {"review_notifications", 1, "project_id pull_number worker_id mode revision updated_at"},

	"review_front_frames":                 {"review_fronts", 1, "project_id channel repository_id configuration_revision checked_at source_observed_at complete source_reason prefix_json"},
	"review_operation_waits":              {"review_execution", 9, "operation_id baseline_attempt_id retry_not_before paused"},
	"worker_retirements":                  {"worker_retirements", 1, "project_id worker_id retired_at actor_id"},
	"review_selections":                   {"review_selection", 1, "id project_id actor_id worker_id channel configuration_revision policy_revision capability_fingerprint expected_pull_number state reason revision operation_id created_at updated_at"},
	"review_hosted_discovery_state":       {"reviews", 11, "project_id repository_id pull_number cutoff_at initialized_at"},
	"review_pull_versions":                {"reviews", 4, "project_id number version_revision title state head_sha base_ref base_sha ci_state mergeability complete run_count attempt_count recent_runs_json latest_attempts_json"},
	"review_run_versions":                 {"reviews", 4, "project_id id version_revision pull_number source source_run_id channel head_sha reviewer scope outcome attributable complete started_at finished_at found accepted routed finalized fixed coverage_limits_json"},
	"review_finding_versions":             {"reviews", 4, "project_id run_id run_version_revision pull_number position source_finding_id title detail severity disposition decision_reason actor decided_at fix_sha proof_note resolved_at route_json"},
	"review_attempt_versions":             {"reviews", 4, "project_id source source_attempt_id version_revision pull_number channel head_sha state started_at finished_at duration_seconds source_run_id trigger_id provider_review_id"},
	"review_retired_versions":             {"reviews", 4, "project_id number version_revision reason"},
	"review_pull_memberships":             {"reviews", 4, "project_id number start_revision end_revision version_revision position"},
	"review_run_memberships":              {"reviews", 4, "project_id id start_revision end_revision version_revision pull_number run_order"},
	"review_attempt_memberships":          {"reviews", 4, "project_id source source_attempt_id start_revision end_revision version_revision pull_number position"},
	"review_retired_memberships":          {"reviews", 4, "project_id number start_revision end_revision version_revision position"},
	"review_current_pulls":                {"reviews", 4, "project_id number start_revision position"},
	"review_current_runs":                 {"reviews", 4, "project_id id start_revision pull_number run_order"},
	"review_current_attempts":             {"reviews", 4, "project_id source source_attempt_id start_revision pull_number position"},
	"review_current_retired":              {"reviews", 4, "project_id number start_revision position"},
	"review_current_totals":               {"reviews", 5, "project_id pull_number run_count attempt_count incomplete_run_count"},
	"review_current_attempt_order":        {"reviews", 5, "project_id source source_attempt_id pull_number channel sort_key position"},
	"review_current_run_order":            {"reviews", 6, "project_id id pull_number channel outcome finalized run_order"},
	"project_publications":                {"public_site", 1, "project_id revision slug enabled manifest_json round_salt generation public_revision public_updated_at refresh_error"},
	"public_project_snapshots":            {"public_site", 1, "project_id generation revision content_json created_at"},
	"managed_backup_retention_scopes":     {managedRetentionDomain, 1, "source_instance_id destination pending"},
	"managed_backup_unusable":             {managedUnusableDomain, 1, "bundle_id destination source_instance_id manifest_sha256 reason recorded_at"},
	"managed_backup_publication_holds":    {"managed_backup_publications", 1, "bundle_id destination source_instance_id manifest_sha256 summary_json"},
	"project_presentations":               {"project_presentation", 1, "project_id revision state_json"},
	"project_presentation_history":        {"project_presentation", 1, "project_id revision actor_id state_json created_at"},
	"active_worker_display":               {"project_presentation", 3, "project_id id name"},
	"project_map_entries":                 {"project_map", 1, "project_id id kind title state archived revision state_json"},
	"project_map_entry_history":           {"project_map", 1, "project_id entry_id revision actor_id state_json created_at"},
	"job_workstreams":                     {"project_map", 1, "project_id job_id revision workstream_id workstream_title"},
	"job_workstream_history":              {"project_map", 1, "project_id job_id revision workstream_id workstream_title actor_id job_revision created_at"},
	"project_map_import_sources":          {"project_map", 2, "project_id source_key revision record_json"},
	"project_map_import_history":          {"project_map", 2, "project_id source_key revision actor_id worker_id record_json created_at"},
	"project_map_import_items":            {"project_map", 2, "project_id source_key item_key entry_id entry_revision source_revision"},
	"project_map_import_identities":       {"project_map", 4, "project_id source_key item_key entry_id"},
	"project_map_import_approvals":        {"project_map", 5, "project_id source_key item_key entry_id entry_revision source_revision"},
	"project_map_import_membership":       {"project_map", 6, "project_id source_key item_key entry_id source_revision"},
	"project_map_import_approval_history": {"project_map", 7, "project_id source_key item_key source_revision entry_id entry_revision"},
	"project_map_import_source_proofs":    {"project_map", 9, "project_id source_key revision record_sha256"},

	"project_map_import_latest_occurrences": {"project_map", 12, "project_id source_key item_key source_revision"},

	"project_map_import_initial_captures": {"project_map", 11, "project_id source_key item_key entry_id entry_revision source_revision"},
	"project_map_import_first_captures":   {"project_map", 10, "project_id source_key item_key entry_revision entry_id source_revision"},

	"notes":                      {"jobs", 6, "project_id id worker_id job_id phase kind body status status_reason revision created_at updated_at"},
	"note_revisions":             {"jobs", 6, "project_id note_id revision worker_id job_id phase kind body status status_reason created_at updated_at actor_id actor_worker_id recorded_at"},
	"worker_pause_state":         {"jobs", 5, "project_id worker_id revision paused reason"},
	"worker_pause_history":       {"jobs", 5, "project_id worker_id revision paused reason actor_id actor_worker_id created_at"},
	"worker_primary_jobs":        {"jobs", 4, "project_id worker_id revision job_id"},
	"worker_primary_job_history": {"jobs", 4, "project_id worker_id revision job_id actor_id actor_worker_id reason created_at"},
	"job_updates":                {"jobs", 3, "sequence id project_id job_id job_revision actor_id worker_id body evidence_json created_at"},
	"job_checklists":             {"jobs", 3, "project_id job_id revision job_revision actor_id worker_id items_json created_at"},
	"job_checklist_history":      {"jobs", 3, "project_id job_id revision job_revision actor_id worker_id items_json created_at"},
	"restore_history":            {"recovery_history", 1, "instance_id body_json"},
	"managed_backup_state":       {"managed_backups", 1, "singleton body_json"},
	"managed_backup_bundles":     {"managed_backups", 1, "sequence id destination source_instance_id manifest_sha256 created_at state"},

	"coordination_import_messages": {"coordination_import", 2, "project_id source source_key message_id conversation_id reply_message_id import_revision item_sha256 source_sha256 item_json created_at"},
	"coordination_import_state":    {"coordination_import", 1, "project_id revision"},
	"coordination_import_records":  {"coordination_import", 1, "project_id source source_key job_id import_revision item_sha256 source_sha256 item_json created_at"},
	"coordination_import_batches":  {"coordination_import", 1, "project_id revision source source_sha256 payload_sha256 actor_id worker_id created_at"}, "project_handles": {"project_handles", 1, "project_id handle"},
	"metadata": {"", 1, "key value"}, "projects": {"", 1, "id name github_repository_id repository"}, "workers": {"", 1, "project_id id name"}, "credentials": {"", 1, "id principal_id token_sha256 is_admin revoked"}, "grants": {"", 1, "credential_id project_id can_read can_write"}, "receipts": {"", 1, "principal_id project_id operation target key fingerprint response_json"}, "events": {"", 1, "sequence project_id event_type resource_id revision actor_id payload_json created_at"},
	"jobs": {"jobs", 1, "project_id id title brief worker_id status revision created_at updated_at"}, "job_history": {"jobs", 1, "project_id job_id revision actor_id state_json created_at"}, "job_checkpoints": {"jobs", 2, "sequence id project_id job_id job_revision actor_id worker_id done next blocker evidence_json created_at"},
	"inbox_conversations": {"inbox", 1, "project_id id root_message_id"}, "inbox_messages": {"inbox", 1, "sequence project_id id conversation_id sender_worker_id recipient_worker_id reply_to_message_id body created_at"}, "inbox_recipient_state": {"inbox", 1, "project_id message_id worker_id seen acknowledged revision"},
	"inbox_worker_creation": {"inbox", inbox.WorkerCreationSchemaVersion, "message_sequence sent_sequence"},
	"review_snapshots":      {"reviews", 1, "project_id snapshot_id revision repository_id source observed_at recorded_at payload_sha256"}, "review_workspace": {"reviews", 1, "project_id revision snapshot_id"}, "review_pulls": {"reviews", 1, "project_id snapshot_id position number title state head_sha base_ref base_sha ci_state mergeability complete run_count attempt_count recent_runs_json latest_attempts_json"}, "review_runs": {"reviews", 1, "project_id snapshot_id pull_number run_order id source source_run_id channel head_sha reviewer scope outcome attributable complete started_at finished_at found accepted routed finalized fixed coverage_limits_json"}, "review_findings": {"reviews", 1, "project_id snapshot_id pull_number run_id position source_finding_id title detail severity disposition decision_reason actor decided_at fix_sha proof_note resolved_at"}, "review_attempts": {"reviews", 1, "project_id snapshot_id pull_number position source source_attempt_id channel head_sha state started_at finished_at duration_seconds source_run_id trigger_id provider_review_id"}, "review_retired_pulls": {"reviews", 1, "project_id snapshot_id position number reason"},
	"review_policy_config":    {"review_policy", 1, "project_id revision body_json actor_id created_at"},
	"review_execution_config": {"review_execution", 1, "project_id revision body_json"}, "review_operations": {"review_execution", 1, "id project_id actor_id worker_id configuration_revision pull_number channel head_sha state revision reason attempt_id created_at updated_at"}, "review_execution_attempts": {"review_execution", 1, "id operation_id project_id provider account state revision anchor_json intent external_id"}, "review_execution_reservations": {"review_execution", 1, "provider repository_id pull_number action_class account attempt_id"}, "review_execution_transitions": {"review_execution", 1, "attempt_id revision state reason external_id created_at"}, "review_cli_preflight": {"review_execution", 4, "attempt_id project_id body_json"}, "review_hosted_preflight": {"review_execution", 6, "attempt_id project_id body_json"}, "review_hosted_allowance_queries": {"review_execution", 6, "id project_id attempt_id operation_id capability_fingerprint revision body_json"},
	"review_execution_evidence": {"review_evidence", 1, "id project_id attempt_id operation_id body_json fingerprint"}, "review_hosted_observations": {"review_evidence", 3, "id project_id attempt_id operation_id position capture_sha256 capture_bytes body_json"},
	"review_adjudication_state": {"review_adjudication", 1, "evidence_id project_id revision body_json"}, "review_adjudication_changes": {"review_adjudication", 1, "evidence_id revision project_id actor_id kind finding_index input_json created_at"}, "review_finding_routes": {"review_adjudication", 2, "id project_id repository_id source_evidence_id finding_index source_pull_number source_head_sha target_pull_number state revision disposition has_fix created_at body_json"}, "review_finding_route_revisions": {"review_adjudication", 2, "route_id project_id revision actor_id kind created_at body_json"},
	"review_source_refreshes":        {"review_source_refresh", 1, "id project_id repository_id actor_id worker_id configuration_revision capability_id capability_fingerprint pull_number head_sha state revision reason created_at updated_at observation_json"},
	"review_checkpoint_publications": {"review_checkpoint_publication", 1, "id project_id evidence_id state revision created_at body_json"}, "review_checkpoint_revisions": {"review_checkpoint_publication", 1, "publication_id revision actor_id created_at body_json"}, "review_checkpoint_intents": {"review_checkpoint_publication", 1, "publication_id revision body_json"},
	"review_comparison_proofs":          {"review_comparison", 1, "operation_id project_id pull_number channel state repository_id candidate_sha base_sha parent_sha parent_pull_number base_ref evidence_id"},
	"review_adoption_sources":           {"review_adoption_obligations", 1, "project_id namespace repository_id snapshot_sha256 revision"},
	"review_adoption_imports":           {"review_adoption_obligations", 1, "project_id namespace revision batch_json batch_sha256 actor_id worker_id created_at"},
	"review_adoption_obligations":       {"review_adoption_obligations", 1, "id project_id namespace source_key source_revision original_json original_sha256 status revision actor_id worker_id created_at"},
	"review_adoption_targets":           {"review_adoption_obligations", 1, "obligation_id project_id pull_number"},
	"review_adoption_resolutions":       {"review_adoption_obligations", 1, "obligation_id revision reason evidence_json actor_id worker_id resolved_at"},
	"review_adoption_retargets":         {"review_adoption_obligations", 2, "obligation_id revision target_pull_number targets_json reason actor_id worker_id changed_at"},
	"review_round_adoptions":            {"review_round_adoption", 1, "project_id pull_number channel grant_revision epoch source source_key source_sha256 prepared_json"},
	"review_hosted_submission_evidence": {"review_hosted_submission_evidence", 1, "attempt_id project_id head_sha trigger_id submitted_at observed_at"},
	"review_round_external_credits":     {"review_rounds", 6, "batch_id project_id pull_number channel epoch revision ordinal accepted completed_at"},
	"review_round_external_members":     {"review_rounds", 6, "project_id run_id batch_id"},
	"review_applicability":              {"review_applicability", 1, "id project_id evidence_id repository_id pull_number channel candidate_sha base_sha parent_sha parent_pull_number base_ref body_json"},
	"review_cli_evidence_recovery":      {"review_evidence", 6, "evidence_id project_id original_body_json original_fingerprint recovered_fingerprint recovered_at"},
	"review_activity_evidence":          {"review_evidence", 5, "attempt_id project_id body_json"},
	"review_queue_priority":             {"review_queue_priority", 1, "project_id revision pulls_json"},
	"review_scheduling":                 {"review_scheduling", 1, "project_id revision automatic_hosted actor_id worker_id credential_id updated_at"},
	"review_pull_scheduling":            {"review_scheduling", 1, "project_id pull_number revision paused reason actor_id updated_at"},
	"review_automatic_selections":       {"review_scheduling", 1, "selection_id project_id scheduling_revision basis_sha256 settled_basis_sha256 pull_number pull_basis_sha256 actor_id worker_id credential_id"},
	"review_intent_rebindings":          {"review_intent_rebindings", 1, "successor_operation_id predecessor_operation_id root_operation_id project_id intent_created_at not_before cli_exhaustions source_retries depth rebound_at source_json"},
	"review_selection_decision_history": {"review_selection_decision_history", 1, "sequence project_id channel phase fingerprint body first_seen_at last_seen_at occurrences"},
	"review_hosted_continuations":       {"review_hosted_continuations", 1, "root_attempt project_id root_operation release_revision capture_sha256 anchor_json scheduling_revision configuration_revision policy_revision accepted_sequence not_before child_selection child_operation"},
	"review_source_retries":             {"review_source_retries", 1, "attempt_id operation_id source_group observed_at retry_not_before sequence"},
	"review_round_controls":             {"review_rounds", 1, "project_id pull_number channel revision epoch grant_revision closed minimum maximum taper used dry tapered actor_id created_at updated_at"},
	"review_round_changes":              {"review_rounds", 1, "project_id pull_number channel revision epoch action body_json worker_id"},
	"review_round_operation_bindings":   {"review_rounds", 1, "operation_id project_id pull_number channel epoch grant_revision"},
	"review_round_completions":          {"review_rounds", 1, "operation_id evidence_id project_id pull_number channel epoch ordinal accepted completed_at"},
	"review_route_policy_facts":         {"review_route_policy", 1, "route_id project_id target_pull_number revision active pending"},
	"review_route_policy_invalidations": {"review_route_policy", 1, "project_id target_pull_number route_id"},
}

// workerStateColumn preserves the composite identities and explicit values
// required by worker-state UPSERTs and immutable per-worker revision history.
func workerStateColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	history := table == "worker_primary_job_history" || table == "worker_pause_history"
	pause := table == "worker_pause_state" || table == "worker_pause_history"
	expectedKind, expectedNotNull, expectedPK := "TEXT", 1, 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "worker_id":
		expectedPK = 2
	case "revision":
		expectedKind = "INTEGER"
		if history {
			expectedPK = 3
		}
	case "job_id":
		if pause {
			return false
		}
		expectedNotNull = 0
	case "paused":
		if !pause {
			return false
		}
		expectedKind = "INTEGER"
	case "reason":
		if !history && !pause {
			return false
		}
	case "actor_id", "actor_worker_id", "created_at":
		if !history {
			return false
		}
	default:
		return false
	}
	return kind == expectedKind && notnull == expectedNotNull && pk == expectedPK
}

func noteColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	expectedKind, expectedNull, expectedPK := "TEXT", 1, 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "id", "note_id":
		expectedPK = 2
	case "revision":
		expectedKind = "INTEGER"
		if table == "note_revisions" {
			expectedPK = 3
		}
	case "worker_id", "job_id":
		expectedNull = 0
	case "phase", "kind", "body", "status", "status_reason", "created_at", "updated_at", "actor_id", "actor_worker_id", "recorded_at":
	default:
		return false
	}
	return kind == expectedKind && notnull == expectedNull && pk == expectedPK
}

// Map UPSERTs and retained identities depend on exact integer/nullable and key shapes.
func projectMapColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	expectedKind, expectedNull, expectedPK := "TEXT", 1, 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "id", "entry_id", "job_id":
		if table != "project_map_import_items" && table != "project_map_import_identities" && table != "project_map_import_approvals" && table != "project_map_import_membership" && table != "project_map_import_approval_history" && table != "project_map_import_first_captures" && table != "project_map_import_initial_captures" {
			expectedPK = 2
		}
	case "source_key":
		expectedPK = 2
	case "item_key":
		expectedPK = 3
	case "revision":
		expectedKind = "INTEGER"
		if table == "project_map_entry_history" || table == "job_workstream_history" || table == "project_map_import_history" || table == "project_map_import_source_proofs" {
			expectedPK = 3
		}
	case "archived", "job_revision", "entry_revision", "source_revision":
		expectedKind = "INTEGER"
		if column == "source_revision" && table == "project_map_import_approval_history" || column == "entry_revision" && table == "project_map_import_first_captures" {
			expectedPK = 4
		}
	case "workstream_id":
		expectedNull = 0
	case "kind", "title", "state", "state_json", "actor_id", "worker_id", "record_json", "record_sha256", "created_at", "workstream_title":
	default:
		return false
	}
	return kind == expectedKind && notnull == expectedNull && pk == expectedPK
}

func presentationColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	if table == "active_worker_display" {
		switch column {
		case "project_id":
			return kind == "TEXT" && notnull == 1 && pk == 1
		case "id":
			return kind == "TEXT" && notnull == 1 && pk == 2
		case "name":
			return kind == "TEXT" && notnull == 1 && pk == 0
		default:
			return false
		}
	}
	expectedKind, expectedPK := "TEXT", 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "revision":
		expectedKind = "INTEGER"
		if table == "project_presentation_history" {
			expectedPK = 2
		}
	case "state_json", "actor_id", "created_at":
	default:
		return false
	}
	return kind == expectedKind && notnull == 1 && pk == expectedPK
}

// Public publication UPSERTs and generation-scoped immutable snapshots depend
// on these exact identities, types and explicit values, not just column names.
func publicSiteColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	expectedKind, expectedPK := "TEXT", 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "generation":
		if table == "public_project_snapshots" {
			expectedPK = 2
		}
	case "revision":
		expectedKind = "INTEGER"
		if table == "public_project_snapshots" {
			expectedPK = 3
		}
	case "enabled", "public_revision":
		expectedKind = "INTEGER"
	case "slug", "manifest_json", "round_salt", "public_updated_at", "refresh_error", "content_json", "created_at":
	default:
		return false
	}
	return kind == expectedKind && notnull == 1 && pk == expectedPK
}

func validatePublicSiteIdentity(ctx context.Context, db sqlReader) error {
	var uniqueSlug bool
	if db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM pragma_index_list('project_publications') i WHERE i."unique"=1 AND i.partial=0
 AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=1
 AND EXISTS (SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND name='slug' AND cid>=0 AND coll='BINARY')
)`).Scan(&uniqueSlug) != nil || !uniqueSlug {
		return invalid()
	}
	return nil
}

// These identities are required by checklist UPSERTs, immutable revisions and
// server-generated update sequences. Column names alone do not establish them.
func jobProgressColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	expectedKind, expectedNull, expectedPK := "TEXT", 1, 0
	updates := table == "job_updates"
	switch column {
	case "sequence":
		if !updates {
			return false
		}
		expectedKind, expectedNull, expectedPK = "INTEGER", 0, 1
	case "project_id":
		if !updates {
			expectedPK = 1
		}
	case "job_id":
		if !updates {
			expectedPK = 2
		}
	case "revision":
		if updates {
			return false
		}
		expectedKind = "INTEGER"
		if table == "job_checklist_history" {
			expectedPK = 3
		}
	case "job_revision":
		expectedKind = "INTEGER"
	case "id", "body", "evidence_json":
		if !updates {
			return false
		}
	case "items_json":
		if updates {
			return false
		}
	case "actor_id", "worker_id", "created_at":
	default:
		return false
	}
	return kind == expectedKind && notnull == expectedNull && pk == expectedPK
}

// SQLite exposes the primary-key shape through table_xinfo but not whether its
// generated rowid is AUTOINCREMENT. Verify the supported migration's leading
// declaration, rather than matching that keyword inside comments or strings.
var jobUpdateSequence = regexp.MustCompile(`(?i)^CREATE\s+TABLE\s+(?:job_updates|"job_updates")\s*\(\s*sequence\s+INTEGER\s+PRIMARY\s+KEY\s+AUTOINCREMENT\s*,`)

func validateJobUpdateIdentity(ctx context.Context, db sqlReader) error {
	var definition sql.NullString
	if db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='table' AND name='job_updates'`).Scan(&definition) != nil || !definition.Valid || !jobUpdateSequence.MatchString(definition.String) {
		return invalid()
	}
	// The generated opaque ID is independently unique; an index with extra
	// columns, an expression, a partial predicate or another collation cannot
	// substitute for that identity. Index names are not part of the contract.
	var uniqueID bool
	if db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM pragma_index_list('job_updates') i WHERE i."unique"=1 AND i.partial=0
 AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=1
 AND EXISTS (SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND name='id' AND cid>=0 AND coll='BINARY')
)`).Scan(&uniqueID) != nil || !uniqueID {
		return invalid()
	}
	return nil
}

func validateSchema(ctx context.Context, db sqlReader, allowInactive bool) (map[string]int, error) {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return nil, schemaInventoryError(ctx)
	}
	if version < 1 || version > 6 {
		return nil, invalid()
	}
	if err := validateBaseMigrationNamespace(ctx, db, version); err != nil {
		return nil, err
	}
	validateWorkers := core.ValidateActiveWorkerNames
	if version == 6 {
		validateWorkers = core.ValidateWorkerSchemaV6
	} else if err := validatePredecessorWorkerCopy(ctx, db); err != nil {
		return nil, err
	}
	if err := validateWorkers(ctx, db); err != nil {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		return nil, invalid()
	}
	// The separately checked grants, v2+ receipts, and pre-v6 workers
	// accept SQLite-equivalent spelling; all other names remain exact.
	// The registry includes all supported versions. Connector credentials are
	// separately validated and not in the registry. Fetch one extra to detect overflow.
	tableLimit := len(tables)
	if version >= 4 {
		tableLimit++
	}
	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(name AS BLOB))<=128 THEN CASE WHEN name='grants' COLLATE NOCASE THEN 'grants'
  WHEN ? >= 2 AND name='receipts' COLLATE NOCASE THEN 'receipts'
  WHEN ? < 6 AND name='workers' COLLATE NOCASE THEN 'workers' ELSE name END END
 FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' LIMIT ?`, version, version, tableLimit+1)
	if err != nil {
		return nil, schemaInventoryError(ctx)
	}
	actual := map[string]bool{}
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil || len(actual) >= tableLimit || actual[name] {
			rows.Close()
			return nil, invalid()
		}
		actual[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, schemaInventoryError(ctx)
	}
	if !actual["metadata"] {
		return nil, invalid()
	}
	rows, err = db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(key AS BLOB))<=128 THEN key END,CASE WHEN length(CAST(value AS BLOB))<=4096 THEN value END FROM metadata WHERE key LIKE 'schema:%' OR key LIKE 'restore:%' LIMIT 129`)
	if err != nil {
		return nil, invalid()
	}
	versions := map[string]int{}
	count := 0
	for rows.Next() {
		count++
		var key, value string
		if rows.Scan(&key, &value) != nil || count > 128 {
			rows.Close()
			return nil, invalid()
		}
		if strings.HasPrefix(key, "restore:") {
			continue // Exact recovery state and history are validated below.
		}
		name := strings.TrimPrefix(key, "schema:")
		max, ok := supportedDomains[name]
		n, e := strconv.Atoi(value)
		if !ok || e != nil || n < 1 || n > max || strconv.Itoa(n) != value {
			rows.Close()
			return nil, invalid()
		}
		versions[name] = n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, invalid()
	}
	if err := core.ValidateEventAssignmentIndex(ctx, db, versions["event_assignment_index"] > 0); err != nil {
		return nil, validatedSchemaInventoryError(ctx, err)
	}
	assignmentExpiryIndexed := versions["event_assignment_expiry_index"] > 0
	if assignmentExpiryIndexed && versions["event_assignment_index"] == 0 {
		return nil, invalid()
	}
	if err := core.ValidateEventAssignmentExpiryIndex(ctx, db, assignmentExpiryIndexed); err != nil {
		return nil, validatedSchemaInventoryError(ctx, err)
	}
	if err := core.ValidateEventMessageSendIndex(ctx, db, versions["event_message_send_index"] > 0); err != nil {
		return nil, validatedSchemaInventoryError(ctx, err)
	}
	if err := core.ValidateEventReviewObservedIndex(ctx, db, versions["event_review_observed_index"] > 0); err != nil {
		return nil, validatedSchemaInventoryError(ctx, err)
	}
	workerDisplayOrderStamped := versions["worker_display_order"] > 0
	if version < 6 && workerDisplayOrderStamped {
		return nil, invalid()
	}
	// Core installs this reserved index after the base migration. Refuse
	// namespace collisions in older snapshots before restoring them too.
	// Current Presentation requires the index even before Core stamps adoption.
	if err := core.ValidateWorkerDisplayOrderIndex(ctx, db, workerDisplayOrderStamped || versions["project_presentation"] >= 3); err != nil {
		return nil, schemaInventoryError(ctx)
	}
	var hasInboxCreationCutover bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key=?)`,
		inbox.WorkerCreationCutoverKey).Scan(&hasInboxCreationCutover); err != nil {
		return nil, inboxSchemaInventoryError(ctx, err, versions["inbox"])
	}
	if hasInboxCreationCutover != (versions["inbox"] >= inbox.WorkerCreationSchemaVersion) {
		return nil, invalid()
	}
	// Current snapshots must satisfy the current physical Inbox contract
	// before inspection, restoration or activation can accept them.
	if versions["inbox"] == inbox.WorkerCreationSchemaVersion {
		if err := inbox.ValidateCurrentPhysicalSchema(ctx, db); err != nil {
			return nil, inboxSchemaInventoryError(ctx, err, versions["inbox"])
		}
	}
	// The retained physical stamp, not a caller's semantic validation
	// version, determines whether creation's namespace must still be free.
	if versions["inbox"] < inbox.WorkerCreationSchemaVersion {
		if err := inbox.ValidateWorkerCreationPredecessor(ctx, db); err != nil {
			return nil, schemaInventoryError(ctx)
		}
	}
	if versions["project_handles"] > 0 {
		if valid, err := core.ProjectHandleTableValid(ctx, db); err != nil || !valid {
			return nil, schemaInventoryError(ctx)
		}
		if err := validateProjectHandleRows(ctx, db, versions["public_site"] > 0); err != nil {
			return nil, err
		}
	} else {
		var available bool
		if err := db.QueryRowContext(ctx, `SELECT NOT EXISTS(
			SELECT 1 FROM sqlite_schema
			WHERE name='project_handles' COLLATE NOCASE AND type IN ('table','index','view')
		)`).Scan(&available); err != nil || !available {
			return nil, schemaInventoryError(ctx)
		}
		if valid, err := core.StoredProjectHandlePredecessorValid(ctx, db); err != nil || !valid {
			return nil, schemaInventoryError(ctx)
		}
		if versions["public_site"] > 0 {
			if valid, err := core.ProjectPublicationIDsAvailable(ctx, db); err != nil || !valid {
				return nil, schemaInventoryError(ctx)
			}
		}
	}
	var connectorDefinitions []string
	if version >= 4 {
		connectorDefinitions = core.ConnectorCredentialSchemaSQL()
		if version == 4 {
			connectorDefinitions = core.ConnectorCredentialV4SchemaSQL()
		}
		const name = "connector_credentials"
		if valid, err := core.ConnectorCredentialTableValid(ctx, db, version); err != nil || !valid {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, invalid()
		}
		var invalidBindings bool
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM connector_credentials b JOIN credentials c ON c.id=b.credential_id WHERE c.is_admin<>0)
			OR EXISTS(SELECT 1 FROM connector_credentials GROUP BY credential_id HAVING count(*)>?)`, core.MaxConnectorProjects).Scan(&invalidBindings); err != nil || invalidBindings {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, invalid()
		}
		// This table has just been checked against the exact versioned DDL.
		delete(actual, name)
	}
	// A later migration must be able to create its tables without a name
	// collision. Tables are inventoried above; indexes and views share the
	// SQLite namespace but were not part of that inventory.
	for name, spec := range tables {
		if (spec.domain != "project_map" && spec.domain != "coordination_import") ||
			versions[spec.domain] >= spec.since {
			continue
		}
		var occupied bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE name=? COLLATE NOCASE AND type IN ('table','index','view'))`, name).Scan(&occupied); err != nil || occupied {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, invalid()
		}
	}
	// v3 rebuilds the v1/v2 tables below, dropping their indexes. A
	// reserved name must be free after that rebuild, including the
	// editorial index name which v8 replaces. Otherwise that migration
	// could silently drop an unrelated index on a surviving table.
	mapVersion := versions["project_map"]
	if err := projectmap.ValidateSectionCatalog(ctx, db, mapVersion); err != nil {
		return nil, schemaInventoryError(ctx)
	}
	if mapVersion < 3 {
		var occupied bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE type IN ('table','index','view') AND (
				(name COLLATE NOCASE IN ('project_map_entries_order','project_map_entries_kind_order')
					AND NOT (?1 > 0 AND type='index' AND tbl_name='project_map_entries'))
				OR (name='project_map_entries_editorial_order' COLLATE NOCASE
					AND NOT (type='index' AND (
						(?1 > 0 AND tbl_name IN ('project_map_entries','project_map_entry_history','job_workstreams','job_workstream_history'))
						OR (?1 = 2 AND tbl_name='project_map_import_items')
					)))
			))`, mapVersion).Scan(&occupied); err != nil || occupied {
			return nil, schemaInventoryError(ctx)
		}
	}
	if mapVersion >= 2 {
		// Column and index PRAGMAs expose neither inline nor table CHECK
		// constraints. The stable v2 source, item and history definitions
		// allow later imports to update source and item revisions and append history.
		// Ordinary non-unique lookup indexes are inventoried separately.
		type tableDefinition struct{ name, ddl string }
		tables := []tableDefinition{
			{"project_map_import_sources", projectmap.ImportSourceTableSchemaSQL()},
			{"project_map_import_items", projectmap.ImportItemTableSchemaSQL()},
			{"project_map_import_history", projectmap.ImportHistoryTableSchemaSQL()},
		}
		if mapVersion >= 12 {
			// Current startup and backup share the source-proof and identity
			// write-index checks below; here require only the exact table definitions.
			tables = append(tables,
				tableDefinition{"project_map_import_source_proofs", projectmap.ImportSourceProofSchemaSQL()},
				tableDefinition{"project_map_import_identities", projectmap.ImportIdentitySchemaSQL()},
			)
		}
		for _, table := range tables {
			var ddl sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
				FROM sqlite_schema WHERE type='table' AND name=? AND tbl_name=?`, table.name, table.name).Scan(&ddl); err != nil ||
				!ddl.Valid || !projectmap.SchemaDefinitionsMatch(ddl.String, table.ddl) {
				return nil, schemaInventoryError(ctx)
			}
		}
		// Import revisions append history as well as updating the scoped
		// source and item keys. Extra uniqueness can block a later revision
		// even when all retained rows are consistent.
		var canonical, extra bool
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM pragma_index_list('project_map_import_sources') i
				WHERE i."unique"=1 AND i.origin='pk' AND i.partial=0
				AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=2
				AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND seqno=0 AND name='project_id' AND cid>=0 AND coll='BINARY' COLLATE NOCASE)
				AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND seqno=1 AND name='source_key' AND cid>=0 AND coll='BINARY' COLLATE NOCASE)),
			EXISTS(SELECT 1 FROM pragma_index_list('project_map_import_sources') i WHERE i."unique"=1 AND i.origin!='pk')
			OR EXISTS(SELECT 1 FROM pragma_index_list('project_map_import_items') i WHERE i."unique"=1 AND i.origin!='pk')
			OR EXISTS(SELECT 1 FROM pragma_index_list('project_map_import_history') i WHERE i."unique"=1 AND i.origin!='pk')`).Scan(&canonical, &extra); err != nil || !canonical || extra {
			return nil, schemaInventoryError(ctx)
		}
	}
	if err := projectmap.ValidateImportLatestOccurrenceCatalog(ctx, db, mapVersion); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}
	if mapVersion >= 12 {
		if err := projectmap.ValidateCurrentImportWriteIndexes(ctx, db); err != nil {
			return nil, schemaInventoryError(ctx)
		}
		statements := []string{projectmap.ImportLatestOccurrenceSchemaSQL(), projectmap.ImportLatestOccurrenceSourceRevisionIndexSchemaSQL()}
		if err := validateDomainPhysicalSchema(ctx, db, statements, "project_map_import_latest_occurrences"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if mapVersion >= 4 && mapVersion < 12 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{projectmap.ImportIdentitySchemaSQL()}, "project_map_import_identities"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	// Reserve derived index names across the entire schema, not just on
	// the canonical owner tables. Older snapshots of a compatible schema
	// version can lack indexes added after their writer.
	var hasEntryRevisionIndex, hasLatestApprovalIndex, hasSourceRevisionIndex, hasFirstCaptureSourceRevisionIndex, hasInitialCaptureSourceRevisionIndex bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_approval_entry_revision' COLLATE NOCASE),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_latest_approval_source_revision' COLLATE NOCASE),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_approval_source_revision' COLLATE NOCASE),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_first_capture_source_revision' COLLATE NOCASE),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_initial_capture_source_revision' COLLATE NOCASE)`).
		Scan(&hasEntryRevisionIndex, &hasLatestApprovalIndex, &hasSourceRevisionIndex, &hasFirstCaptureSourceRevisionIndex, &hasInitialCaptureSourceRevisionIndex); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}
	if (hasEntryRevisionIndex || hasLatestApprovalIndex || hasSourceRevisionIndex) && versions["project_map"] < 9 {
		return nil, invalid()
	}
	if hasFirstCaptureSourceRevisionIndex && versions["project_map"] < 10 {
		return nil, invalid()
	}
	if hasInitialCaptureSourceRevisionIndex && versions["project_map"] < 11 {
		return nil, invalid()
	}
	// Older v11 backups may omit the derived live-mapping lookup. If
	// present, require the canonical owner, exact name, and layout.
	var itemRevisionName, itemRevisionKind, itemRevisionOwner string
	var itemRevisionDDL sql.NullString
	err = db.QueryRowContext(ctx, `SELECT name,type,tbl_name,
		CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		FROM sqlite_schema WHERE name='project_map_import_item_source_revision' COLLATE NOCASE`).
		Scan(&itemRevisionName, &itemRevisionKind, &itemRevisionOwner, &itemRevisionDDL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}
	if err == nil && (versions["project_map"] < 11 || itemRevisionName != "project_map_import_item_source_revision" ||
		itemRevisionKind != "index" || itemRevisionOwner != "project_map_import_items" || !itemRevisionDDL.Valid ||
		!projectmap.SchemaDefinitionsMatch(itemRevisionDDL.String, projectmap.ImportItemSourceRevisionIndexSchemaSQL())) {
		return nil, invalid()
	}

	if versions["project_map"] >= 5 {
		statements := []string{projectmap.ImportApprovalSchemaSQL()}
		if hasLatestApprovalIndex {
			statements = append(statements, projectmap.ImportLatestApprovalSourceRevisionIndexSchemaSQL())
		}
		if err := validateProjectMapImportPhysicalSchema(ctx, db, mapVersion, statements, "project_map_import_approvals"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	var membershipIndexName, membershipIndexKind, membershipIndexOwner string
	var membershipIndexDDL sql.NullString
	var membershipIndexCount int64
	err = db.QueryRowContext(ctx, `SELECT name,type,tbl_name,
 CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END,COUNT(*) OVER ()
 FROM sqlite_schema WHERE name='project_map_import_membership_source_revision' COLLATE NOCASE`).
		Scan(&membershipIndexName, &membershipIndexKind, &membershipIndexOwner, &membershipIndexDDL, &membershipIndexCount)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}
	hasMembershipIndex := err == nil
	if hasMembershipIndex && (versions["project_map"] < 11 || membershipIndexCount != 1 ||
		membershipIndexName != "project_map_import_membership_source_revision" || membershipIndexKind != "index" ||
		membershipIndexOwner != "project_map_import_membership" || !membershipIndexDDL.Valid ||
		!projectmap.SchemaDefinitionsMatch(membershipIndexDDL.String, projectmap.ImportMembershipSourceRevisionIndexSchemaSQL())) {
		return nil, invalid()
	}
	if versions["project_map"] >= 6 {
		statements := []string{projectmap.ImportMembershipSchemaSQL()}
		if hasMembershipIndex {
			statements = append(statements, projectmap.ImportMembershipSourceRevisionIndexSchemaSQL())
		}
		if err := validateProjectMapImportPhysicalSchema(ctx, db, mapVersion, statements, "project_map_import_membership"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 7 {
		statements := []string{projectmap.ImportApprovalHistorySchemaSQL()}
		// Earlier v9 writers did not install this derived index. If present,
		// the versioned inventory requires its exact name, owner and DDL.
		if hasEntryRevisionIndex {
			statements = append(statements, projectmap.ImportApprovalEntryRevisionIndexSchemaSQL())
		}
		// Older v9 snapshots may omit the derived source-revision index.
		// If present, require the canonical definition and owner.
		if hasSourceRevisionIndex {
			statements = append(statements, projectmap.ImportApprovalRevisionIndexSchemaSQL())
		}
		if err := validateProjectMapImportPhysicalSchema(ctx, db, mapVersion, statements, "project_map_import_approval_history"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if mapVersion >= 9 && mapVersion < 12 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{projectmap.ImportSourceProofSchemaSQL()}, "project_map_import_source_proofs"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 10 {
		statements := []string{projectmap.ImportFirstCaptureSchemaSQL()}
		// Earlier v10 writers did not install this derived index. When it
		// exists, its exact owner and definition are required.
		if hasFirstCaptureSourceRevisionIndex {
			statements = append(statements, projectmap.ImportFirstCaptureSourceRevisionIndexSchemaSQL())
		}
		if err := validateProjectMapImportPhysicalSchema(ctx, db, mapVersion, statements, "project_map_import_first_captures"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 11 {
		statements := []string{projectmap.ImportInitialCaptureSchemaSQL()}
		if hasInitialCaptureSourceRevisionIndex {
			statements = append(statements, projectmap.ImportInitialCaptureSourceRevisionIndexSchemaSQL())
		}
		if err := validateProjectMapImportPhysicalSchema(ctx, db, mapVersion, statements, "project_map_import_initial_captures"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["coordination_import"] == 2 {
		if err = validateCoordinationMessagesPhysicalSchema(ctx, db); err != nil {
			return nil, err
		}
	}
	if err = validateJobsOwnedSchema(ctx, db, versions); err != nil {
		return nil, err
	}
	if err = validateTriggers(ctx, db, versions["reviews"], versions["review_comparison"], versions["review_route_policy"], versions["review_adoption_obligations"], versions["inbox"], versions["project_presentation"], versions[reviews.QueueWindowCacheDomain], connectorDefinitions, versions[jobs.AssignmentProvenanceDomain], versions["review_applicability"], versions["review_evidence"]); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, err
	}
	if err = validateRetentionMetadata(ctx, db, versions["reviews"]); err != nil {
		return nil, err
	}
	delivery, err := historyInventoryHasDeliverySelection(ctx, db, versions["reviews"])
	if err != nil {
		return nil, err
	}
	if err = validateHistoryViewsForLayout(ctx, db, versions["reviews"], delivery); err != nil {
		return nil, err
	}
	hasRetentionIndexes := versions["review_retention_indexes"] > 0
	if hasRetentionIndexes && versions["reviews"] < 4 {
		return nil, invalid()
	}
	// The current history and the optional retention indexes are installed
	// in separate transactions. If the index stamp is absent, their names
	// must still be available for the later installation.
	if !hasRetentionIndexes && versions["reviews"] >= reviews.ReviewSizeCompletionSchemaVersion {
		if err = validateDomainPhysicalSchemaPresence(ctx, db, false, reviews.SnapshotReferenceIndexSchemaSQL()); err != nil {
			return nil, err
		}
	}
	if versions["reviews"] >= 4 {
		if err = validateHistoryPhysicalSchemaForLayout(ctx, db, versions["reviews"], actual["review_hosted_discovery_state"], hasRetentionIndexes, delivery); err != nil {
			return nil, err
		}
	}
	// The witness is part of reviews v16, not an optional independently
	// stamped projection. Earlier images cannot contain any of its objects.
	if versions["reviews"] >= reviews.ReviewSizeCompletionSchemaVersion {
		err = validateDomainPhysicalSchema(ctx, db, reviews.ReviewSizeCompletionSchemaSQL(), "review_size_completions")
	} else {
		err = reviews.ReviewSizeCompletionLayout(ctx, db, false)
	}
	if err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}
	// Topology belongs only to reviews v17. The owning layout recognizes
	// reserved names globally, even on unrelated tables in older images.
	requiresTopology := versions["reviews"] >= reviews.ReviewTopologySchemaVersion
	err = reviews.ReviewTopologyLayout(ctx, db, requiresTopology)
	if err == nil && requiresTopology {
		err = validateDomainPhysicalSchema(ctx, db, reviews.ReviewTopologySchemaSQL(), "review_topology_claims")
	}
	if err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}
	for _, object := range []struct {
		installed bool
		name      string
		schema    []string
	}{
		{versions["review_evidence"] >= 5, "review_activity_evidence", []string{reviewexec.ActivityEvidenceTableSQL}},
		{versions["review_evidence"] >= 6, "review_cli_evidence_recovery", reviewexec.CLIEvidenceRecoverySchemaSQL()},
		{versions["review_hosted_submission_evidence"] > 0, "review_hosted_submission_evidence", []string{reviewexec.HostedSubmissionEvidenceTableSQL}},
	} {
		if err = validateDomainPhysicalSchemaPresence(ctx, db, object.installed, object.schema, object.name); err != nil {
			return nil, schemaInventoryError(ctx)
		}
	}
	definitions := reviewexec.RoundSchemaSQL()[len(reviewexec.RoundSchemaV5SQL()):]
	if err := validateDomainPhysicalSchemaPresence(ctx, db, versions["review_rounds"] >= 6, definitions, "review_round_external_credits", "review_round_external_members"); err != nil {
		return nil, err
	}
	if err = validateExternalHostedEvidenceIndexes(ctx, db, versions["review_evidence"]); err != nil {
		return nil, err
	}
	if versions["review_comparison"] > 0 {
		if err = validateComparisonPhysicalSchema(ctx, db); err != nil {
			return nil, err
		}
	}
	if versions["review_applicability"] > 0 {
		if versions["review_comparison"] == 0 || versions["review_evidence"] == 0 || versions["review_adjudication"] == 0 {
			return nil, invalid()
		}
		definitions := reviewexec.ApplicabilitySchemaSQL()
		objects := map[string]physicalSchemaObject{
			"review_applicability":        {"table", historyDefinitionSQL(definitions[0])},
			"review_applicability_target": {"index", historyDefinitionSQL(definitions[1])},
		}
		if err = validatePhysicalSchemaObjects(ctx, db, objects, []string{"review_applicability"}); err != nil {
			return nil, err
		}
	}
	if versions["review_queue_priority"] > 0 {
		if versions["review_execution"] == 0 {
			return nil, invalid()
		}
		if err := validateDomainPhysicalSchema(ctx, db, []string{reviews.QueuePrioritySchema}, "review_queue_priority"); err != nil {
			return nil, err
		}
	}
	if version := versions["review_scheduling"]; version > 0 {
		if versions["review_selection"] == 0 || versions["review_execution"] == 0 {
			return nil, invalid()
		}
		definitions := reviewexec.SchedulingSchemaSQL()
		if version >= 2 {
			definitions = reviewexec.SchedulingSchemaV2SQL()
		}
		if err := validateRetainedReviewLayout(ctx, db, definitions, "review_scheduling", "review_pull_scheduling", "review_automatic_selections"); err != nil {
			return nil, err
		}
	} else {
		// These names belong to the optional scheduling migration even
		// before it runs. Restore must not accept a foreign occupant.
		var occupied bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE lower(name) IN (
			'review_scheduling','review_pull_scheduling','review_automatic_selections',
			'review_automatic_selections_settled','review_automatic_selections_pull'))`).Scan(&occupied); err != nil || occupied {
			return nil, schemaInventoryError(ctx)
		}
	}
	if versions["review_intent_rebindings"] == 0 {
		// Startup installs these exact schema objects for authentic predecessors.
		var occupied bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE lower(name) IN (
			'review_intent_rebindings','review_intent_root'))`).Scan(&occupied); err != nil || occupied {
			return nil, schemaInventoryError(ctx)
		}
	}
	for _, item := range []struct {
		domain      string
		definitions []string
	}{
		{"review_source_retries", reviewexec.SourceRetrySchemaStatements(versions["review_source_retries"])},
		{"review_intent_rebindings", reviewexec.IntentRebindingSchemaStatements()[1:]},
		{"review_selection_decision_history", reviewexec.DecisionHistorySchemaStatements()},
		{"review_hosted_continuations", reviewexec.HostedContinuationSchemaStatements()},
	} {
		if versions[item.domain] == 0 {
			continue
		}
		if versions["review_execution"] < 10 || item.domain == "review_hosted_continuations" && versions["review_scheduling"] == 0 {
			return nil, invalid()
		}
		if err := validateRetainedReviewLayout(ctx, db, item.definitions, item.domain); err != nil {
			return nil, err
		}
	}
	{
		var kind, owner string
		var definition sql.NullString
		err := db.QueryRowContext(ctx, `SELECT type,tbl_name,CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema WHERE name='review_observed_event_owner' COLLATE NOCASE`).Scan(&kind, &owner, &definition)
		required := versions[reviewexec.ReviewObservedEventIndexDomain] > 0
		if required {
			if err != nil || kind != "index" || owner != "events" || !definition.Valid || historyDefinitionSQL(definition.String) != historyDefinitionSQL(reviewexec.ReviewObservedEventIndexSQL) {
				return nil, schemaInventoryError(ctx)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, schemaInventoryError(ctx)
		}
	}
	if versions["review_route_policy"] > 0 {
		if err = validateRoutePolicyPhysicalSchema(ctx, db, versions["review_route_policy"]); err != nil {
			return nil, err
		}
	}
	if err := core.ValidateProjectGrantsDefinition(ctx, db, versions["project_management"] > 0); err != nil {
		return nil, schemaInventoryError(ctx)
	}
	if versions["worker_retirements"] > 0 {
		if valid, err := core.WorkerRetirementTableValid(ctx, db); err != nil || !valid {
			return nil, schemaInventoryError(ctx)
		}
	} else {
		// Match startup: the unstamped retirement domain must not have any
		// case-insensitive namespace occupant, including a foreign index.
		var occupied bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE lower(name)='worker_retirements')`).Scan(&occupied); err != nil || occupied {
			return nil, schemaInventoryError(ctx)
		}
	}
	if versions["project_presentation"] >= 3 {
		if versions["worker_retirements"] < 1 {
			return nil, invalid()
		}
		if err := presentation.ValidateActiveWorkerDisplaySchema(ctx, db); err != nil {
			return nil, validatedSchemaInventoryError(ctx, err)
		}
	} else if err := presentation.ValidateActiveWorkerDisplayPredecessor(ctx, db); err != nil {
		return nil, schemaInventoryError(ctx)
	}
	if versions["review_execution_indexes"] < 4 {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name='review_operations_draft_probe'`).Scan(&count); err != nil || count != 0 {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, invalid()
		}
	}
	if versions["review_execution_indexes"] >= 4 {
		var definition string
		const canonical = `CREATE INDEX review_operations_draft_probe ON review_operations(id) WHERE state='queued' AND channel='cli' AND reason='cli_draft_wait'`
		if err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='index' AND name='review_operations_draft_probe' AND tbl_name='review_operations'`).Scan(&definition); err != nil || historyDefinitionSQL(definition) != canonical {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, invalid()
		}
	}
	if versions["review_execution_indexes"] >= 3 && versions["review_execution"] < 9 {
		return nil, invalid()
	}
	if versions["review_execution"] >= 9 {
		// Schema nine owns durable wait identity and paired retry state even
		// when the bundle has no wait rows to exercise these constraints.
		const definition = `CREATE TABLE review_operation_waits(operation_id TEXT PRIMARY KEY REFERENCES review_operations(id),baseline_attempt_id TEXT REFERENCES review_execution_attempts(id),retry_not_before TEXT NOT NULL DEFAULT '',paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN(0,1)),CHECK((baseline_attempt_id IS NULL AND retry_not_before='') OR (baseline_attempt_id IS NOT NULL AND retry_not_before<>'')))`
		objects := map[string]physicalSchemaObject{"review_operation_waits": {"table", historyDefinitionSQL(definition)}}
		names := []string{"review_operation_waits"}
		if versions["review_execution_indexes"] >= 3 {
			objects["review_waits_live_retry"] = physicalSchemaObject{"index", historyDefinitionSQL(`CREATE INDEX review_waits_live_retry ON review_operation_waits(rtrim(retry_not_before,'Z') DESC,operation_id,baseline_attempt_id) WHERE retry_not_before<>''`)}
			transitionDefinition := `CREATE TABLE review_execution_transitions(attempt_id TEXT NOT NULL REFERENCES review_execution_attempts(id),revision INTEGER NOT NULL,state TEXT NOT NULL,reason TEXT NOT NULL,external_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(attempt_id,revision))`
			if versions["review_source_refusals"] >= 1 {
				// SQLite ADD COLUMN inserts this column before the table-level primary key.
				transitionDefinition = `CREATE TABLE review_execution_transitions(attempt_id TEXT NOT NULL REFERENCES review_execution_attempts(id),revision INTEGER NOT NULL,state TEXT NOT NULL,reason TEXT NOT NULL,external_id TEXT NOT NULL,created_at TEXT NOT NULL, source_refusal_json TEXT NOT NULL DEFAULT 'null' CHECK(length(CAST(source_refusal_json AS BLOB))<=512),PRIMARY KEY(attempt_id,revision))`
			}
			objects["review_execution_transitions"] = physicalSchemaObject{"table", historyDefinitionSQL(transitionDefinition)}
			objects["review_transitions_exhaustion_time"] = physicalSchemaObject{"index", historyDefinitionSQL(`CREATE INDEX review_transitions_exhaustion_time ON review_execution_transitions(rtrim(created_at,'Z') DESC,attempt_id,revision) WHERE state='held' AND reason='allowance_exhausted'`)}
			objects["review_transitions_exhaustion_attempt"] = physicalSchemaObject{"index", historyDefinitionSQL(`CREATE INDEX review_transitions_exhaustion_attempt ON review_execution_transitions(attempt_id,rtrim(created_at,'Z')) WHERE state='held' AND reason='allowance_exhausted'`)}
			names = append(names, "review_execution_transitions")
		}
		if err = validatePhysicalSchemaObjects(ctx, db, objects, names); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	for name := range actual {
		if _, ok := tables[name]; !ok {
			return nil, invalid()
		}
	}
	projectionVersion := versions[reviews.ActiveQueueProjectionDomain]
	if projectionVersion > 0 && versions["reviews"] < 14 {
		return nil, invalid()
	}
	if err := reviews.ValidateActiveQueueProjectionLayout(ctx, db, projectionVersion > 0); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, invalid()
	}

	hasExternalHostedIdentity := versions[reviews.ExternalHostedIdentityDomain] > 0
	if hasExternalHostedIdentity && versions["reviews"] < 11 {
		return nil, invalid()
	}
	if err := reviews.ValidateExternalHostedIdentityLayout(ctx, db, hasExternalHostedIdentity); err != nil {
		return nil, schemaInventoryError(ctx)
	}

	if versions[managedRetentionDomain] > 0 && versions["managed_backups"] == 0 {
		return nil, invalid()
	}
	if err := validateDomainPhysicalSchemaPresence(ctx, db, versions[managedRetentionDomain] > 0,
		[]string{managedRetentionSchemaSQL}, "managed_backup_retention_scopes"); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return nil, contextErr
		}
		return nil, err
	}

	hasManagedUnusable := versions[managedUnusableDomain] > 0
	if hasManagedUnusable && versions["managed_backups"] == 0 {
		return nil, invalid()
	}
	if err := validateDomainPhysicalSchemaMode(ctx, db, hasManagedUnusable,
		[]string{managedUnusableSchemaSQL}, false, managedUnusableInventoryReadError, "managed_backup_unusable"); err != nil {
		return nil, err
	}

	for _, domain := range []struct {
		version     string
		definitions []string
		tables      []string
	}{
		{reviews.ActivityIndexDomain, reviews.ActivityIndexSchemaSQL(), []string{"review_activity_current", "review_activity_undated"}},
		{reviews.RunOrderBasisDomain, reviews.RunOrderBasisSchemaSQL(), []string{"review_run_order_bases", "review_run_order_transitions", "review_worker_run_front", "review_worker_run_totals", "review_delivery_child_candidates"}},
		{reviews.CurrentNonworkerFrontDomain, reviews.CurrentNonworkerFrontSchemaSQL(), []string{"review_nonworker_front_pulls", "review_nonworker_run_front"}},
		{"review_hosted_request_times", reviews.HostedRequestTimeSchemaSQL(), []string{"review_hosted_request_times"}},
		{"review_notifications", reviews.NotificationSchemaSQL(), []string{"review_pr_followers"}},
		{opvars.Domain, opvars.SchemaSQL(), []string{"operator_variable_history"}},
		{tracking.Domain, tracking.SchemaSQL(), tracking.TableNames()},
	} {
		installed := versions[domain.version] > 0
		// Startup can install these domains even from a supported older
		// reviews snapshot. Their reserved names must be free if unstamped.
		addedAtStartup := domain.version == opvars.Domain || domain.version == tracking.Domain
		if installed || addedAtStartup || versions["reviews"] >= reviews.ReviewSizeCompletionSchemaVersion {
			if err := validateDomainPhysicalSchemaPresence(ctx, db, installed, domain.definitions, domain.tables...); err != nil {
				if contextErr := checkContext(ctx); contextErr != nil {
					return nil, contextErr
				}
				return nil, err
			}
		}
	}

	for name, spec := range tables {
		expected := spec.domain == "" || versions[spec.domain] >= spec.since
		if name == "review_hosted_discovery_state" && versions["reviews"] == 10 {
			expected = actual[name]
		}
		if spec.domain == "reviews" && versions["reviews"] >= 4 {
			switch name {
			case "review_pulls", "review_runs", "review_findings", "review_attempts", "review_retired_pulls":
				expected = false
			}
		}
		if actual[name] != expected {
			return nil, invalid()
		}
		if !expected {
			continue
		}
		columns := spec.columns
		if name == "inbox_messages" && versions["inbox"] >= 2 {
			columns += " origin_kind"
			if versions["inbox"] >= 4 {
				columns += " outbox_state"
			}
		}
		if name == "grants" && versions["project_management"] > 0 {
			columns += " can_manage"
		}
		if name == "review_current_totals" && versions["reviews"] >= 9 {
			columns += " hosted_run_count cli_run_count subagent_run_count manual_run_count"
		}
		if name == "review_attempt_versions" && versions["reviews"] >= 8 {
			columns += " reason"
		}
		if name == "review_active_queue_snapshots" && projectionVersion >= 2 {
			columns += " snapshot_revision"
		}

		if name == "review_finding_versions" && versions["reviews"] >= 13 {
			columns += " operational_proof_json"
		}
		if name == "review_finding_versions" && versions["reviews"] >= 14 {
			columns = "project_id run_id run_version_revision pull_number position source_finding_id text_revision disposition decision_reason actor decided_at fix_sha proof_note resolved_at route_json operational_proof_json"
		}
		if name == "review_pull_versions" && delivery {
			columns += " delivery_selected"
		}

		if name == "review_pull_versions" && versions["reviews"] >= 7 {
			columns += " metadata_json"
		}
		if name == "review_round_controls" && versions["review_rounds"] >= 2 {
			columns += " initial_dry initially_tapered origin_source origin_key origin_sha256"
		}
		if name == "review_round_controls" && versions["review_rounds"] >= 3 {
			columns += " maximum_unbounded"
		}
		receiptPK := map[string]int{}
		if name == "receipts" {
			keys := []string{"principal_id", "project_id", "operation", "target", "key"}
			if version >= 2 {
				// Activation retains these versions' receipt table. Use the
				// startup contract for comparison and uniqueness semantics.
				if err := core.ValidateRetainedReceiptSchema(ctx, db, version); err != nil {
					return nil, schemaInventoryError(ctx)
				}
				columns = "instance_id " + columns
				keys = append([]string{"instance_id"}, keys...)
			}
			if version >= 3 {
				columns += " created_at"
			}
			for i, key := range keys {
				receiptPK[key] = i + 1
			}
		}
		if name == "review_operations" {
			if versions[spec.domain] >= 2 {
				columns += " capability_fingerprint"
			}
			if versions[spec.domain] >= 3 {
				columns += " policy_revision"
			}
			if versions[spec.domain] >= 7 {
				columns += " allow_out_of_order"
			}
			if versions[spec.domain] >= 8 {
				columns += " override_file_limit"
			}
		}
		if name == "review_runs" && versions[spec.domain] >= 2 {
			columns += " snapshot_revision"
		}
		if name == "review_findings" && versions[spec.domain] >= 3 {
			columns += " route_json"
		}
		if name == "review_source_refreshes" {
			if versions[spec.domain] >= 2 {
				columns += " include_ci ci_observation_json"
			}
			if versions[spec.domain] >= 3 {
				columns += " include_readiness review_state_json"
			}
		}
		if name == "review_execution_reservations" && versions[spec.domain] >= 11 {
			columns += " execution_ended_at"
		}
		if name == "review_execution_transitions" && versions["review_source_refusals"] > 0 {
			columns += " source_refusal_json"
		}
		if name == "review_source_retries" && versions["review_source_retries"] >= 2 {
			columns += " timing_state"
		}
		if name == "review_scheduling" && versions["review_scheduling"] >= 2 {
			columns += " automatic_cli"
		}
		if name == "review_operations" && versions["review_intent_rebindings"] > 0 {
			columns += " intent_predecessor_id"
		}
		columnRows, e := db.QueryContext(ctx, `PRAGMA table_xinfo("`+name+`")`)
		if e != nil {
			return nil, tableInventoryReadError(ctx, name, e)
		}
		present := map[string]bool{}
		for columnRows.Next() {
			var cid, notnull, pk, hidden int
			var col, kind string
			var defaultValue any
			if columnRows.Scan(&cid, &col, &kind, &notnull, &defaultValue, &pk, &hidden) != nil || hidden != 0 {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "grants" {
				// The shared canonical DDL check above permits equivalent
				// case on unquoted SQLite grant identifiers.
				col = strings.ToLower(col)
				if col == "can_manage" && (!strings.EqualFold(kind, "INTEGER") || notnull != 1 || defaultValue != "0" || pk != 0) {
					columnRows.Close()
					return nil, invalid()
				}
			}
			if name == "receipts" {
				if version >= 2 {
					// The shared retained-DDL check has already verified the
					// allowed receipt identifiers and their comparison rules.
					col = strings.ToLower(col)
				}
				var expectedDefault any
				if col == "created_at" && version >= 3 {
					expectedDefault = "''"
				}
				if kind != "TEXT" || notnull != 1 || defaultValue != expectedDefault || pk != receiptPK[col] {
					columnRows.Close()
					return nil, invalid()
				}
			}
			if name == "restore_history" && !recoveryHistoryColumn(col, kind, notnull, pk, hidden, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if (name == "worker_primary_jobs" || name == "worker_primary_job_history" || name == "worker_pause_state" || name == "worker_pause_history") && !workerStateColumn(name, col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if (name == "notes" || name == "note_revisions") && !noteColumn(name, col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if spec.domain == "project_map" && !projectMapColumn(name, col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if spec.domain == "project_presentation" && !presentationColumn(name, col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if spec.domain == "public_site" && !publicSiteColumn(name, col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if (name == "job_updates" || name == "job_checklists" || name == "job_checklist_history") && !jobProgressColumn(name, col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "review_operations" && (col == "allow_out_of_order" || col == "override_file_limit") && !reviewOrderColumn(kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "review_execution_reservations" && notnull != 1 {
				columnRows.Close()
				return nil, invalid()
			}
			present[col] = true
		}
		e = columnRows.Err()
		columnRows.Close()
		if e != nil {
			return nil, tableInventoryReadError(ctx, name, e)
		}
		required := strings.Fields(columns)
		if len(present) != len(required) {
			return nil, invalid()
		}
		for _, col := range required {
			if !present[col] {
				return nil, invalid()
			}
		}
		if err = validateForeignKeys(ctx, db, name); err != nil {
			return nil, err
		}
		if name == "project_publications" {
			if err = validatePublicSiteIdentity(ctx, db); err != nil {
				return nil, err
			}
		}
		if name == "job_updates" {
			if err = validateJobUpdateIdentity(ctx, db); err != nil {
				return nil, err
			}
		}
		if name == "review_execution_attempts" && versions[spec.domain] >= 9 {
			if err = validateAttemptIndexSchema(ctx, db); err != nil {
				return nil, err
			}
		}
		if name == "review_execution_reservations" && versions[spec.domain] >= 10 {
			if err = validateReservationScopeSchema(ctx, db, versions[spec.domain]); err != nil {
				return nil, err
			}
		}
		if name == "review_operations" && versions[spec.domain] >= 7 {
			if err = validateReviewOrderPhysicalSchema(ctx, db, versions[spec.domain]); err != nil {
				if contextErr := checkContext(ctx); contextErr != nil {
					return nil, contextErr
				}
				return nil, err
			}
		}
	}
	if version >= 2 {
		var empty int
		err = db.QueryRowContext(ctx, `SELECT 1 FROM receipts WHERE instance_id='' LIMIT 1`).Scan(&empty)
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, schemaInventoryError(ctx)
		}
	}
	if versions["project_presentation"] >= 3 {
		if err = presentation.ValidateActiveWorkerDisplayRows(ctx, db); err != nil {
			return nil, validatedSchemaInventoryError(ctx, err)
		}
	}
	if err := inbox.ValidateNativeWorkerHandlingBoundary(ctx, db, versions["inbox"]); err != nil {
		return nil, inboxSchemaInventoryError(ctx, err, versions["inbox"])
	}
	if err := inbox.ValidateWorkerCreationBoundary(ctx, db, versions["inbox"]); err != nil {
		return nil, inboxSchemaInventoryError(ctx, err, versions["inbox"])
	}
	status, err := readRecoveryStatus(ctx, db)
	if err != nil || status.State == "inactive" && !allowInactive {
		return nil, invalid()
	}
	return versions, nil
}

// Integrated v10 admitted the frontier early. Both validation paths must
// enforce the same content contract after inventory has proved its layout.
func validateIntegratedV10HostedFrontiers(ctx context.Context, tx *sql.Tx, version int) error {
	if version != 10 {
		return nil
	}
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_hosted_discovery_state')`).Scan(&present); err != nil {
		return classifySchemaInventoryRead(ctx, err)
	}
	if present {
		if err := reviews.ValidateExternalHostedFrontiers(ctx, tx); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	return nil
}

// ValidateSource is a read-only preflight for operator commands before core.Open.
// Unlike immutable snapshots, a live source must read its current WAL.
func ValidateSource(ctx context.Context, dataDir string) error {
	if checkContext(ctx) != nil {
		return unavailable()
	}
	if strings.TrimSpace(dataDir) == "" || privateDirectory(dataDir, false) != nil {
		return invalid()
	}
	if err := CheckDataDirectory(dataDir); err != nil {
		return err
	}
	db, err := openDatabase(ctx, filepath.Join(dataDir, "firecontroller.sqlite"), false)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return unavailable()
	}
	defer tx.Rollback()
	versions, err := validateSchema(ctx, tx, false)
	if err != nil {
		return err
	}
	if err := validateExternalHostedIdentityContent(ctx, tx, versions[reviews.ExternalHostedIdentityDomain]); err != nil {
		return err
	}
	if err = validateIntegratedV10HostedFrontiers(ctx, tx, versions["reviews"]); err != nil {
		return err
	}
	if err = validateReviewOperationalProofSnapshot(ctx, tx, versions["reviews"]); err != nil {
		return err
	}
	var identity, key string
	if tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='instance_id'`).Scan(&identity) != nil || !instanceID.MatchString(identity) || tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='signing_key'`).Scan(&key) != nil || !digest.MatchString(key) {
		return invalid()
	}
	return nil
}

func validateExternalHostedIdentityContent(ctx context.Context, db reviews.HistoryQuery, version int) error {
	if version > 0 {
		if err := reviews.ValidateExternalHostedIdentitySnapshot(ctx, db); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	return nil
}

// The operational proof column and its semantics were first installed in
// reviews v13. Older canonical snapshots must not be queried for this column.
func validateReviewOperationalProofSnapshot(ctx context.Context, db reviews.HistoryQuery, version int) error {
	if version < 13 {
		return nil
	}
	if err := reviews.ValidateOperationalProofHistory(ctx, db); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return contextErr
		}
		// The validator uses the stored-review error for invalid proof
		// bodies, but preserves SQL read errors as storage failures.
		var stored *core.Error
		if errors.As(err, &stored) && stored.Code == "storage_unavailable" {
			return invalid()
		}
		return unavailable()
	}
	if version >= reviews.ReviewSizeCompletionSchemaVersion {
		// Reconcile each retained run revision with its own finding revisions.
		// The child version key bounds the lookup; observe at most one excess
		// finding beyond the supported 100 per run.
		var exact bool
		err := db.QueryRowContext(ctx, `SELECT NOT EXISTS (
			SELECT 1 FROM review_run_versions r
			WHERE typeof(r.fixed)<>'integer' OR r.fixed IS NOT (
				SELECT CASE WHEN count(*)>100 THEN -1 ELSE COALESCE(sum(is_fixed),0) END
				FROM (SELECT (f.fix_sha<>'' OR f.operational_proof_json<>'null') AS is_fixed
					FROM review_finding_versions f WHERE f.project_id=r.project_id
					AND f.run_id=r.id AND f.run_version_revision=r.version_revision LIMIT 101)
			))`).Scan(&exact)
		if err != nil || !exact {
			return schemaInventoryError(ctx)
		}
	}
	return nil
}

func validateSnapshot(ctx context.Context, dataDir string, m Manifest) error {
	return validateSnapshotContent(ctx, dataDir, m, false)
}

// allowInactive is solely for Restore's post-transaction validation after its
// own exact inactive-marker/new-identity/revocation verification.
func validateSnapshotContent(ctx context.Context, dataDir string, m Manifest, allowInactive bool) (resultErr error) {
	diagnostics := beginValidationDiagnostics(ctx)
	defer func() { diagnostics.finish(resultErr) }()
	db, err := openSnapshot(ctx, filepath.Join(dataDir, "firecontroller.sqlite"))
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return unavailable()
	}
	defer tx.Rollback()
	diagnostics.next(validationSchema)
	versions, err := validateSchema(ctx, tx, allowInactive)
	if err != nil {
		return err
	}
	diagnostics.next(validationAdministration)
	// Published source bundles must leave room to archive their active source.
	// Live preflight/status/startup keep accepting a valid bounded history.
	if !allowInactive && versions["recovery_history"] != 0 {
		status, err := readRecoveryStatus(ctx, tx)
		var count int
		if err != nil || tx.QueryRowContext(ctx, `SELECT count(*) FROM restore_history`).Scan(&count) != nil || status.State == "coordination_active" && count >= maxRecoveryGenerations {
			return invalid()
		}
	}
	if err := validateAdministrationContent(ctx, tx, versions); err != nil {
		return err
	}
	if versions["coordination_import"] > 0 {
		if err := coordimport.ValidateSnapshot(ctx, tx); err != nil {
			return coordinationImportInventoryError(ctx, err)
		}
	}
	var identity, key string
	var sequence int64
	if tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='instance_id'`).Scan(&identity) != nil || identity != m.SourceInstanceID || !instanceID.MatchString(identity) || tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='signing_key'`).Scan(&key) != nil || !digest.MatchString(key) || tx.QueryRowContext(ctx, `SELECT coalesce(max(sequence),0) FROM events`).Scan(&sequence) != nil || sequence != m.EventSequence {
		return invalid()
	}
	diagnostics.next(validationIntegrity)
	integrity, err := tx.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return invalid()
	}
	n := 0
	for integrity.Next() {
		var result string
		if integrity.Scan(&result) != nil || result != "ok" {
			integrity.Close()
			return invalid()
		}
		n++
	}
	err = integrity.Err()
	integrity.Close()
	if err != nil || n != 1 {
		return invalid()
	}
	diagnostics.next(validationForeignKeys)
	foreign, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return invalid()
	}
	bad := foreign.Next()
	err = foreign.Err()
	foreign.Close()
	if bad || err != nil {
		return invalid()
	}
	diagnostics.next(validationReviewHistory)
	if err := validateIntegratedV10HostedFrontiers(ctx, tx, versions["reviews"]); err != nil {
		return err
	}
	for _, check := range []struct {
		since    int
		validate func(context.Context, reviews.HistoryQuery) error
	}{
		{4, reviews.ValidateHistoryReferences},
		{5, reviews.ValidateCurrentSummaries},
		{6, reviews.ValidateCurrentRunOrder},
		{7, func(ctx context.Context, q reviews.HistoryQuery) error {
			if versions["reviews"] >= 15 {
				return reviews.ValidatePullMetadataHistory(ctx, q)
			}
			return reviews.ValidateLegacyPullMetadataHistory(ctx, q)
		}},
		{8, reviews.ValidateAttemptReasonsHistory},
		{11, reviews.ValidateExternalHostedFrontiers},
		// The first history check above already proved the retained floors
		// and the authoritative membership intervals used by this check.
		{reviews.ReviewSizeCompletionSchemaVersion, reviews.ValidateReviewSizeCompletion},
		{reviews.ReviewTopologySchemaVersion, reviews.ValidateReviewTopologyHistory},
	} {
		if versions["reviews"] < check.since {
			continue
		}
		if err = check.validate(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if err := validateExternalHostedIdentityContent(ctx, tx, versions[reviews.ExternalHostedIdentityDomain]); err != nil {
		return err
	}
	if err = validateReviewOperationalProofSnapshot(ctx, tx, versions["reviews"]); err != nil {
		return err
	}
	if versions[reviews.ActiveQueueProjectionDomain] > 0 {
		if err = reviews.ValidateActiveQueueProjectionImage(ctx, tx, false); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}

	if versions[reviews.ActivityIndexDomain] > 0 {
		if versions["reviews"] < 14 {
			return invalid()
		}
		if err = reviews.ValidateActivityIndex(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions[reviews.RunOrderBasisDomain] > 0 {
		// The v16 predecessor already writes independent run ordering.
		// Topology installation does not authorize or change that witness.
		if versions["reviews"] < 16 {
			return invalid()
		}
		if err = reviews.ValidateRunOrderBasis(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions[reviews.CurrentNonworkerFrontDomain] > 0 {
		if versions[reviews.RunOrderBasisDomain] < 1 {
			return invalid()
		}
		if err = reviews.ValidateCurrentNonworkerFront(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_hosted_request_times"] > 0 {
		if err = validateHostedRequestTimes(ctx, tx, versions["reviews"] >= reviews.ReviewSizeCompletionSchemaVersion); err != nil {
			return err
		}
	}
	if versions[reviews.QueueWindowCacheDomain] > 0 && versions["reviews"] < 4 {
		return invalid()
	}
	// Startup rejects an orphan epoch even with no cache stamp. Inspection
	// and restore must use the same rule and still allow both to be absent.
	if err = reviews.ValidateQueueWindowCacheEpoch(ctx, tx); err != nil {
		return schemaInventoryError(ctx)
	}
	if versions["review_notifications"] > 0 {
		if err = reviews.ValidateNotificationPreferences(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}

	diagnostics.next(validationProjectsJobs)
	if err = validateJobsOwnedRows(ctx, tx, versions); err != nil {
		return err
	}
	if versions["jobs"] >= 6 {
		if err = jobs.ValidateNotesSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["inbox"] > 0 {
		if err := inbox.ValidateSnapshot(ctx, tx, versions["inbox"]); err != nil {
			if checkContext(ctx) != nil || errors.Is(err, inbox.ErrSnapshotReadUnavailable) {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["project_map"] > 0 {
		if err = projectmap.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions[opvars.Domain] > 0 {
		if err = opvars.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil || errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) || inbox.IsSnapshotReadUnavailable(err) {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions[tracking.Domain] > 0 {
		if err = tracking.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil || errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) || inbox.IsSnapshotReadUnavailable(err) {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["project_presentation"] > 0 {
		if err = presentation.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["public_site"] > 0 {
		if err = publicsite.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationExecutionControls)
	if versions["review_execution"] >= 4 {
		if err := reviewexec.ValidateAllowanceSnapshot(ctx, tx, versions["review_execution"]); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_execution"] >= 9 {
		if err := reviewexec.ValidateOperationWaitsSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationReviewOrder)
	if versions["review_execution"] >= 7 {
		if err := validateReviewOrderRows(ctx, tx, versions["review_execution"]); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationArtifactReferences)
	refs := map[string]Artifact{}
	for _, a := range m.Artifacts {
		refs[a.Path] = a
		// Negative allowance artifacts precede SQL retention and survive without
		// a worktree. Inventory all of them, not only SQL-referenced records.
		if strings.HasPrefix(a.Path, "cli-exhaustion-captures/") {
			if err := validateCLIExhaustionArtifact(ctx, dataDir, a); err != nil {
				return err
			}
		}
	}
	if versions["review_evidence"] > 0 {
		if err = validateEvidenceReferences(ctx, tx, refs); err != nil {
			return err
		}
		if versions["review_evidence"] >= 6 {
			if err = validateCLIEvidenceRecoveryReferences(ctx, tx); err != nil {
				return err
			}
		}
	}
	if versions["review_evidence"] >= 3 {
		if err = validateObservationReferences(ctx, tx, refs); err != nil {
			return err
		}
	}
	diagnostics.next(validationComparisonProofs)
	if versions["review_comparison"] > 0 {
		if err = reviewexec.ValidateComparisonProofs(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationAdoptionObligations)
	if versions["review_adoption_obligations"] > 0 {
		if err = adoptionholds.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationFronts)
	if versions["review_fronts"] > 0 {
		if err = reviewexec.ValidateFrontSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_source_refusals"] > 0 {
		if versions["review_execution"] == 0 {
			return invalid()
		}
		if err = reviewexec.ValidateSourceRefusalsSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_applicability"] > 0 {
		if err := reviewexec.ValidateReviewApplicability(ctx, tx); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	if versions["review_evidence"] >= 5 {
		if err := reviewexec.ValidateActivityEvidenceSnapshot(ctx, tx); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	if versions["review_hosted_submission_evidence"] > 0 {
		if err := reviewexec.ValidateHostedSubmissionEvidenceSnapshot(ctx, tx); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	// Even a database without this optional ledger must not claim a
	// retry in its existing execution history.
	if versions["review_execution"] > 0 || versions["review_source_retries"] > 0 {
		if err := reviewexec.ValidateSourceRetriesSnapshot(ctx, tx); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	for _, item := range []struct {
		domain   string
		validate func(context.Context, *sql.Tx) error
	}{
		{"review_selection_decision_history", reviewexec.ValidateDecisionHistorySnapshot},
		{"review_hosted_continuations", reviewexec.ValidateHostedContinuationsSnapshot},
		{"review_scheduling", reviewexec.ValidateSchedulingSnapshot},
		{"review_queue_priority", reviews.ValidateQueuePrioritySnapshot},
	} {
		if versions[item.domain] > 0 {
			if err := item.validate(ctx, tx); err != nil {
				return schemaInventoryError(ctx)
			}
		}
	}
	if versions["review_intent_rebindings"] > 0 {
		if err := reviewexec.ValidateIntentRebindingSnapshot(ctx, tx); err != nil {
			return schemaInventoryError(ctx)
		}
	}
	diagnostics.next(validationSelection)
	if versions["review_selection"] > 0 {
		if err = reviewexec.ValidateSelectionSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationRounds)
	if versions["review_round_adoption"] > 0 && versions["review_rounds"] < 2 {
		return invalid()
	}
	if versions["review_rounds"] > 0 {
		if err = reviewexec.ValidateRoundSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationRoutePolicy)
	if versions["review_route_policy"] > 0 {
		if err = reviewexec.ValidateRoutePolicyFacts(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	return checkContext(ctx)
}
func reference(refs map[string]Artifact, attempt, captureID, hash string, size int64, hosted bool) bool {
	if !attemptID.MatchString(attempt) || !digest.MatchString(hash) || captureID != "review_capture_"+hash[:32] || size <= 0 {
		return false
	}
	path := "review-captures/" + attempt + ".json"
	limit := maxCLICaptureBytes
	if hosted {
		path = "hosted-review-captures/" + attempt + "-hosted-" + hash + ".json"
		limit = maxHostedCaptureBytes
	}
	a, ok := refs[path]
	return ok && size <= limit && a.SHA256 == hash && a.Bytes == size
}
func validateEvidenceReferences(ctx context.Context, db sqlReader, refs map[string]Artifact) error {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,CASE WHEN length(CAST(body_json AS BLOB))<=2105344 THEN body_json ELSE NULL END,fingerprint FROM review_execution_evidence`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxArtifacts {
			return invalid()
		}
		if checkContext(ctx) != nil {
			return unavailable()
		}
		var id, project, attempt, operation, fingerprint string
		var body sql.NullString
		if rows.Scan(&id, &project, &attempt, &operation, &body, &fingerprint) != nil || !body.Valid {
			return invalid()
		}
		var evidence reviewexec.ReviewEvidence
		if strictjson.Decode([]byte(body.String), &evidence) != nil {
			return invalid()
		}
		encoded, e := json.Marshal(evidence)
		if e != nil || string(encoded) != body.String || evidence.ID != id || evidence.ProjectID != project || evidence.AttemptID != attempt || evidence.OperationID != operation {
			return invalid()
		}
		capture := evidence.Capture
		if reviewexec.ValidateRetainedReviewCapture(capture) != nil {
			return invalid()
		}
		owned, e := json.Marshal(capture)
		if e != nil {
			return invalid()
		}
		hash := sha256.Sum256(owned)
		if !digest.MatchString(fingerprint) || hex.EncodeToString(hash[:]) != fingerprint || !reference(refs, attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes, capture.Hosted != nil) {
			return invalid()
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// Current evidence has already been checked by validateEvidenceReferences.
// The recovery descriptor and archive must agree in both directions.
func validateCLIEvidenceRecoveryReferences(ctx context.Context, db sqlReader) error {
	rows, err := db.QueryContext(ctx, `SELECT
 CASE WHEN typeof(a.original_fingerprint)='text' AND length(a.original_fingerprint)=64 THEN a.original_fingerprint END,
 CASE WHEN typeof(a.recovered_at)='text' AND length(a.recovered_at)<=64 THEN a.recovered_at END,
 CASE WHEN typeof(a.original_body_json)='text' AND octet_length(a.original_body_json)<=2105344 THEN a.original_body_json END,
 CASE WHEN typeof(e.body_json)='text' AND octet_length(e.body_json)<=2105344 THEN e.body_json END,
 e.id IS NOT NULL AND a.recovered_fingerprint IS e.fingerprint
    AND a.original_fingerprint IS NOT e.fingerprint
    AND a.original_fingerprint IS json_extract(e.body_json,'$.recovery.prior_fingerprint')
    AND a.recovered_at IS json_extract(e.body_json,'$.recovery.recovered_at')
    AND json_extract(e.body_json,'$.recovery.reason') IS 'cli_capture_reparsed'
    AND json_type(e.body_json,'$.capture.hosted') IS NULL
 FROM review_cli_evidence_recovery a
 LEFT JOIN review_execution_evidence e ON e.id=a.evidence_id AND e.project_id=a.project_id`)
	if err != nil {
		return schemaInventoryError(ctx)
	}
	defer rows.Close()
	for rows.Next() {
		var original, at string
		var archived, currentBody sql.NullString
		var matches bool
		var current reviewexec.ReviewEvidence
		if rows.Scan(&original, &at, &archived, &currentBody, &matches) != nil || !matches || !digest.MatchString(original) ||
			!archived.Valid || !currentBody.Valid || json.Unmarshal([]byte(currentBody.String), &current) != nil ||
			reviewexec.ValidateCLIProjectionArchive(archived.String, original, current) != nil {
			return schemaInventoryError(ctx)
		}
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil || t.IsZero() {
			return schemaInventoryError(ctx)
		}
	}
	if rows.Err() != nil {
		return schemaInventoryError(ctx)
	}
	if err := rows.Close(); err != nil {
		return schemaInventoryError(ctx)
	}
	var inconsistent bool
	if err = db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM review_execution_evidence e
 LEFT JOIN review_cli_evidence_recovery a ON a.evidence_id=e.id AND a.project_id=e.project_id
 WHERE json_type(e.body_json,'$.recovery') IS 'object' AND a.evidence_id IS NULL)`).Scan(&inconsistent); err != nil || inconsistent {
		return schemaInventoryError(ctx)
	}
	return nil
}

func validateObservationReferences(ctx context.Context, db sqlReader, refs map[string]Artifact) error {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,position,capture_sha256,capture_bytes,CASE WHEN length(CAST(body_json AS BLOB))<=24576 THEN body_json ELSE NULL END FROM review_hosted_observations`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxArtifacts {
			return invalid()
		}
		if checkContext(ctx) != nil {
			return unavailable()
		}
		var id, project, attempt, operation, hash string
		var position, size int64
		var body sql.NullString
		if rows.Scan(&id, &project, &attempt, &operation, &position, &hash, &size, &body) != nil || !body.Valid {
			return invalid()
		}
		var observation reviewexec.HostedObservation
		if strictjson.Decode([]byte(body.String), &observation) != nil {
			return invalid()
		}
		encoded, e := json.Marshal(observation)
		if e != nil || string(encoded) != body.String || observation.ID != id || observation.ProjectID != project || observation.AttemptID != attempt || observation.OperationID != operation || observation.Position != position || position < 1 || position > 200 || observation.Input.CaptureSHA256 != hash || observation.Input.CaptureBytes != size || !reference(refs, attempt, observation.Input.CaptureID, hash, size, true) {
			return invalid()
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// Historical reviews and native derived domains own exact triggers.
// Exact text and table binding are required; inspection never executes custom
// trigger programs, and restore must reject them before rotating credentials.
func validateTriggers(ctx context.Context, db sqlReader, reviewVersion, comparisonVersion, routePolicyVersion, adoptionVersion, inboxVersion, presentationVersion, queueWindowVersion int, connectorDefinitions []string, assignmentVersion, applicabilityVersion, evidenceVersion int) error {
	expected := map[string]string{}
	expectedTables := map[string]string{}
	if reviewVersion >= 2 && reviewVersion <= 3 {
		expected["review_runs_snapshot_revision_insert"] = "CREATE TRIGGER review_runs_snapshot_revision_insert BEFORE INSERT ON review_runs WHEN NEW.snapshot_revision IS NOT (SELECT revision FROM review_snapshots WHERE project_id=NEW.project_id AND snapshot_id=NEW.snapshot_id) BEGIN SELECT RAISE(ABORT,'invalid review snapshot revision'); END"
		expected["review_runs_snapshot_revision_update"] = "CREATE TRIGGER review_runs_snapshot_revision_update BEFORE UPDATE OF project_id,snapshot_id,snapshot_revision ON review_runs WHEN NEW.snapshot_revision IS NOT (SELECT revision FROM review_snapshots WHERE project_id=NEW.project_id AND snapshot_id=NEW.snapshot_id) BEGIN SELECT RAISE(ABORT,'invalid review snapshot revision'); END"
		for name := range expected {
			expectedTables[name] = "review_runs"
		}
	}
	connectorTriggers := make(map[string]string, len(connectorDefinitions))
	for _, statement := range connectorDefinitions {
		fields := strings.Fields(statement)
		if len(fields) >= 4 && fields[1] == "TRIGGER" {
			connectorTriggers[fields[2]] = statement
		}
	}
	nativeDefinitions := append([]string(nil), connectorDefinitions...)
	if assignmentVersion == 1 {
		nativeDefinitions = append(nativeDefinitions, jobs.AssignmentProvenanceSchemaSQL()...)
	}
	if comparisonVersion > 0 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.ComparisonSchemaSQL()...)
	}
	if routePolicyVersion == 1 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.RoutePolicyV1SchemaSQL()...)
	} else if routePolicyVersion > 1 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.RoutePolicySchemaSQL()...)
	}
	if adoptionVersion == 1 {
		nativeDefinitions = append(nativeDefinitions, adoptionholds.SchemaV1SQL()...)
	} else if adoptionVersion > 1 {
		nativeDefinitions = append(nativeDefinitions, adoptionholds.SchemaSQL()...)
	}
	if presentationVersion >= 3 {
		nativeDefinitions = append(nativeDefinitions, presentation.ActiveWorkerDisplaySchemaSQL()...)
	}
	if queueWindowVersion > 0 {
		nativeDefinitions = append(nativeDefinitions, reviews.QueueWindowCacheSchemaSQL()...)
	}
	if applicabilityVersion > 0 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.ApplicabilitySchemaSQL()...)
	}
	if evidenceVersion >= 6 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.CLIEvidenceRecoverySchemaSQL()...)
	}
	for _, statement := range nativeDefinitions {
		fields := strings.Fields(statement)
		if len(fields) < 4 || fields[1] != "TRIGGER" {
			continue
		}
		expected[fields[2]] = historyDefinitionSQL(statement)
		for i, field := range fields {
			if field == "ON" && i+1 < len(fields) {
				expectedTables[fields[2]] = fields[i+1]
				break
			}
		}
	}
	if inboxVersion >= 4 {
		for name, definition := range inbox.OutboxProjectionTriggerSQL() {
			expected[name] = historyDefinitionSQL(definition)
			expectedTables[name] = "inbox_recipient_state"
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(name AS BLOB))<=128 THEN name ELSE NULL END,tbl_name,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='trigger' LIMIT `+strconv.Itoa(len(expected)+1))
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var name, table string
		var definition sql.NullString
		if rows.Scan(&name, &table, &definition) != nil || !definition.Valid {
			return invalid()
		}
		want, known := expected[name]
		if !known || table != expectedTables[name] {
			return invalid()
		}
		if connector, exact := connectorTriggers[name]; exact {
			if definition.String != connector {
				return invalid()
			}
		} else if want != historyDefinitionSQL(definition.String) {
			return invalid()
		}
		count++
	}
	if rows.Err() != nil || count != len(expected) {
		return invalid()
	}
	return nil
}

// Foreign keys are invariant across supported versions of each existing table;
// domain versions above select which tables must exist. Keep this compact list
// aligned with their owning core/jobs/inbox/reviews/reviewexec declarations.
// Grouped columns and every SQLite-exposed update/delete/match action matter:
// checking only existing rows cannot detect a cascade during identity rotation.
type foreignKey struct{ table, from, to, update, delete, match string }

func canonicalFK(table, from, to, onDelete string) foreignKey {
	return foreignKey{table, from, to, "NO ACTION", onDelete, "NONE"}
}

var canonicalForeignKeys = map[string][]foreignKey{
	"review_queue_priority":             {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_scheduling":                 {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_pull_scheduling":            {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_automatic_selections":       {canonicalFK("review_selections", "selection_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_intent_rebindings":          {canonicalFK("review_operations", "successor_operation_id", "id", "NO ACTION"), canonicalFK("review_operations", "predecessor_operation_id", "id", "NO ACTION"), canonicalFK("review_operations", "root_operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_selection_decision_history": {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_continuations":       {canonicalFK("review_execution_attempts", "root_attempt", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_operations", "root_operation", "id", "NO ACTION"), canonicalFK("review_selections", "child_selection", "id", "NO ACTION"), canonicalFK("review_operations", "child_operation", "id", "NO ACTION")},
	"review_source_retries":             {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_hosted_submission_evidence": {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_round_external_credits":     {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_external_members":     {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_external_credits", "batch_id", "batch_id", "NO ACTION")},
	"review_applicability":              {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION")},
	"review_cli_evidence_recovery":      {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION")},
	"review_activity_evidence":          {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_external_hosted_identities": {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"job_summaries":                     {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_summary_history":               {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_progress":                      {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_progress_history":              {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_blockers":                      {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE"), canonicalFK("jobs", "project_id,blocker_job_id", "project_id,id", "CASCADE")},
	"job_assignment_provenance": {
		canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION"),
		canonicalFK("workers", "project_id,actor_worker_id", "project_id,id", "NO ACTION"),
		canonicalFK("workers", "project_id,previous_worker_id", "project_id,id", "NO ACTION"),
		canonicalFK("workers", "project_id,next_worker_id", "project_id,id", "NO ACTION"),
	},
	"review_active_queue_versions":  {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_active_queue_positions": {canonicalFK("review_active_queue_versions", "project_id,version_id", "project_id,id", "CASCADE")},
	"review_active_queue_snapshots": {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE"), canonicalFK("review_active_queue_versions", "project_id,version_id", "project_id,id", "NO ACTION")},
	"review_active_queue_nodes":     {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_active_queue_nodes", "project_id,left_id", "project_id,id", "NO ACTION"), canonicalFK("review_active_queue_nodes", "project_id,right_id", "project_id,id", "NO ACTION")},
	"review_active_queue_roots":     {canonicalFK("review_active_queue_versions", "project_id,version_id", "project_id,id", "CASCADE"), canonicalFK("review_active_queue_nodes", "project_id,root_id", "project_id,id", "NO ACTION")},
	"review_active_queue_node_gc":   {canonicalFK("review_active_queue_nodes", "project_id,node_id", "project_id,id", "NO ACTION")},

	"review_run_order_bases":           {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_run_order_transitions":     {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_worker_run_front":          {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_worker_run_totals":         {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_delivery_child_candidates": {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_nonworker_front_pulls":     {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_nonworker_run_front":       {canonicalFK("review_nonworker_front_pulls", "project_id,pull_number", "project_id,pull_number", "CASCADE")},
	"review_activity_current":          {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_size_completions":          {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_topology_claims":           {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_activity_undated":          {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_hosted_request_times":      {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_pr_followers":              {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},

	"review_front_frames":                 {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION")},
	"review_operation_waits":              {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "baseline_attempt_id", "id", "NO ACTION")},
	"review_selections":                   {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_policy_config", "project_id,policy_revision", "project_id,revision", "NO ACTION")},
	"review_hosted_discovery_state":       {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_pull_versions":                {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_run_versions":                 {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_finding_versions":             {canonicalFK("review_run_versions", "project_id,run_id,run_version_revision,pull_number", "project_id,id,version_revision,pull_number", "NO ACTION")},
	"review_attempt_versions":             {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_retired_versions":             {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_pull_memberships":             {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_pull_versions", "project_id,number,version_revision", "project_id,number,version_revision", "NO ACTION")},
	"review_run_memberships":              {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_run_versions", "project_id,id,version_revision,pull_number", "project_id,id,version_revision,pull_number", "NO ACTION")},
	"review_attempt_memberships":          {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_attempt_versions", "project_id,source,source_attempt_id,version_revision,pull_number", "project_id,source,source_attempt_id,version_revision,pull_number", "NO ACTION")},
	"review_retired_memberships":          {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_retired_versions", "project_id,number,version_revision", "project_id,number,version_revision", "NO ACTION")},
	"review_current_pulls":                {canonicalFK("review_pull_memberships", "project_id,number,start_revision,position", "project_id,number,start_revision,position", "NO ACTION")},
	"review_current_runs":                 {canonicalFK("review_run_memberships", "project_id,id,start_revision,pull_number,run_order", "project_id,id,start_revision,pull_number,run_order", "NO ACTION")},
	"review_current_attempts":             {canonicalFK("review_attempt_memberships", "project_id,source,source_attempt_id,start_revision,pull_number,position", "project_id,source,source_attempt_id,start_revision,pull_number,position", "NO ACTION")},
	"review_current_retired":              {canonicalFK("review_retired_memberships", "project_id,number,start_revision,position", "project_id,number,start_revision,position", "NO ACTION")},
	"review_current_totals":               {canonicalFK("review_current_pulls", "project_id,pull_number", "project_id,number", "CASCADE")},
	"review_current_attempt_order":        {canonicalFK("review_current_attempts", "project_id,source,source_attempt_id", "project_id,source,source_attempt_id", "CASCADE")},
	"review_current_run_order":            {canonicalFK("review_current_runs", "project_id,id", "project_id,id", "CASCADE")},
	"tracking_milestones":                 {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"tracking_milestone_history":          {canonicalFK("tracking_milestones", "project_id,milestone_key", "project_id,key", "CASCADE")},
	"tracking_items":                      {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("tracking_milestones", "project_id,milestone_key", "project_id,key", "NO ACTION"), canonicalFK("tracking_items", "project_id,parent_key", "project_id,key", "NO ACTION")},
	"tracking_item_history":               {canonicalFK("tracking_items", "project_id,item_key", "project_id,key", "CASCADE")},
	"tracking_item_links":                 {canonicalFK("tracking_items", "project_id,item_key", "project_id,key", "CASCADE")},
	"project_publications":                {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"public_project_snapshots":            {canonicalFK("project_publications", "project_id", "project_id", "CASCADE")},
	"project_presentations":               {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"project_presentation_history":        {canonicalFK("project_presentations", "project_id", "project_id", "CASCADE")},
	"active_worker_display":               {canonicalFK("workers", "project_id,id", "project_id,id", "CASCADE")},
	"project_map_entries":                 {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"project_map_entry_history":           {canonicalFK("project_map_entries", "project_id,entry_id", "project_id,id", "CASCADE")},
	"project_map_import_sources":          {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"project_map_import_history":          {canonicalFK("project_map_import_sources", "project_id,source_key", "project_id,source_key", "CASCADE")},
	"project_map_import_identities":       {canonicalFK("project_map_import_sources", "project_id,source_key", "project_id,source_key", "CASCADE"), canonicalFK("project_map_entries", "project_id,entry_id", "project_id,id", "CASCADE")},
	"project_map_import_approvals":        {canonicalFK("project_map_import_identities", "project_id,source_key,item_key", "project_id,source_key,item_key", "CASCADE"), canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION"), canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "NO ACTION")},
	"project_map_import_membership":       {canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE")},
	"project_map_import_items":            {canonicalFK("project_map_import_sources", "project_id,source_key", "project_id,source_key", "CASCADE"), canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION"), canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "NO ACTION")},
	"project_map_import_approval_history": {canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE"), canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION")},
	"project_map_import_source_proofs":    {canonicalFK("project_map_import_history", "project_id,source_key,revision", "project_id,source_key,revision", "CASCADE")},

	"project_map_import_latest_occurrences": {canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE")},

	"project_map_import_initial_captures": {
		canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE"),
		canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION"),
	},
	"project_map_import_first_captures": {
		canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE"),
		canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION"),
	},
	"job_workstreams":        {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE"), canonicalFK("project_map_entries", "project_id,workstream_id", "project_id,id", "NO ACTION")},
	"job_workstream_history": {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE"), canonicalFK("project_map_entries", "project_id,workstream_id", "project_id,id", "NO ACTION")},

	"notes":                      {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"note_revisions":             {canonicalFK("notes", "project_id,note_id", "project_id,id", "CASCADE"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"worker_pause_state":         {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"worker_pause_history":       {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"worker_primary_jobs":        {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"worker_primary_job_history": {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"job_updates":                {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_checklists":             {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_checklist_history":      {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"restore_history":            {},

	"coordination_import_messages": {canonicalFK("inbox_messages", "project_id,message_id", "project_id,id", "NO ACTION"), canonicalFK("inbox_conversations", "project_id,conversation_id", "project_id,id", "NO ACTION"), canonicalFK("coordination_import_batches", "project_id,import_revision", "project_id,revision", "NO ACTION")},
	"coordination_import_state":    {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"coordination_import_records":  {canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION"), canonicalFK("coordination_import_batches", "project_id,import_revision", "project_id,revision", "NO ACTION")},
	"coordination_import_batches":  {canonicalFK("projects", "project_id", "id", "NO ACTION")}, "project_handles": {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"workers":                           {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"worker_retirements":                {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"grants":                            {canonicalFK("credentials", "credential_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"events":                            {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"jobs":                              {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"job_history":                       {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_checkpoints":                   {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"inbox_conversations":               {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("inbox_messages", "project_id,root_message_id", "project_id,id", "NO ACTION")},
	"inbox_messages":                    {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("inbox_conversations", "project_id,conversation_id", "project_id,id", "NO ACTION"), canonicalFK("workers", "project_id,sender_worker_id", "project_id,id", "NO ACTION"), canonicalFK("workers", "project_id,recipient_worker_id", "project_id,id", "NO ACTION"), canonicalFK("inbox_messages", "project_id,reply_to_message_id", "project_id,id", "NO ACTION")},
	"inbox_recipient_state":             {canonicalFK("inbox_messages", "project_id,message_id", "project_id,id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"inbox_worker_creation":             {canonicalFK("inbox_messages", "message_sequence", "sequence", "NO ACTION")},
	"review_snapshots":                  {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_workspace":                  {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "NO ACTION")},
	"review_pulls":                      {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE")},
	"review_runs":                       {canonicalFK("review_pulls", "project_id,snapshot_id,pull_number", "project_id,snapshot_id,number", "CASCADE")},
	"review_findings":                   {canonicalFK("review_runs", "project_id,snapshot_id,pull_number,run_id", "project_id,snapshot_id,pull_number,id", "CASCADE")},
	"review_attempts":                   {canonicalFK("review_pulls", "project_id,snapshot_id,pull_number", "project_id,snapshot_id,number", "CASCADE")},
	"review_retired_pulls":              {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE")},
	"review_policy_config":              {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_execution_config":           {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_operations":                 {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION")},
	"review_execution_attempts":         {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_execution_reservations":     {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_execution_transitions":      {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_cli_preflight":              {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_preflight":           {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_allowance_queries":   {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_execution_evidence":         {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_hosted_observations":        {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_adjudication_state":         {canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_adjudication_changes":       {canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_finding_routes":             {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "source_evidence_id", "id", "NO ACTION")},
	"review_finding_route_revisions":    {canonicalFK("review_finding_routes", "route_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_source_refreshes":           {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION")},
	"review_checkpoint_publications":    {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION")},
	"review_checkpoint_revisions":       {canonicalFK("review_checkpoint_publications", "publication_id", "id", "NO ACTION")},
	"review_checkpoint_intents":         {canonicalFK("review_checkpoint_publications", "publication_id", "id", "NO ACTION")},
	"review_comparison_proofs":          {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_adoption_sources":           {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_adoption_imports":           {canonicalFK("review_adoption_sources", "project_id,namespace", "project_id,namespace", "NO ACTION")},
	"review_adoption_obligations":       {canonicalFK("review_adoption_imports", "project_id,namespace,source_revision", "project_id,namespace,revision", "NO ACTION")},
	"review_adoption_targets":           {canonicalFK("review_adoption_obligations", "obligation_id,project_id", "id,project_id", "NO ACTION")},
	"review_adoption_resolutions":       {canonicalFK("review_adoption_obligations", "obligation_id", "id", "NO ACTION")},
	"review_adoption_retargets":         {canonicalFK("review_adoption_obligations", "obligation_id", "id", "NO ACTION")},
	"review_round_adoptions":            {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,grant_revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_controls":             {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,grant_revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_changes":              {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_round_operation_bindings":   {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,grant_revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_completions":          {canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION"), canonicalFK("review_round_operation_bindings", "operation_id,project_id,pull_number,channel,epoch", "operation_id,project_id,pull_number,channel,epoch", "NO ACTION")},
	"review_route_policy_facts":         {canonicalFK("review_finding_routes", "route_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_route_policy_invalidations": {canonicalFK("projects", "project_id", "id", "NO ACTION")},
}

// A ledger catalog read shares its dedicated schema validation's operational
// error mapping. Successfully read but mismatched shapes are still invalid.
func tableInventoryReadError(ctx context.Context, table string, err error) error {
	if table == "managed_backup_unusable" {
		return managedUnusableInventoryReadError(ctx, err)
	}
	return invalid()
}

func validateForeignKeys(ctx context.Context, db sqlReader, table string) error {
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_list("`+table+`")`)
	if err != nil {
		return tableInventoryReadError(ctx, table, err)
	}
	defer rows.Close()
	type component struct{ parent, from, to, update, delete, match string }
	groups := map[int]map[int]component{}
	count := 0
	for rows.Next() {
		count++
		var id, seq int
		var parent, update, onDelete, match string
		var from, to sql.NullString
		if count > 64 || rows.Scan(&id, &seq, &parent, &from, &to, &update, &onDelete, &match) != nil || id < 0 || seq < 0 || seq >= 6 || !from.Valid || !to.Valid {
			return invalid()
		}
		if groups[id] == nil {
			if len(groups) >= 8 {
				return invalid()
			}
			groups[id] = map[int]component{}
		}
		if _, duplicate := groups[id][seq]; duplicate {
			return invalid()
		}
		if table == "grants" {
			// Match the identical case-insensitive grant DDL contract here
			// too; all other tables keep their canonical spelling checks.
			parent, from.String, to.String = strings.ToLower(parent), strings.ToLower(from.String), strings.ToLower(to.String)
		}
		groups[id][seq] = component{parent, from.String, to.String, update, onDelete, match}
	}
	if err := rows.Err(); err != nil {
		return tableInventoryReadError(ctx, table, err)
	}
	expected := map[foreignKey]int{}
	if table == "review_operations" {
		var present bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:review_intent_rebindings')`).Scan(&present); err != nil {
			return invalid()
		}
		if present {
			expected[canonicalFK("review_operations", "intent_predecessor_id", "id", "NO ACTION")]++
		}
	}
	for _, key := range canonicalForeignKeys[table] {
		expected[key]++
	}
	if table == "review_finding_versions" {
		var split bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_finding_texts')`).Scan(&split); err != nil {
			return invalid()
		}
		if split {
			expected[canonicalFK("review_finding_texts", "project_id,run_id,source_finding_id,text_revision", "project_id,run_id,source_finding_id,text_revision", "NO ACTION")]++
		}
	}

	for _, group := range groups {
		first, ok := group[0]
		if !ok {
			return invalid()
		}
		var from, to []string
		for i := 0; i < len(group); i++ {
			part, ok := group[i]
			if !ok || part.parent != first.parent || part.update != first.update || part.delete != first.delete || part.match != first.match {
				return invalid()
			}
			from = append(from, part.from)
			to = append(to, part.to)
		}
		key := foreignKey{first.parent, strings.Join(from, ","), strings.Join(to, ","), first.update, first.delete, first.match}
		if expected[key] < 1 {
			return invalid()
		}
		expected[key]--
	}
	for _, remaining := range expected {
		if remaining != 0 {
			return invalid()
		}
	}
	return nil
}

func historyDefinitionSQL(definition string) string {
	return strings.TrimSuffix(strings.TrimSpace(definition), ";")
}

func historyInventoryHasDeliverySelection(ctx context.Context, db sqlReader, version int) (bool, error) {
	if version != 11 {
		return version >= 12, nil
	}
	var definition sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE name='review_pull_versions' AND type='table'`).Scan(&definition); err != nil {
		return false, classifySchemaInventoryRead(ctx, err)
	}
	if !definition.Valid {
		return false, invalid()
	}
	switch historyDefinitionSQL(definition.String) {
	case historyDefinitionSQL(reviews.HistorySchemaSQLV10()[0]):
		return false, nil
	case historyDefinitionSQL(reviews.HistorySchemaSQLV12()[0]):
		return true, nil
	default:
		return false, invalid()
	}
}

func validateHistoryViews(ctx context.Context, db sqlReader, reviewVersion int) error {
	return validateHistoryViewsForLayout(ctx, db, reviewVersion, reviewVersion >= 12)
}

func validateHistoryViewsForLayout(ctx context.Context, db sqlReader, reviewVersion int, delivery bool) error {
	expected := map[string]string{}
	if reviewVersion >= 4 {
		expected = reviews.HistoryReadViewSQLV6()
		if reviewVersion >= 7 {
			expected = reviews.HistoryReadViewSQLV7()
		}
		if reviewVersion >= 8 {
			expected = reviews.HistoryReadViewSQLV10()
		}
	}
	if delivery {
		expected = reviews.HistoryReadViewSQLV12()
	}
	if reviewVersion >= 13 {
		expected = reviews.HistoryReadViewSQLV13()
	}
	if reviewVersion >= 14 {
		expected = reviews.HistoryReadViewSQL()
	}

	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(name AS BLOB))<=128 THEN name ELSE NULL END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='view' LIMIT 6`)
	if err != nil {
		return classifySchemaInventoryRead(ctx, err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var definition sql.NullString
		if err := rows.Scan(&name, &definition); err != nil {
			return classifySchemaInventoryRead(ctx, err)
		}
		if !definition.Valid || seen[name] {
			return invalid()
		}
		want, known := expected[name]
		if !known || historyDefinitionSQL(definition.String) != historyDefinitionSQL(want) {
			return invalid()
		}
		seen[name] = true
	}
	if err := rows.Err(); err != nil {
		return classifySchemaInventoryRead(ctx, err)
	}
	if len(seen) != len(expected) {
		return invalid()
	}
	return nil
}

type physicalSchemaObject struct{ kind, definition string }

func validateHistoryPhysicalSchema(ctx context.Context, db sqlReader, version int, hasRetention ...bool) error {
	return validateHistoryPhysicalSchemaForLayout(ctx, db, version, version >= 11, len(hasRetention) > 0 && hasRetention[0], version >= 12)
}

func validateHistoryPhysicalSchemaForLayout(ctx context.Context, db sqlReader, version int, hostedDiscovery, retention, delivery bool) error {
	expected := map[string]physicalSchemaObject{}
	var names []string
	definitions := reviews.HistorySchemaSQLV6()
	if version >= 7 {
		definitions = reviews.HistorySchemaSQLV7()
	}
	if version >= 8 {
		definitions = reviews.HistorySchemaSQLV10()
	}
	if delivery {
		definitions = reviews.HistorySchemaSQLV12()
	}
	if version >= 13 {
		definitions = reviews.HistorySchemaSQLV13()
	}
	if version == 14 {
		definitions = reviews.HistorySchemaSQLV14()
	}
	if version >= 15 {
		definitions = reviews.HistorySchemaSQL()
	}

	expectedTables, expectedObjects := 13, 22
	if version >= 5 {
		if version >= 9 {
			definitions = append(definitions, reviews.CurrentSummarySchemaSQL()...)
		} else {
			definitions = append(definitions, reviews.CurrentSummarySchemaSQLV8()...)
		}
		expectedTables, expectedObjects = 15, 25
	}
	if version >= 6 {
		definitions = append(definitions, reviews.CurrentRunOrderSchemaSQL()...)
		expectedTables, expectedObjects = 16, 27
	}
	if hostedDiscovery {
		definitions = append(definitions, reviews.ExternalHostedSchemaSQL()...)
		expectedTables, expectedObjects = 17, 29
	}

	if version >= 14 {
		expectedTables++
		expectedObjects++
	}
	if retention {
		indexes := reviews.SnapshotReferenceIndexSchemaSQL()
		definitions = append(definitions, indexes...)
		expectedObjects += len(indexes)
	}

	for _, definition := range definitions {
		fields := strings.Fields(definition)
		if len(fields) < 4 || fields[0] != "CREATE" {
			return invalid()
		}
		kind, name := "table", fields[2]
		switch fields[1] {
		case "TABLE":
			names = append(names, name)
		case "INDEX":
			kind = "index"
		case "UNIQUE":
			if len(fields) < 5 || fields[2] != "INDEX" {
				return invalid()
			}
			kind, name = "index", fields[3]
		default:
			return invalid()
		}
		if _, duplicate := expected[name]; duplicate {
			return invalid()
		}
		expected[name] = physicalSchemaObject{kind, historyDefinitionSQL(definition)}
	}
	if len(names) != expectedTables || len(expected) != expectedObjects {
		return invalid()
	}
	return validatePhysicalSchemaObjects(ctx, db, expected, names)
}

// Query only explicitly owned tables, bounding the read to detect one extra
// physical object without trusting the incoming database schema.
func validatePhysicalSchemaObjects(ctx context.Context, db sqlReader, expected map[string]physicalSchemaObject, names []string) error {
	return validateNamedPhysicalSchemaObjects(ctx, db, expected, names, false, nil)
}

func validateNamedPhysicalSchemaObjects(ctx context.Context, db sqlReader, expected map[string]physicalSchemaObject, names []string, allowLookupIndexes bool, readFailure func(context.Context, error) error) error {
	return validateNamedPhysicalSchemaObjectsWithLimit(ctx, db, expected, names, 16384, allowLookupIndexes, readFailure)
}

func validateNamedPhysicalSchemaObjectsWithLimit(ctx context.Context, db sqlReader, expected map[string]physicalSchemaObject, names []string, maxSQLBytes int, allowLookupIndexes bool, readFailure func(context.Context, error) error) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if readFailure == nil {
		readFailure = func(ctx context.Context, _ error) error { return schemaInventoryError(ctx) }
	}
	// Schema mismatch is authoritative only while the inventory read remains live.
	mismatch := func() error {
		if err := checkContext(ctx); err != nil {
			return err
		}
		return invalid()
	}
	if len(expected) == 0 || len(names) == 0 {
		return invalid()
	}
	placeholders := make([]string, len(names))
	args := make([]any, len(names))
	for i, name := range names {
		placeholders[i] = "?"
		args[i] = name
	}
	ownedObjects := `(type='table' OR (type='index' AND sql IS NOT NULL)) AND tbl_name IN (` + strings.Join(placeholders, ",") + `)`
	if allowLookupIndexes {
		// The shared current Project Map check has already excluded
		// write-affecting indexes. Read only the canonical named objects here
		// so unrelated ordinary lookup indexes do not affect admission.
		known := make([]string, 0, len(expected))
		for name := range expected {
			known = append(known, "?")
			args = append(args, name)
		}
		ownedObjects += ` AND name IN (` + strings.Join(known, ",") + `)`
	}
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name ELSE NULL END,CASE WHEN length(CAST(sql AS BLOB))<=`+strconv.Itoa(maxSQLBytes)+` THEN sql ELSE NULL END FROM sqlite_schema WHERE `+ownedObjects+` LIMIT `+strconv.Itoa(len(expected)+1), args...)
	if err != nil {
		return readFailure(ctx, err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind string
		var name, definition sql.NullString
		if err := rows.Scan(&kind, &name, &definition); err != nil {
			return readFailure(ctx, err)
		}
		if !name.Valid || !definition.Valid || seen[name.String] {
			return mismatch()
		}
		want, known := expected[name.String]
		if !known || kind != want.kind || !physicalSchemaDefinitionMatches(name.String, definition.String, want.definition) {
			return mismatch()
		}
		seen[name.String] = true
	}
	if contextErr := checkContext(ctx); contextErr != nil {
		return contextErr
	}
	if err := rows.Err(); err != nil {
		return readFailure(ctx, err)
	}
	if len(seen) != len(expected) {
		return mismatch()
	}
	return nil
}

// The v2 migration introduced both tables. Later Project Map migrations
// through v12 add evidence tables and indexes without rebuilding these two.
func physicalSchemaDefinitionMatches(name, stored, expected string) bool {
	switch name {
	case "project_map_import_identities", "project_map_import_approvals", "project_map_import_membership", "project_map_import_approval_history",
		"project_map_import_initial_captures", "project_map_import_first_captures", "project_map_import_source_proofs", "project_map_approval_source_revision",
		"project_map_approval_entry_revision", "project_map_latest_approval_source_revision", "project_map_first_capture_source_revision",
		"project_map_initial_capture_source_revision", "project_map_import_membership_source_revision", "project_map_import_latest_occurrences", "project_map_import_latest_occurrence_source_revision":
		// These Project Map objects admit equivalent formatting at startup. Keep
		// that rule here without relaxing inventory checks for other objects.
		return projectmap.SchemaDefinitionsMatch(stored, expected)
	default:
		return historyDefinitionSQL(stored) == expected
	}
}

func validateComparisonPhysicalSchema(ctx context.Context, db sqlReader) error {
	return validateDomainPhysicalSchema(ctx, db, reviewexec.ComparisonSchemaSQL(), "review_comparison_proofs")
}

func validateRoutePolicyPhysicalSchema(ctx context.Context, db sqlReader, version int) error {
	definitions := reviewexec.RoutePolicySchemaSQL()
	if version == 1 {
		definitions = reviewexec.RoutePolicyV1SchemaSQL()
	}
	return validateDomainPhysicalSchema(ctx, db, definitions, "review_route_policy_facts", "review_route_policy_invalidations")
}

// Statements are repository-owned canonical SQL, never incoming bundle SQL.
// Triggers have their own exact-definition validator; only physical tables and
// explicit indexes belong to this inventory.
func validateDomainPhysicalSchema(ctx context.Context, db sqlReader, statements []string, names ...string) error {
	return validateDomainPhysicalSchemaPresence(ctx, db, true, statements, names...)
}

func validateProjectMapImportPhysicalSchema(ctx context.Context, db sqlReader, version int, statements []string, name string) error {
	return validateDomainPhysicalSchemaMode(ctx, db, true, statements, version >= 12, nil, name)
}

func validateDomainPhysicalSchemaPresence(ctx context.Context, db sqlReader, installed bool, statements []string, names ...string) error {
	return validateDomainPhysicalSchemaMode(ctx, db, installed, statements, false, nil, names...)
}

func validateDomainPhysicalSchemaMode(ctx context.Context, db sqlReader, installed bool, statements []string, allowLookupIndexes bool, readFailure func(context.Context, error) error, names ...string) error {
	expected := map[string]physicalSchemaObject{}
	var reserved []any
	tables := map[string]bool{}
	for _, name := range names {
		if name == "" || tables[name] {
			return invalid()
		}
		tables[name] = true
	}
	seenTables := map[string]bool{}
	for _, statement := range statements {
		fields := strings.Fields(statement)
		if len(fields) < 4 || fields[0] != "CREATE" {
			return invalid()
		}
		kind, name := "table", fields[2]
		switch fields[1] {
		case "TABLE":
			// The develop declaration writes the opening parenthesis next to the name.
			name, _, _ = strings.Cut(name, "(")
			if !tables[name] || seenTables[name] {
				return invalid()
			}
			seenTables[name] = true
		case "INDEX":
			kind = "index"
		case "UNIQUE":
			if len(fields) < 5 || fields[2] != "INDEX" {
				return invalid()
			}
			kind, name = "index", fields[3]
		case "TRIGGER":
			continue
		default:
			return invalid()
		}
		if _, duplicate := expected[name]; duplicate {
			return invalid()
		}
		expected[name] = physicalSchemaObject{kind, historyDefinitionSQL(statement)}
		if !installed {
			reserved = append(reserved, name)
		}
	}
	if len(seenTables) != len(tables) || len(expected) == 0 {
		return invalid()
	}
	if !installed {
		// SQLite shares table, index and view names even across different
		// owner tables. An unstamped current domain needs this namespace free
		// so ordinary startup can install the canonical objects after restore.
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(reserved)), ",")
		var occupied bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
 WHERE type IN ('table','index','view') AND name COLLATE NOCASE IN (`+placeholders+`))`, reserved...).Scan(&occupied)
		if err != nil && readFailure != nil {
			return readFailure(ctx, err)
		}
		if err != nil || occupied {
			return schemaInventoryError(ctx)
		}
		return nil
	}
	return validateNamedPhysicalSchemaObjects(ctx, db, expected, names, allowLookupIndexes, readFailure)
}

// Only schema four owns these exact JSON identity indexes. Older evidence
// bundles keep their genuine layout and are never upgraded during inspection.
func validateExternalHostedEvidenceIndexes(ctx context.Context, db sqlReader, version int) error {
	expected := map[string]string{}
	if version >= 4 {
		for _, definition := range reviewexec.ExternalHostedEvidenceIndexSQL() {
			fields := strings.Fields(definition)
			if len(fields) < 3 {
				return invalid()
			}
			expected[fields[2]] = historyDefinitionSQL(definition)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT name,CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql ELSE NULL END FROM sqlite_schema WHERE name IN ('review_evidence_hosted_publication','review_evidence_hosted_run') LIMIT 3`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var definition sql.NullString
		if rows.Scan(&name, &definition) != nil || !definition.Valid || seen[name] || expected[name] == "" || expected[name] != historyDefinitionSQL(definition.String) {
			return invalid()
		}
		seen[name] = true
	}
	if rows.Err() != nil || len(seen) != len(expected) {
		return invalid()
	}
	return nil
}

func validateAdministrationContent(ctx context.Context, db sqlReader, versions map[string]int) error {
	if versions["project_management"] > 0 {
		var bad int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM grants WHERE typeof(can_manage)<>'integer' OR can_manage NOT IN (0,1) OR (can_manage=1 AND (can_read<>1 OR can_write<>1))`).Scan(&bad); err != nil || bad != 0 {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["worker_retirements"] > 0 {
		if err := core.ValidateWorkerRetirementsSnapshot(ctx, db); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions[managedRetentionDomain] > 0 {
		var bad int
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_retention_scopes
   WHERE typeof(source_instance_id)<>'text' OR octet_length(source_instance_id) NOT BETWEEN 1 AND 128
      OR typeof(destination)<>'text' OR octet_length(destination) NOT BETWEEN 1 AND 4096 OR length(destination)>2048
      OR typeof(pending)<>'integer' OR pending NOT IN (0,1))`).Scan(&bad)
		if err != nil {
			return unavailable()
		}
		if bad != 0 {
			return invalid()
		}
	}

	if versions[managedUnusableDomain] > 0 {
		return validateManagedUnusableInventory(ctx, db)
	}

	return nil
}

// A failed read is not evidence that a protected keeper is corrupt.
func managedUnusableInventoryReadError(ctx context.Context, _ error) error {
	if stop := checkContext(ctx); stop != nil {
		return stop
	}
	return unavailable()
}

func validateManagedUnusableInventory(ctx context.Context, db sqlReader) error {
	// An exclusion is authorized by the exact immutable ledger identity, not
	// by a matching bundle ID alone. Treat unbound marks as invalid inventory.
	rows, err := db.QueryContext(ctx, `SELECT
 CASE WHEN typeof(u.bundle_id)='text' AND octet_length(u.bundle_id)<=128 THEN u.bundle_id END,
 CASE WHEN typeof(u.source_instance_id)='text' AND octet_length(u.source_instance_id)<=128 THEN u.source_instance_id END,
 CASE WHEN typeof(u.manifest_sha256)='text' AND octet_length(u.manifest_sha256)=64 THEN u.manifest_sha256 END,
 CASE WHEN typeof(u.recorded_at)='text' AND octet_length(u.recorded_at)<=64 THEN u.recorded_at END,
 typeof(u.destination)='text' AND octet_length(u.destination) BETWEEN 1 AND 4096 AND length(u.destination)<=2048,
 typeof(u.reason)='text' AND u.reason COLLATE BINARY IN ('missing','corrupt'),
 EXISTS(SELECT 1 FROM managed_backup_bundles b
  WHERE b.id COLLATE BINARY=u.bundle_id AND b.destination COLLATE BINARY=u.destination
    AND b.source_instance_id COLLATE BINARY=u.source_instance_id
    AND b.manifest_sha256 COLLATE BINARY=u.manifest_sha256 AND b.state COLLATE BINARY='retained')
 FROM managed_backup_unusable u`)
	if err != nil {
		return managedUnusableInventoryReadError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, source, hash, stamp sql.NullString
		var destinationValid, reasonValid, bound bool
		if err := rows.Scan(&id, &source, &hash, &stamp, &destinationValid, &reasonValid, &bound); err != nil {
			return managedUnusableInventoryReadError(ctx, err)
		}
		at, err := time.Parse(time.RFC3339Nano, stamp.String)
		if !id.Valid || !backupID.MatchString(id.String) || !source.Valid || !instanceID.MatchString(source.String) ||
			!hash.Valid || !digest.MatchString(hash.String) || !stamp.Valid || err != nil || at.IsZero() ||
			stamp.String != managedStamp(at) || !destinationValid || !reasonValid || !bound {
			return schemaInventoryError(ctx)
		}
	}
	if err := rows.Err(); err != nil {
		return managedUnusableInventoryReadError(ctx, err)
	}
	return checkContext(ctx)
}

// Validate the exact copied private bytes, without opening a mutable runtime
// store or requiring an extant SQL preflight row or repository workspace.
func validateCLIExhaustionArtifact(ctx context.Context, root string, a Artifact) error {
	attempt, limit, ok := artifactPath(a.Path)
	if !ok || limit != maxCLIExhaustionArtifactBytes || a.Bytes <= 0 || a.Bytes > limit {
		return invalid()
	}
	path := filepath.Join(root, filepath.FromSlash(a.Path))
	before, err := privateFile(path)
	if err != nil || before.Size() != a.Bytes {
		return invalid()
	}
	f, err := os.Open(path)
	if err != nil {
		return unavailable()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return invalid()
	}
	data, err := io.ReadAll(contextReader{ctx, io.LimitReader(f, limit+1)})
	if err != nil {
		return unavailable()
	}
	after, err := privateFile(path)
	if err != nil || !os.SameFile(before, after) || int64(len(data)) != a.Bytes {
		return invalid()
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != a.SHA256 {
		return invalid()
	}
	if _, err := reviewruntime.DecodeCLIExhaustionArtifact(attempt, data); err != nil {
		return invalid()
	}
	return checkContext(ctx)
}

// The v6 rebuild copies all three worker fields without rewriting any
// identity. Prove the copy can satisfy the destination's NOT NULL and
// binary primary key constraints without depending on the predecessor's
// declared nullability. The retained primary key must also use destination
// equality: SQLite validates foreign keys with the parent key's collation.
func validatePredecessorWorkerCopy(ctx context.Context, db sqlReader) error {
	if err := core.ValidatePredecessorWorkerIndexes(ctx, db); err != nil {
		return schemaInventoryError(ctx)
	}
	var valid bool
	err := db.QueryRowContext(ctx, `SELECT
	 NOT EXISTS(SELECT 1 FROM workers WHERE typeof(project_id)<>'text' OR typeof(id)<>'text' OR typeof(name)<>'text')
	 AND NOT EXISTS(SELECT 1 FROM workers GROUP BY project_id COLLATE BINARY,id COLLATE BINARY HAVING count(*)>1)`).Scan(&valid)
	if err != nil || !valid {
		return schemaInventoryError(ctx)
	}
	return nil
}

// Verify reserved names without opening the source for migration. SQLite
// shares the table/index/view namespace case-insensitively; a workers-owned
// canonical index is removed before the v6 migration creates its replacement.
func validateBaseMigrationNamespace(ctx context.Context, db sqlReader, version int) error {
	var available bool
	if version < 6 {
		if err := db.QueryRowContext(ctx, `SELECT NOT EXISTS(
			SELECT 1 FROM sqlite_schema WHERE type IN ('table','index','view') AND (
				name='workers_v6' COLLATE NOCASE OR (
				name='workers_project_name' COLLATE NOCASE AND NOT (
					type='index' AND tbl_name='workers' COLLATE NOCASE AND sql IS ?
				)
			))
		)`, core.WorkerSchemaV6SQL()[1]).Scan(&available); err != nil || !available {
			return schemaInventoryError(ctx)
		}
	}
	var reserved []string
	if version == 1 {
		reserved = append(reserved, "receipts_v2")
	}
	if version < 4 {
		reserved = append(reserved, "connector_credentials")
	} else if version == 4 {
		reserved = append(reserved, "connector_credentials_v4")
	}
	for _, name := range reserved {
		if err := db.QueryRowContext(ctx, `SELECT NOT EXISTS(
			SELECT 1 FROM sqlite_schema WHERE name=? COLLATE NOCASE
			AND type IN ('table','index','view')
		)`, name).Scan(&available); err != nil || !available {
			return schemaInventoryError(ctx)
		}
	}
	return nil
}

// Only a confirmed mismatch proves that the validated schema is invalid.
func validatedSchemaInventoryError(ctx context.Context, err error) error {
	if contextErr := checkContext(ctx); contextErr != nil {
		return contextErr
	}
	var failure *core.Error
	if errors.As(err, &failure) && failure.Code == "schema_invalid" {
		return invalid()
	}
	return unavailable()
}

func inboxSchemaInventoryError(ctx context.Context, err error, version int) error {
	if version == inbox.WorkerCreationSchemaVersion && inbox.IsSnapshotReadUnavailable(err) {
		return unavailable()
	}
	return schemaInventoryError(ctx)
}

// Timing annotations are optional, but a retained row must remain readable and
// replayable by the owning writer. Bound the values before returning them to
// Go; a pruned run has no remaining body against which to check its timing.
func validateHostedRequestTimes(ctx context.Context, db sqlReader, checkRun bool) error {
	query := `SELECT CASE
		WHEN typeof(t.pull_number)='integer' AND t.pull_number>0
		 AND typeof(t.requested_at)='text' AND octet_length(t.requested_at) BETWEEN 1 AND 256
		THEN t.requested_at END`
	if checkRun {
		// A retained revision has the same original provider identity and finish
		// time after adjudication. The version PK gives a point lookup without
		// expanding one annotation by all the revisions of a run.
		query += `, r.id IS NOT NULL, CASE
			WHEN r.pull_number=t.pull_number AND r.head_sha=t.head_sha AND r.source_run_id=t.source_run_id
			 AND r.source='github-hosted-observer' AND r.channel='hosted' AND r.outcome='completed'
			 AND typeof(r.finished_at)='text' AND octet_length(r.finished_at) BETWEEN 1 AND 256
			THEN r.finished_at END,
			CASE WHEN typeof(t.project_id)='text' AND octet_length(t.project_id) BETWEEN 1 AND 256 THEN t.project_id END,
			CASE WHEN typeof(t.run_id)='text' AND octet_length(t.run_id) BETWEEN 1 AND 128 THEN t.run_id END,
			CASE WHEN typeof(t.source_run_id)='text' AND octet_length(t.source_run_id) BETWEEN 1 AND 128 THEN t.source_run_id END
			FROM review_hosted_request_times t LEFT JOIN review_run_versions r
			 ON r.project_id=t.project_id AND r.id=t.run_id AND r.version_revision=(
				SELECT v.version_revision FROM review_run_versions v
				 WHERE v.project_id=t.project_id AND v.id=t.run_id
				 ORDER BY v.version_revision DESC LIMIT 1)`
	} else {
		query += `, 0, NULL, NULL, NULL, NULL FROM review_hosted_request_times t`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return unavailable()
	}
	defer rows.Close()
	for rows.Next() {
		var requestedAt, finishedAt, project, runID, sourceID sql.NullString
		var hasRun bool
		if err = rows.Scan(&requestedAt, &hasRun, &finishedAt, &project, &runID, &sourceID); err != nil {
			return unavailable()
		}
		if !requestedAt.Valid {
			return schemaInventoryError(ctx)
		}
		if checkRun && (!project.Valid || !runID.Valid || !sourceID.Valid ||
			reviews.ExternalHostedRunID(project.String, sourceID.String) != runID.String) {
			return schemaInventoryError(ctx)
		}
		at, err := time.Parse(time.RFC3339Nano, requestedAt.String)
		if err != nil || at.IsZero() {
			return schemaInventoryError(ctx)
		}
		if hasRun {
			finish, err := time.Parse(time.RFC3339Nano, finishedAt.String)
			if !finishedAt.Valid || err != nil || !at.Before(finish) {
				return schemaInventoryError(ctx)
			}
		}
	}
	if rows.Err() != nil {
		return unavailable()
	}
	return nil
}

// A failed physical read does not establish that the snapshot is invalid.
func coordinationImportInventoryError(ctx context.Context, err error) error {
	if stop := checkContext(ctx); stop != nil {
		return stop
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) && coded.Code()&255 == sqlite3.SQLITE_IOERR {
		return unavailable()
	}
	return invalid()
}

func schemaInventoryError(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	return invalid()
}

func validateProjectHandleRows(ctx context.Context, db sqlReader, publications bool) (resultErr error) {
	defer func() {
		if contextErr := checkContext(ctx); contextErr != nil {
			resultErr = contextErr
		}
	}()

	bindingsValid, err := core.ProjectHandleBindingsValid(ctx, db)
	if err != nil || !bindingsValid {
		return invalid()
	}
	addressesValid, err := core.ProjectHandleAddressesValid(ctx, db, publications)
	if err != nil || !addressesValid {
		return invalid()
	}
	return nil
}

// These definitions are static owning Go declarations, never SQL from a backup.
func validateRetainedReviewLayout(ctx context.Context, db sqlReader, definitions []string, tables ...string) error {
	expected := make(map[string]physicalSchemaObject, len(definitions))
	for _, definition := range definitions {
		fields := strings.Fields(definition)
		if len(fields) < 3 || fields[0] != "CREATE" || fields[1] != "TABLE" && fields[1] != "INDEX" {
			return invalid()
		}
		name, _, _ := strings.Cut(fields[2], "(")
		if _, exists := expected[name]; exists {
			return invalid()
		}
		expected[name] = physicalSchemaObject{strings.ToLower(fields[1]), historyDefinitionSQL(definition)}
	}
	return validatePhysicalSchemaObjects(ctx, db, expected, tables)
}

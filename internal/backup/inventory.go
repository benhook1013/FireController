package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/adoptionholds"
	"github.com/FireController-FireDevOps/FireController/internal/coordimport"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/historycollect"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/opvars"
	"github.com/FireController-FireDevOps/FireController/internal/presentation"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
	"github.com/FireController-FireDevOps/FireController/internal/tracking"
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
					if count > maxArtifacts {
						f.Close()
						return invalid()
					}
					if err := checkContext(ctx); err != nil {
						f.Close()
						return err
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

// Installed domains must meet the physical schema floor from 2026-12-09 at
// 00:00 UTC. New reader support does not advance this floor.
var minimumDomainVersions = map[string]int{jobs.ProgressRetentionDomain: 1, reviews.ActiveQueueProjectionDomain: 1, reviews.ActivityIndexDomain: 1, reviewexec.HostedCaptureReleaseDomain: 1, reviewexec.CLICaptureReleaseDomain: 1, reviewexec.HostedUnreadReleaseDomain: 1, reviewexec.HostedObservationPruneDomain: 1, "review_hosted_reply_waits": 1, "review_hosted_submission_evidence": 1, "review_hosted_request_times": 1, "review_queue_priority": 1, "review_queue_membership": 2, "review_intent_rebindings": 1, "review_selection_decision_history": 1, "review_hosted_continuations": 1, "review_source_retries": 2, "worker_retirements": 1, "project_archives": 1, "credential_labels": 1, "connector_workers": 1, "review_scheduling": 2, "project_management": 1, "project_handles": 1, "review_adoption_obligations": 2, "coordination_import": 2, "history_collection": 1, "public_site": 1, "project_presentation": 1, "operator_variables": 1, "project_map": 7, "project_tracking": 1, "jobs": 12, "inbox": 6, "inbox_attention": 4, "review_notifications": 1, inbox.RolesDomain: 1, "review_retention_indexes": 1, "reviews": 14, "review_policy": 2, "review_execution": 13, "review_execution_indexes": 3, "review_source_refusals": 4, "review_evidence": 6, "review_adjudication": 2, "review_source_refresh": 3, "review_checkpoint_publication": 1, "review_comparison": 2, "review_applicability": 1, "review_route_policy": 2, "review_rounds": 6, "review_round_adoption": 1, "review_selection": 1, "review_fronts": 1, "managed_backups": 1, "managed_backup_publications": 1, managedUnusableDomain: 1, "recovery_history": 1, "oauth": 1, core.ConnectorEventsDomain: 1, instancehealth.Domain: 3}

// The validator can recognize these newer layouts without opening a Store.
var supportedDomains = func() map[string]int {
	versions := maps.Clone(minimumDomainVersions)
	versions["jobs"] = 14
	versions[instancehealth.Domain] = 5
	versions["project_watched_branches"] = 1
	return versions
}()
var tables = map[string]tableVersion{
	"review_active_queue_versions":      {reviews.ActiveQueueProjectionDomain, 1, "project_id id member_count gc_pending"},
	"review_active_queue_positions":     {reviews.ActiveQueueProjectionDomain, 1, "project_id version_id position number"},
	"review_active_queue_snapshots":     {reviews.ActiveQueueProjectionDomain, 1, "project_id snapshot_id version_id"},
	"review_hosted_submission_evidence": {"review_hosted_submission_evidence", 1, "attempt_id project_id head_sha trigger_id submitted_at observed_at"},

	"review_queue_priority":             {"review_queue_priority", 1, "project_id revision pulls_json"},
	"review_queue_versions":             {"review_queue_membership", 1, "project_id id queue_json"},
	"review_queue_snapshots":            {"review_queue_membership", 1, "project_id snapshot_id queue_version"},
	"review_hosted_capture_releases":    {reviewexec.HostedCaptureReleaseDomain, 1, "attempt_id capture_sha256 released_at"},
	"review_cli_capture_releases":       {reviewexec.CLICaptureReleaseDomain, 1, "attempt_id released_at"},
	"review_hosted_unread_releases":     {reviewexec.HostedUnreadReleaseDomain, 1, "attempt_id project_id operation_id reason actor_id released_at"},
	"review_hosted_observation_prunes":  {reviewexec.HostedObservationPruneDomain, 1, "attempt_id pruned_through pruned_at"},
	"review_hosted_reply_waits":         {"review_hosted_reply_waits", 1, "operation_id project_id attempt_id pull_number head_sha capability_fingerprint generation state checks next_check_at deadline_at replacement_operation_id outcome updated_at"},
	"connector_credentials":             {"", 4, "credential_id project_id worker_id"},
	"oauth_clients":                     {"oauth", 1, "client_id secret_sha256 auth_method client_name redirect_uris_json created_at"},
	"oauth_grants":                      {"oauth", 1, "id client_id credential_id refresh_sha256 previous_refresh_sha256 rotated_at refresh_expires_at created_at last_used_at revoked"},
	"oauth_access_tokens":               {"oauth", 1, "token_sha256 grant_id expires_at"},
	"connector_event_subscriptions":     {core.ConnectorEventsDomain, 1, "id credential_id project_id worker_id event_name arguments_json callback_url secret previous_secret rotated_at expires_at after_sequence created_at updated_at"},
	"instance_health_issues":            {instancehealth.Domain, 1, "id kind subject severity state first_seen_at last_seen_at occurrences detail resolved_at resolution_note notified_at reminders last_reminder_at last_push_at clear_pushed_at"},
	"instance_health_settings":          {instancehealth.Domain, 1, "id operations_home_project_id actor_id updated_at"},
	"instance_operators":                {instancehealth.Domain, 1, "project_id worker_id"},
	"instance_boots":                    {instancehealth.Domain, 1, "id instance_id started_at clean_shutdown stopped_at"},
	"review_scheduling":                 {"review_scheduling", 1, "project_id revision automatic_hosted actor_id worker_id credential_id updated_at"},
	"review_pull_scheduling":            {"review_scheduling", 1, "project_id pull_number revision paused reason actor_id updated_at"},
	"review_automatic_selections":       {"review_scheduling", 1, "selection_id project_id scheduling_revision basis_sha256 settled_basis_sha256 pull_number pull_basis_sha256 actor_id worker_id credential_id"},
	"worker_retirements":                {"worker_retirements", 1, "project_id worker_id retired_at actor_id"},
	"project_archives":                  {"project_archives", 1, "project_id archived_at actor_id"},
	"project_watched_branches":          {"project_watched_branches", 1, "project_id branches_json revision actor_id updated_at"},
	"credential_labels":                 {"credential_labels", 1, "credential_id label updated_at actor_id"},
	"connector_worker_grants":           {"connector_workers", 1, "credential_id project_id worker_id"},
	"review_hosted_discovery_state":     {"reviews", 10, "project_id repository_id pull_number cutoff_at initialized_at"},
	"review_hosted_request_times":       {"review_hosted_request_times", 1, "project_id run_id pull_number head_sha source_run_id requested_at"},
	"job_blockers":                      {"jobs", 9, "project_id job_id blocker_job_id"},
	"job_progress":                      {"jobs", 8, "project_id job_id job_revision summary next blocker evidence_json"},
	"worker_host_wake_claims":           {"jobs", 13, "project_id worker_id generation"},
	"worker_wake_locations":             {"jobs", 11, "project_id worker_id revision kind host target actor_id actor_worker_id claimed_at"},
	"worker_launches":                   {"jobs", 14, "project_id id instance_id worker_id job_id host kind state reason chat_id launch_json claim_key created_unix claimed_unix"},
	"worker_role_briefs":                {"jobs", 12, "project_id worker_id revision body actor_id actor_worker_id updated_at"},
	"job_progress_history":              {"jobs", 8, "sequence id project_id job_id job_revision actor_id worker_id summary next blocker evidence_json created_at"},
	"project_handles":                   {"project_handles", 1, "project_id handle"},
	"job_summaries":                     {"jobs", 7, "project_id job_id revision job_revision title body actor_id worker_id created_at"},
	"job_summary_history":               {"jobs", 7, "project_id job_id revision job_revision title body actor_id worker_id created_at"},
	"review_adoption_sources":           {"review_adoption_obligations", 1, "project_id namespace repository_id snapshot_sha256 revision"},
	"review_adoption_imports":           {"review_adoption_obligations", 1, "project_id namespace revision batch_json batch_sha256 actor_id worker_id created_at"},
	"review_adoption_obligations":       {"review_adoption_obligations", 1, "id project_id namespace source_key source_revision original_json original_sha256 status revision actor_id worker_id created_at"},
	"review_adoption_targets":           {"review_adoption_obligations", 1, "obligation_id project_id pull_number"},
	"review_adoption_resolutions":       {"review_adoption_obligations", 1, "obligation_id revision reason evidence_json actor_id worker_id resolved_at"},
	"review_adoption_retargets":         {"review_adoption_obligations", 2, "obligation_id revision target_pull_number targets_json reason actor_id worker_id changed_at"},
	"review_intent_rebindings":          {"review_intent_rebindings", 1, "successor_operation_id predecessor_operation_id root_operation_id project_id intent_created_at not_before cli_exhaustions source_retries depth rebound_at source_json"},
	"review_selection_decision_history": {"review_selection_decision_history", 1, "sequence project_id channel phase fingerprint body first_seen_at last_seen_at occurrences"},
	"review_front_frames":               {"review_fronts", 1, "project_id channel repository_id configuration_revision checked_at source_observed_at complete source_reason prefix_json"},
	"review_selections":                 {"review_selection", 1, "id project_id actor_id worker_id channel configuration_revision policy_revision capability_fingerprint expected_pull_number state reason revision operation_id created_at updated_at"},
	"review_round_adoptions":            {"review_round_adoption", 1, "project_id pull_number channel grant_revision epoch source source_key source_sha256 prepared_json"},
	"review_round_controls":             {"review_rounds", 1, "project_id pull_number channel revision epoch grant_revision closed minimum maximum taper used dry tapered actor_id created_at updated_at"},
	"review_round_changes":              {"review_rounds", 1, "project_id pull_number channel revision epoch action body_json worker_id"},
	"review_round_operation_bindings":   {"review_rounds", 1, "operation_id project_id pull_number channel epoch grant_revision"},
	"review_round_completions":          {"review_rounds", 1, "operation_id evidence_id project_id pull_number channel epoch ordinal accepted completed_at"},
	"review_round_external_credits":     {"review_rounds", 6, "batch_id project_id pull_number channel epoch revision ordinal accepted completed_at"},
	"review_round_external_members":     {"review_rounds", 6, "project_id run_id batch_id"},
	"coordination_import_messages":      {"coordination_import", 2, "project_id source source_key message_id conversation_id reply_message_id import_revision item_sha256 source_sha256 item_json created_at"},
	"coordination_import_state":         {"coordination_import", 1, "project_id revision"},
	"coordination_import_records":       {"coordination_import", 1, "project_id source source_key job_id import_revision item_sha256 source_sha256 item_json created_at"},
	"coordination_import_batches":       {"coordination_import", 1, "project_id revision source source_sha256 payload_sha256 actor_id worker_id created_at"},
	"history_collections":               {"history_collection", 1, "id project_id repository_id actor_id worker_id reader_fingerprint selection_json state revision reason position_json pass_number page_count record_count created_at updated_at"},
	"history_collection_pages":          {"history_collection", 1, "id project_id collection_id sequence pass_number reader_fingerprint pull_number resource page_number record_count body_sha256 body_json created_at"},
	"history_collection_seen":           {"history_collection", 1, "project_id collection_id pass_number record_id page_id"},
	"review_route_policy_facts":         {"review_route_policy", 1, "route_id project_id target_pull_number revision active pending"},
	"review_route_policy_invalidations": {"review_route_policy", 1, "project_id target_pull_number route_id"},
	"review_comparison_proofs":          {"review_comparison", 1, "operation_id project_id pull_number channel state repository_id candidate_sha base_sha parent_sha parent_pull_number base_ref evidence_id"},
	"review_applicability":              {"review_applicability", 1, "id project_id evidence_id repository_id pull_number channel candidate_sha base_sha parent_sha parent_pull_number base_ref body_json"},
	"project_publications":              {"public_site", 1, "project_id revision slug enabled manifest_json round_salt generation public_revision public_updated_at refresh_error"},
	"public_project_snapshots":          {"public_site", 1, "project_id generation revision content_json created_at"},
	"managed_backup_publication_holds":  {"managed_backup_publications", 1, "bundle_id destination source_instance_id manifest_sha256 summary_json"},
	"managed_backup_unusable":           {managedUnusableDomain, 1, "bundle_id destination source_instance_id manifest_sha256 reason recorded_at"},
	"project_presentations":             {"project_presentation", 1, "project_id revision state_json"},
	"project_presentation_history":      {"project_presentation", 1, "project_id revision actor_id state_json created_at"},
	"operator_variable_history":         {"operator_variables", 1, "project_id key revision value actor_id created_at"},
	"project_map_entries":               {"project_map", 1, "project_id id kind title state archived revision state_json"},
	"project_map_entry_history":         {"project_map", 1, "project_id entry_id revision actor_id state_json created_at"},
	"job_workstreams":                   {"project_map", 1, "project_id job_id revision workstream_id workstream_title"},
	"job_workstream_history":            {"project_map", 1, "project_id job_id revision workstream_id workstream_title actor_id job_revision created_at"},
	"project_map_import_sources":        {"project_map", 2, "project_id source_key revision record_json"},
	"project_map_import_history":        {"project_map", 2, "project_id source_key revision actor_id worker_id record_json created_at"},
	"project_map_import_items":          {"project_map", 2, "project_id source_key item_key entry_id entry_revision source_revision"},
	"project_map_import_identities":     {"project_map", 4, "project_id source_key item_key entry_id"},
	"project_map_import_approvals":      {"project_map", 5, "project_id source_key item_key entry_id entry_revision source_revision"},
	"project_map_import_membership":     {"project_map", 6, "project_id source_key item_key entry_id source_revision"},
	"tracking_milestones":               {"project_tracking", 1, "project_id key state revision record_json"},
	"tracking_milestone_history":        {"project_tracking", 1, "project_id milestone_key revision actor_id record_json created_at"},
	"tracking_items":                    {"project_tracking", 1, "project_id key status milestone_key parent_key position revision record_json"},
	"tracking_item_history":             {"project_tracking", 1, "project_id item_key revision actor_id record_json created_at"},
	"tracking_item_links":               {"project_tracking", 1, "project_id item_key target_type target_ref role"},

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
	"metadata":                   {"", 1, "key value"}, "projects": {"", 1, "id name github_repository_id repository"}, "workers": {"", 1, "project_id id name"}, "credentials": {"", 1, "id principal_id token_sha256 is_admin revoked"}, "grants": {"", 1, "credential_id project_id can_read can_write"}, "receipts": {"", 1, "principal_id project_id operation target key fingerprint response_json"}, "events": {"", 1, "sequence project_id event_type resource_id revision actor_id payload_json created_at"},
	"jobs": {"jobs", 1, "project_id id title brief worker_id status revision created_at updated_at"}, "job_history": {"jobs", 1, "project_id job_id revision actor_id state_json created_at"}, "job_checkpoints": {"jobs", 2, "sequence id project_id job_id job_revision actor_id worker_id done next blocker evidence_json created_at"},
	"review_pr_followers":  {"review_notifications", 1, "project_id pull_number worker_id mode revision updated_at"},
	"project_roles":        {inbox.RolesDomain, 1, "project_id role worker_id revision actor_id updated_at"},
	"project_role_history": {inbox.RolesDomain, 1, "sequence project_id role revision worker_id actor_id actor_worker_id created_at"},
	"inbox_attention":      {"inbox_attention", 1, "project_id message_id pull_number lane kind operation_id evidence_id inactive"},
	"inbox_conversations":  {"inbox", 1, "project_id id root_message_id"}, "inbox_messages": {"inbox", 1, "sequence project_id id conversation_id sender_worker_id recipient_worker_id reply_to_message_id body created_at"}, "inbox_recipient_state": {"inbox", 1, "project_id message_id worker_id seen acknowledged revision"},
	"review_snapshots": {"reviews", 1, "project_id snapshot_id revision repository_id source observed_at recorded_at payload_sha256"}, "review_workspace": {"reviews", 1, "project_id revision snapshot_id"}, "review_pulls": {"reviews", 1, "project_id snapshot_id position number title state head_sha base_ref base_sha ci_state mergeability complete run_count attempt_count recent_runs_json latest_attempts_json"}, "review_runs": {"reviews", 1, "project_id snapshot_id pull_number run_order id source source_run_id channel head_sha reviewer scope outcome attributable complete started_at finished_at found accepted routed finalized fixed coverage_limits_json"}, "review_findings": {"reviews", 1, "project_id snapshot_id pull_number run_id position source_finding_id title detail severity disposition decision_reason actor decided_at fix_sha proof_note resolved_at"}, "review_attempts": {"reviews", 1, "project_id snapshot_id pull_number position source source_attempt_id channel head_sha state started_at finished_at duration_seconds source_run_id trigger_id provider_review_id"}, "review_retired_pulls": {"reviews", 1, "project_id snapshot_id position number reason"},
	"review_pull_versions":         {"reviews", 4, "project_id number version_revision title state head_sha base_ref base_sha ci_state mergeability complete run_count attempt_count recent_runs_json latest_attempts_json"},
	"review_run_versions":          {"reviews", 4, "project_id id version_revision pull_number source source_run_id channel head_sha reviewer scope outcome attributable complete started_at finished_at found accepted routed finalized fixed coverage_limits_json"},
	"review_finding_versions":      {"reviews", 4, "project_id run_id run_version_revision pull_number position source_finding_id title detail severity disposition decision_reason actor decided_at fix_sha proof_note resolved_at route_json"},
	"review_finding_texts":         {"reviews", 14, "project_id run_id source_finding_id text_revision title detail severity"},
	"review_attempt_versions":      {"reviews", 4, "project_id source source_attempt_id version_revision pull_number channel head_sha state started_at finished_at duration_seconds source_run_id trigger_id provider_review_id"},
	"review_retired_versions":      {"reviews", 4, "project_id number version_revision reason"},
	"review_pull_memberships":      {"reviews", 4, "project_id number start_revision end_revision version_revision position"},
	"review_run_memberships":       {"reviews", 4, "project_id id start_revision end_revision version_revision pull_number run_order"},
	"review_attempt_memberships":   {"reviews", 4, "project_id source source_attempt_id start_revision end_revision version_revision pull_number position"},
	"review_retired_memberships":   {"reviews", 4, "project_id number start_revision end_revision version_revision position"},
	"review_current_pulls":         {"reviews", 4, "project_id number start_revision position"},
	"review_activity_current":      {reviews.ActivityIndexDomain, 1, "project_id kind source identity pull_number finish_seconds finish_nanos channel classification"},
	"review_activity_undated":      {reviews.ActivityIndexDomain, 1, "project_id kind pull_number count"},
	"review_current_runs":          {"reviews", 4, "project_id id start_revision pull_number run_order"},
	"review_current_attempts":      {"reviews", 4, "project_id source source_attempt_id start_revision pull_number position"},
	"review_current_retired":       {"reviews", 4, "project_id number start_revision position"},
	"review_current_totals":        {"reviews", 5, "project_id pull_number run_count attempt_count incomplete_run_count"},
	"review_current_attempt_order": {"reviews", 5, "project_id source source_attempt_id pull_number channel sort_key position"},
	"review_current_run_order":     {"reviews", 6, "project_id id pull_number channel outcome finalized run_order"},
	"review_policy_config":         {"review_policy", 1, "project_id revision body_json actor_id created_at"},
	"review_execution_config":      {"review_execution", 1, "project_id revision body_json"}, "review_operations": {"review_execution", 1, "id project_id actor_id worker_id configuration_revision pull_number channel head_sha state revision reason attempt_id created_at updated_at"}, "review_execution_attempts": {"review_execution", 1, "id operation_id project_id provider account state revision anchor_json intent external_id"}, "review_execution_reservations": {"review_execution", 1, "provider repository_id pull_number action_class account attempt_id"}, "review_execution_transitions": {"review_execution", 1, "attempt_id revision state reason external_id created_at"}, "review_cli_preflight": {"review_execution", 4, "attempt_id project_id body_json"}, "review_hosted_preflight": {"review_execution", 6, "attempt_id project_id body_json"}, "review_hosted_allowance_queries": {"review_execution", 6, "id project_id attempt_id operation_id capability_fingerprint revision body_json"},
	"review_hosted_continuations":  {"review_hosted_continuations", 1, "root_attempt project_id root_operation release_revision capture_sha256 anchor_json scheduling_revision configuration_revision policy_revision accepted_sequence not_before child_selection child_operation"},
	"review_source_retries":        {"review_source_retries", 1, "attempt_id operation_id source_group observed_at retry_not_before sequence"},
	"review_operation_waits":       {"review_execution", 9, "operation_id baseline_attempt_id retry_not_before paused"},
	"review_cli_evidence_recovery": {"review_evidence", 6, "evidence_id project_id original_body_json original_fingerprint recovered_fingerprint recovered_at"},
	"review_activity_evidence":     {"review_evidence", 5, "attempt_id project_id body_json"},
	"review_execution_evidence":    {"review_evidence", 1, "id project_id attempt_id operation_id body_json fingerprint"}, "review_hosted_observations": {"review_evidence", 3, "id project_id attempt_id operation_id position capture_sha256 capture_bytes body_json"},
	"review_adjudication_state": {"review_adjudication", 1, "evidence_id project_id revision body_json"}, "review_adjudication_changes": {"review_adjudication", 1, "evidence_id revision project_id actor_id kind finding_index input_json created_at"}, "review_finding_routes": {"review_adjudication", 2, "id project_id repository_id source_evidence_id finding_index source_pull_number source_head_sha target_pull_number state revision disposition has_fix created_at body_json"}, "review_finding_route_revisions": {"review_adjudication", 2, "route_id project_id revision actor_id kind created_at body_json"},
	"review_source_refreshes":        {"review_source_refresh", 1, "id project_id repository_id actor_id worker_id configuration_revision capability_id capability_fingerprint pull_number head_sha state revision reason created_at updated_at observation_json"},
	"review_checkpoint_publications": {"review_checkpoint_publication", 1, "id project_id evidence_id state revision created_at body_json"}, "review_checkpoint_revisions": {"review_checkpoint_publication", 1, "publication_id revision actor_id created_at body_json"}, "review_checkpoint_intents": {"review_checkpoint_publication", 1, "publication_id revision body_json"},

	"project_map_import_approval_history": {"project_map", 7, "project_id source_key item_key source_revision entry_id entry_revision"},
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
		if table != "project_map_import_items" && table != "project_map_import_identities" && table != "project_map_import_approvals" && table != "project_map_import_membership" && table != "project_map_import_approval_history" {
			expectedPK = 2
		}
	case "source_key":
		expectedPK = 2
	case "item_key":
		expectedPK = 3
	case "revision":
		expectedKind = "INTEGER"
		if table == "project_map_entry_history" || table == "job_workstream_history" || table == "project_map_import_history" {
			expectedPK = 3
		}
	case "archived", "job_revision", "entry_revision", "source_revision":
		expectedKind = "INTEGER"
		if column == "source_revision" && table == "project_map_import_approval_history" {
			expectedPK = 4
		}
	case "workstream_id":
		expectedNull = 0
	case "kind", "title", "state", "state_json", "actor_id", "worker_id", "record_json", "created_at", "workstream_title":
	default:
		return false
	}
	return kind == expectedKind && notnull == expectedNull && pk == expectedPK
}

// operatorVariableColumn pins the append-only history layout; value alone is
// nullable because a NULL revision records an unset.
func operatorVariableColumn(column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
	}
	expectedKind, expectedNotNull, expectedPK := "TEXT", 1, 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "key":
		expectedPK = 2
	case "revision":
		expectedKind, expectedPK = "INTEGER", 3
	case "value":
		expectedNotNull = 0
	case "actor_id", "created_at":
	default:
		return false
	}
	return kind == expectedKind && notnull == expectedNotNull && pk == expectedPK
}

func presentationColumn(table, column, kind string, notnull, pk int, defaultValue any) bool {
	if defaultValue != nil {
		return false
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

const (
	minimumBaseSchemaVersion = 7
	maximumBaseSchemaVersion = 7
)

func validateSchema(ctx context.Context, db sqlReader, allowInactive bool) (map[string]int, error) {
	return validateSchemaLayout(ctx, db, allowInactive, minimumBaseSchemaVersion, minimumDomainVersions)
}

// Backup and recovery use validateSchema so they apply the same version floor.
// Focused fixtures can check a historical layout without that intake policy.
func validateSchemaLayout(ctx context.Context, db sqlReader, allowInactive bool, minimumBase int, minimumDomains map[string]int) (map[string]int, error) {
	var version int
	if db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version) != nil || version < minimumBase || version > maximumBaseSchemaVersion {
		return nil, invalid()
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' LIMIT 257`)
	if err != nil {
		return nil, invalid()
	}
	actual := map[string]bool{}
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil || len(actual) >= 256 {
			rows.Close()
			return nil, invalid()
		}
		actual[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, invalid()
	}
	if !actual["metadata"] {
		return nil, invalid()
	}
	if version >= 4 {
		definitions := core.ConnectorCredentialSchemaSQL()
		if version == 4 {
			definitions = core.ConnectorCredentialV4SchemaSQL()
		} else if version < 7 {
			definitions = core.ConnectorCredentialV5SchemaSQL()
		}
		objects := map[string]physicalSchemaObject{"connector_credentials": {"table", historyDefinitionSQL(definitions[0])}}
		if err := validatePhysicalSchemaObjects(ctx, db, objects, []string{"connector_credentials"}); err != nil {
			// An interrupted inspection cannot establish that the schema is corrupt.
			if checkContext(ctx) != nil {
				return nil, unavailable()
			}
			return nil, err
		}
		// Triggers constrain new bindings, not rows copied while those triggers
		// were absent. Recheck retained authority and cardinality independently.
		// Revoked credentials remain valid history, including after restore.
		var invalidBindings bool
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM connector_credentials b JOIN credentials c ON c.id=b.credential_id WHERE c.is_admin<>0)
			OR EXISTS(SELECT 1 FROM connector_credentials GROUP BY credential_id HAVING count(DISTINCT project_id)>16)
			OR EXISTS(SELECT 1 FROM connector_credentials GROUP BY credential_id,project_id HAVING count(*)>16)
			OR EXISTS(SELECT 1 FROM connector_credentials b WHERE b.worker_id<>'*' AND NOT EXISTS(SELECT 1 FROM workers w WHERE w.project_id=b.project_id AND w.id=b.worker_id))
			OR EXISTS(SELECT 1 FROM connector_credentials b WHERE b.worker_id='*' AND EXISTS(SELECT 1 FROM connector_credentials o WHERE o.credential_id=b.credential_id AND o.project_id=b.project_id AND o.worker_id<>'*'))`).Scan(&invalidBindings); err != nil || invalidBindings {
			if checkContext(ctx) != nil {
				return nil, unavailable()
			}
			return nil, invalid()
		}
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
		maximum, ok := supportedDomains[name]
		n, e := strconv.Atoi(value)
		// Only enforce a floor for present domains. The physical checks below
		// still distinguish optional absence from orphaned tables and markers.
		if !ok || e != nil || n < 1 || n < minimumDomains[name] || n > maximum || strconv.Itoa(n) != value {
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
	if err = validateTriggers(ctx, db, version, versions["reviews"], versions["review_comparison"], versions["review_route_policy"], versions["review_adoption_obligations"], versions["review_applicability"], versions["review_evidence"], versions["inbox"]); err != nil {
		return nil, err
	}
	if err = validateRetentionMetadata(ctx, db, versions["reviews"]); err != nil {
		return nil, err
	}
	canonicalQueue, err := validateQueueMembershipSchema(ctx, db, versions)
	if err != nil {
		return nil, err
	}
	hasDeliverySelection, err := historyInventoryHasDeliverySelection(ctx, db, versions["reviews"])
	if err != nil {
		return nil, err
	}
	hasDeliverySelection = hasDeliverySelection && !canonicalQueue
	if err = validateHistoryViewsForLayout(ctx, db, versions["reviews"], hasDeliverySelection, canonicalQueue); err != nil {
		return nil, err
	}
	hasSnapshotReferenceIndexes := versions["review_retention_indexes"] > 0
	if hasSnapshotReferenceIndexes && versions["reviews"] < 4 {
		return nil, invalid()
	}
	if versions["reviews"] >= 4 {
		if err = validateHistoryPhysicalSchemaForLayout(ctx, db, versions["reviews"], actual["review_hosted_discovery_state"], hasSnapshotReferenceIndexes, hasDeliverySelection, canonicalQueue); err != nil {
			return nil, err
		}
	}
	if versions[reviews.ActiveQueueProjectionDomain] > 0 && (versions["reviews"] != 14 || !canonicalQueue) {
		return nil, invalid()
	}
	if err = reviews.ValidateActiveQueueProjectionLayout(ctx, db, versions[reviews.ActiveQueueProjectionDomain] > 0); err != nil {
		return nil, classifySnapshotCheck(ctx)
	}
	if versions[reviews.ActivityIndexDomain] > 0 {
		if versions["reviews"] < 14 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, reviews.ActivityIndexSchemaSQL(), "review_activity_current", "review_activity_undated"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["review_hosted_request_times"] > 0 {
		objects := map[string]physicalSchemaObject{"review_hosted_request_times": {"table", historyDefinitionSQL(reviews.HostedRequestTimeSchemaSQL()[0])}}
		if err = validatePhysicalSchemaObjects(ctx, db, objects, []string{"review_hosted_request_times"}); err != nil {
			return nil, err
		}
	}
	if versions["review_evidence"] >= 6 {
		if err = validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{"review_cli_evidence_recovery": {"table", historyDefinitionSQL(reviewexec.CLIEvidenceRecoverySchemaSQL()[0])}}, []string{"review_cli_evidence_recovery"}); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["review_hosted_submission_evidence"] > 0 {
		const table = "review_hosted_submission_evidence"
		if err = validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{table: {"table", historyDefinitionSQL(reviewexec.HostedSubmissionEvidenceTableSQL)}}, []string{table}); err != nil {
			return nil, err
		}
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
		if err = validateApplicabilityPhysicalSchema(ctx, db); err != nil {
			return nil, err
		}
	}
	if versions["review_route_policy"] > 0 {
		if err = validateRoutePolicyPhysicalSchema(ctx, db, versions["review_route_policy"]); err != nil {
			return nil, err
		}
	}
	if versions["inbox_attention"] > 0 {
		if versions["inbox"] < 5 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, inbox.AttentionSchemaSQL(versions["inbox_attention"]), "inbox_attention"); err != nil {
			return nil, err
		}
	}
	if err = validateInboxAttentionObservationIndex(ctx, db, versions["inbox_attention"]); err != nil {
		return nil, err
	}
	if versions[instancehealth.Domain] > 0 {
		if err = validateDomainPhysicalSchema(ctx, db, instancehealth.SchemaSQL(versions[instancehealth.Domain]), "instance_health_issues", "instance_health_settings", "instance_operators", "instance_boots"); err != nil {
			return nil, err
		}
	}
	if versions["review_notifications"] > 0 {
		if err := validateReviewNotificationSchema(ctx, db); err != nil {
			return nil, err
		}
	}
	if versions[inbox.RolesDomain] > 0 {
		if err = validateDomainPhysicalSchema(ctx, db, inbox.RolesSchemaSQL(), "project_roles", "project_role_history"); err != nil {
			return nil, err
		}
	}
	if versions[reviewexec.HostedCaptureReleaseDomain] > 0 {
		if versions["review_evidence"] < 3 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, reviewexec.HostedCaptureReleaseSchemaSQL(), reviewexec.HostedCaptureReleaseDomain); err != nil {
			return nil, err
		}
	}
	if versions[reviewexec.HostedObservationPruneDomain] > 0 {
		if versions["review_evidence"] < 3 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, reviewexec.HostedObservationPruneSchemaSQL(), reviewexec.HostedObservationPruneDomain); err != nil {
			return nil, err
		}
	}
	if versions[reviewexec.CLICaptureReleaseDomain] > 0 {
		if versions["review_execution"] == 0 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, reviewexec.CLICaptureReleaseSchemaSQL(), reviewexec.CLICaptureReleaseDomain); err != nil {
			return nil, err
		}
	}
	if versions[reviewexec.HostedUnreadReleaseDomain] > 0 {
		if versions["review_execution"] == 0 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, reviewexec.HostedUnreadReleaseSchemaSQL(), reviewexec.HostedUnreadReleaseDomain); err != nil {
			return nil, err
		}
	}
	if versions["review_hosted_reply_waits"] > 0 {
		if versions["review_execution"] == 0 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, reviewexec.HostedReplyWaitSchemaSQL(), "review_hosted_reply_waits"); err != nil {
			return nil, err
		}
	}
	if versions["review_queue_priority"] > 0 {
		if versions["review_execution"] == 0 {
			return nil, invalid()
		}
		if err = validateDomainPhysicalSchema(ctx, db, []string{reviews.QueuePrioritySchema}, "review_queue_priority"); err != nil {
			return nil, err
		}
	}
	if versions["review_scheduling"] > 0 {
		if versions["review_selection"] == 0 || versions["review_execution"] == 0 {
			return nil, invalid()
		}
		if err = validateSchedulingPhysicalSchema(ctx, db, versions["review_scheduling"]); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 4 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{projectmap.ImportIdentitySchemaSQL()}, "project_map_import_identities"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 5 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{projectmap.ImportApprovalSchemaSQL()}, "project_map_import_approvals"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 6 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{projectmap.ImportMembershipSchemaSQL()}, "project_map_import_membership"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_map"] >= 7 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{projectmap.ImportApprovalHistorySchemaSQL()}, "project_map_import_approval_history"); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}

	if versions["project_management"] > 0 {
		var statement string
		if err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='table' AND name='grants'`).Scan(&statement); err != nil || historyDefinitionSQL(statement) != historyDefinitionSQL(`CREATE TABLE grants(credential_id TEXT NOT NULL REFERENCES credentials(id),project_id TEXT NOT NULL REFERENCES projects(id),can_read INTEGER NOT NULL CHECK(can_read IN(0,1)),can_write INTEGER NOT NULL CHECK(can_write IN(0,1)), can_manage INTEGER NOT NULL DEFAULT 0 CHECK(can_manage IN(0,1) AND (can_manage=0 OR (can_read=1 AND can_write=1))),PRIMARY KEY(credential_id,project_id))`) {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, invalid()
		}
	}
	if versions["worker_retirements"] > 0 {
		if err := validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{"worker_retirements": {"table", `CREATE TABLE worker_retirements(project_id TEXT NOT NULL REFERENCES projects(id),worker_id TEXT NOT NULL,retired_at TEXT NOT NULL,actor_id TEXT NOT NULL,PRIMARY KEY(project_id,worker_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`}}, []string{"worker_retirements"}); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["jobs"] >= 14 {
		if err := validateDomainPhysicalSchema(ctx, db, []string{jobs.WorkerLaunchSchemaSQL, jobs.WorkerLaunchQueueIndexSQL}, "worker_launches"); err != nil {
			return nil, err
		}
	}
	if versions["jobs"] >= 13 {
		if err := validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{"worker_host_wake_claims": {"table", historyDefinitionSQL(jobs.HostWakeClaimSchemaSQL)}}, []string{"worker_host_wake_claims"}); err != nil {
			return nil, err
		}
	}
	if versions["credential_labels"] > 0 {
		if err := validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{"credential_labels": {"table", core.CredentialLabelsSchemaSQL()}}, []string{"credential_labels"}); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if versions["project_watched_branches"] > 0 {
		if err := validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{"project_watched_branches": {"table", core.WatchedBranchesSchemaSQL()}}, []string{"project_watched_branches"}); err != nil {
			return nil, err
		}
	}
	if versions["project_archives"] > 0 {
		if err := validatePhysicalSchemaObjects(ctx, db, map[string]physicalSchemaObject{"project_archives": {"table", core.ProjectArchivesSchemaSQL()}}, []string{"project_archives"}); err != nil {
			if contextErr := checkContext(ctx); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
	}
	if version >= 6 {
		if err := validateWorkerNameSchema(ctx, db, versions["worker_retirements"] > 0); err != nil {
			return nil, err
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
	if versions["history_collection"] > 0 {
		if err = validateHistoryCollectionPhysicalSchema(ctx, db); err != nil {
			return nil, err
		}
	}
	if versions["coordination_import"] >= 2 {
		if err = validateCoordinationMessagesPhysicalSchema(ctx, db); err != nil {
			return nil, err
		}
	}
	if err = validateJobsWorkerStatusIndex(ctx, db, versions["jobs"]); err != nil {
		return nil, err
	}
	if err = validateSharedProjectPhysicalSchema(ctx, db, versions); err != nil {
		return nil, err
	}
	if versions[jobs.ProgressRetentionDomain] > 0 && versions["jobs"] < 8 {
		return nil, invalid()
	}
	if versions["jobs"] >= 8 {
		if err = validateUnifiedJobProgressPhysicalSchema(ctx, db, versions[jobs.ProgressRetentionDomain] == 1); err != nil {
			return nil, err
		}
	}
	if versions[tracking.Domain] > 0 {
		if err = validateDomainPhysicalSchema(ctx, db, tracking.SchemaSQL(), tracking.TableNames()...); err != nil {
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
	for name, spec := range tables {
		expected := spec.domain == "" && version >= spec.since || spec.domain != "" && versions[spec.domain] >= spec.since
		// Main and develop assigned different layouts to reviews version 10.
		// The physical schema check validates the exact selected layout.
		if name == "review_hosted_discovery_state" && versions["reviews"] == 10 {
			expected = actual[name]
		}
		if spec.domain == "reviews" && versions["reviews"] >= 4 {
			switch name {
			case "review_pulls", "review_runs", "review_findings", "review_attempts", "review_retired_pulls":
				expected = false // Version four retains these as canonical read views.
			}
		}
		if actual[name] != expected {
			return nil, invalid()
		}
		if !expected {
			continue
		}
		columns := spec.columns
		if name == "review_source_retries" && versions["review_source_retries"] >= 2 {
			columns += " timing_state"
		}
		if name == "review_scheduling" && versions["review_scheduling"] >= 2 {
			columns += " automatic_cli"
		}
		if name == "instance_health_issues" && versions[instancehealth.Domain] >= 4 {
			columns += " project_id recipient escalated_at"
		}
		if name == "inbox_messages" && versions["inbox"] >= 2 {
			columns += " origin_kind"
			if versions["inbox"] >= 4 {
				columns += " outbox_state"
			}
		}
		if name == "review_current_totals" && versions["reviews"] >= 9 {
			columns += " hosted_run_count cli_run_count subagent_run_count manual_run_count"
		}
		if name == "review_attempt_versions" && versions["reviews"] >= 8 {
			columns += " reason"
		}
		if name == "review_finding_versions" && versions["reviews"] >= 13 {
			columns += " operational_proof_json"
		}
		if name == "review_finding_versions" && versions["reviews"] >= 14 {
			columns = "project_id run_id run_version_revision pull_number position source_finding_id text_revision disposition decision_reason actor decided_at fix_sha proof_note resolved_at route_json operational_proof_json"
		}
		if name == "review_pull_versions" && versions["reviews"] >= 7 {
			columns += " metadata_json"
			if hasDeliverySelection {
				columns += " delivery_selected"
			}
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
		if name == "review_execution_reservations" && versions[spec.domain] >= 11 {
			columns += " execution_ended_at"
		}
		if name == "review_operations" {
			if versions["review_intent_rebindings"] > 0 {
				columns += " intent_predecessor_id"
			}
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
		if name == "grants" && versions["project_management"] > 0 {
			columns += " can_manage"
		}
		if name == "review_runs" && versions[spec.domain] >= 2 {
			columns += " snapshot_revision"
		}
		if name == "review_execution_transitions" && versions["review_source_refusals"] > 0 {
			columns += " source_refusal_json"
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
		columnRows, e := db.QueryContext(ctx, `PRAGMA table_xinfo("`+name+`")`)
		if e != nil {
			return nil, invalid()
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
			if name == "worker_retirements" && !workerRetirementColumn(col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "receipts" {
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
			if spec.domain == "operator_variables" && !operatorVariableColumn(col, kind, notnull, pk, defaultValue) {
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
			if name == "review_execution_reservations" && !reviewReservationColumn(col, kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "review_operations" && (col == "allow_out_of_order" || col == "override_file_limit") && !reviewOrderColumn(kind, notnull, pk, defaultValue) {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "review_operations" && col == "intent_predecessor_id" && (kind != "TEXT" || notnull != 0 || pk != 0 || defaultValue != nil) {
				columnRows.Close()
				return nil, invalid()
			}
			if name == "review_execution_transitions" && col == "source_refusal_json" && (kind != "TEXT" || notnull != 1 || pk != 0 || defaultValue != "'null'") {
				columnRows.Close()
				return nil, invalid()
			}
			present[col] = true
		}
		e = columnRows.Err()
		columnRows.Close()
		if e != nil {
			return nil, invalid()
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
				if contextErr := checkContext(ctx); contextErr != nil {
					return nil, contextErr
				}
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
			return nil, invalid()
		}
	}
	status, err := readRecoveryStatus(ctx, db)
	if err != nil || status.State == "inactive" && !allowInactive {
		return nil, invalid()
	}
	return versions, nil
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
	if _, err = validateSchema(ctx, tx, false); err != nil {
		return err
	}
	var identity, key string
	if tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='instance_id'`).Scan(&identity) != nil || !instanceID.MatchString(identity) || tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='signing_key'`).Scan(&key) != nil || !digest.MatchString(key) {
		return invalid()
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
	if versions["inbox"] > 0 {
		if err := inbox.ValidateSnapshot(ctx, tx, versions["inbox"]); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["inbox_attention"] > 0 {
		if err := inbox.ValidateAttentionSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_notifications"] > 0 {
		if err := reviews.ValidateNotificationPreferences(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if err := validateAdministrationContent(ctx, tx, versions); err != nil {
		return err
	}
	if versions["coordination_import"] > 0 {
		if err := coordimport.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	// Published source bundles must leave room to archive their active source.
	// Live preflight/status/startup keep accepting a valid bounded history.
	if !allowInactive && versions["recovery_history"] != 0 {
		status, err := readRecoveryStatus(ctx, tx)
		var count int
		if err != nil || tx.QueryRowContext(ctx, `SELECT count(*) FROM restore_history`).Scan(&count) != nil || status.State == "coordination_active" && count >= maxRecoveryGenerations {
			return invalid()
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
	for _, check := range []struct {
		since    int
		validate func(context.Context, reviews.HistoryQuery) error
	}{
		{4, reviews.ValidateHistoryReferences},
		{5, reviews.ValidateCurrentSummaries},
		{6, reviews.ValidateCurrentRunOrder},
		{8, reviews.ValidateAttemptReasonsHistory},
		{13, reviews.ValidateOperationalProofHistory},
		{7, reviews.ValidatePullMetadataHistory},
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
	if versions["reviews"] >= 10 {
		hasHostedDiscovery, err := hostedDiscoveryPresent(ctx, tx)
		if err != nil {
			return err
		}
		if hasHostedDiscovery {
			if err = reviews.ValidateExternalHostedFrontiers(ctx, tx); err != nil {
				if checkContext(ctx) != nil {
					return unavailable()
				}
				return invalid()
			}
		}
	}
	diagnostics.next(validationProjectsJobs)
	if err = validateSharedProjectRows(ctx, tx, versions); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if versions["jobs"] >= 8 {
		if err = jobs.ValidateProgressSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["jobs"] >= 6 {
		if err = jobs.ValidateNotesSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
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
	if versions[tracking.Domain] > 0 {
		if err = tracking.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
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
	if versions["operator_variables"] > 0 {
		if err = opvars.ValidateSnapshot(ctx, tx); err != nil {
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
	if versions["history_collection"] > 0 {
		if err = historycollect.ValidateSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions[reviews.ActiveQueueProjectionDomain] > 0 {
		if err = reviews.ValidateActiveQueueProjectionBackup(ctx, tx, true); err != nil {
			return classifySnapshotCheck(ctx)
		}
	}
	if versions[reviews.ActivityIndexDomain] > 0 {
		if err = reviews.ValidateActivityIndex(ctx, tx); err != nil {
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
	released := captureReleases{ctx: ctx, db: tx}
	if versions["review_evidence"] >= 3 && versions[reviewexec.HostedCaptureReleaseDomain] > 0 {
		if err = releasedHostedCaptures(ctx, tx); err != nil {
			return err
		}
		released.hostedTable = true
	}
	if versions[reviewexec.CLICaptureReleaseDomain] > 0 {
		if err = releasedCLICaptures(ctx, tx); err != nil {
			return err
		}
		released.cliTable = true
	}
	if versions[reviewexec.HostedObservationPruneDomain] > 0 {
		if err = prunedHostedObservations(ctx, tx); err != nil {
			return err
		}
	}
	if versions[reviewexec.HostedUnreadReleaseDomain] > 0 {
		if err = releasedUnreadHosted(ctx, tx); err != nil {
			return err
		}
	}
	if versions["review_evidence"] > 0 {
		if err = validateEvidenceReferences(ctx, tx, refs, released, versions["review_evidence"]); err != nil {
			return err
		}
	}
	if versions["review_evidence"] >= 6 {
		if err = validateCLIEvidenceRecovery(ctx, tx, dataDir, refs, released); err != nil {
			return err
		}
	}
	if versions["review_evidence"] >= 3 {
		if err = validateObservationReferences(ctx, tx, refs, released); err != nil {
			return err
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
	if versions["review_hosted_continuations"] > 0 {
		if versions["review_execution"] < 10 || versions["review_scheduling"] < 1 {
			return invalid()
		}
		if err := reviewexec.ValidateHostedContinuationsSnapshot(ctx, tx); err != nil {
			return classifySnapshotCheck(ctx)
		}
	}
	if versions["review_source_retries"] > 0 {
		if versions["review_execution"] < 10 {
			return invalid()
		}
		if err := reviewexec.ValidateSourceRetriesSnapshot(ctx, tx); err != nil {
			return classifySnapshotCheck(ctx)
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
	diagnostics.next(validationComparisonProofs)
	if versions["review_comparison"] > 0 {
		if err = reviewexec.ValidateComparisonProofs(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationApplicability)
	if versions["review_applicability"] > 0 {
		if err = reviewexec.ValidateReviewApplicability(ctx, tx); err != nil {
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
	diagnostics.next(validationAdoptionObligations)
	if versions["review_adoption_obligations"] > 0 {
		if err = adoptionholds.ValidateSnapshot(ctx, tx); err != nil {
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
	diagnostics.next(validationIntentRebindings)
	if versions["review_intent_rebindings"] > 0 {
		objects := map[string]physicalSchemaObject{}
		for _, statement := range reviewexec.IntentRebindingSchemaStatements()[1:] {
			fields := strings.Fields(statement)
			name := fields[2]
			if i := strings.IndexByte(name, '('); i >= 0 {
				name = name[:i]
			}
			objects[name] = physicalSchemaObject{strings.ToLower(fields[1]), historyDefinitionSQL(statement)}
		}
		if err = validatePhysicalSchemaObjects(ctx, tx, objects, []string{"review_intent_rebindings", "review_intent_root"}); err != nil {
			return classifySnapshotCheck(ctx)
		}
		if err = reviewexec.ValidateIntentRebindingSnapshot(ctx, tx); err != nil {
			return classifySnapshotCheck(ctx)
		}
	}
	diagnostics.next(validationDecisionHistory)
	if versions["review_selection_decision_history"] > 0 {
		objects := map[string]physicalSchemaObject{}
		for _, statement := range reviewexec.DecisionHistorySchemaStatements() {
			fields := strings.Fields(statement)
			name := fields[2]
			if i := strings.IndexByte(name, '('); i >= 0 {
				name = name[:i]
			}
			objects[name] = physicalSchemaObject{strings.ToLower(fields[1]), historyDefinitionSQL(statement)}
		}
		if err = validatePhysicalSchemaObjects(ctx, tx, objects, []string{"review_selection_decision_history", "review_selection_decision_lane"}); err != nil {
			return classifySnapshotCheck(ctx)
		}
		if err = reviewexec.ValidateDecisionHistorySnapshot(ctx, tx); err != nil {
			return classifySnapshotCheck(ctx)
		}
	}
	if versions["review_queue_membership"] > 0 {
		diagnostics.next(validationQueueMembership)
		if err = validateQueueMembershipContent(ctx, tx, versions["review_execution"] > 0); err != nil {
			return classifySnapshotCheck(ctx)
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
	diagnostics.next(validationSelection)
	if versions["review_selection"] > 0 {
		if err = reviewexec.ValidateSelectionSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationScheduling)
	if versions["review_scheduling"] > 0 {
		if err = reviewexec.ValidateSchedulingSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_queue_priority"] > 0 {
		if err = reviews.ValidateQueuePrioritySnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationReviewOrder)
	if versions["review_execution"] >= 7 {
		if err = validateReviewOrderRows(ctx, tx, versions["review_execution"]); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationActivityEvidence)
	if versions["review_evidence"] >= 5 {
		if err := reviewexec.ValidateActivityEvidenceSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["review_hosted_submission_evidence"] > 0 {
		if err := reviewexec.ValidateHostedSubmissionEvidenceSnapshot(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	return checkContext(ctx)
}
func hostedDiscoveryPresent(ctx context.Context, db sqlReader) (bool, error) {
	var present bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_hosted_discovery_state')`).Scan(&present); err != nil {
		return false, classifySnapshotCheck(ctx)
	}
	return present, nil
}

func validateReviewNotificationSchema(ctx context.Context, db sqlReader) error {
	var ddl string
	err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE type='table' AND name='review_pr_followers'`).Scan(&ddl)
	if err != nil || historyDefinitionSQL(ddl) != historyDefinitionSQL(reviews.NotificationSchemaSQL()[0]) {
		return classifySnapshotCheck(ctx)
	}
	return nil
}

func classifySnapshotCheck(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	return invalid()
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

// releasedReference checks a released capture's identifiers without its bytes.
func releasedReference(attempt, captureID, hash string, size int64) bool {
	return attemptID.MatchString(attempt) && digest.MatchString(hash) && captureID == "review_capture_"+hash[:32] && size > 0 && size <= maxHostedCaptureBytes
}

func validateEvidenceReferences(ctx context.Context, db sqlReader, refs map[string]Artifact, released captureReleases, version int) error {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,CASE WHEN length(CAST(body_json AS BLOB))<=2105344 THEN body_json ELSE NULL END,fingerprint FROM review_execution_evidence`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxReviewRows {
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
		if evidence.Recovery != nil && version < 6 {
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
		if !digest.MatchString(fingerprint) || hex.EncodeToString(hash[:]) != fingerprint || !reference(refs, attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes, capture.Hosted != nil) && !(capture.Hosted != nil && releasedReference(attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes) && released.hosted(attempt, capture.CaptureSHA256)) && !(capture.Hosted == nil && releasedCLIReference(attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes) && released.cli(attempt)) {
			return invalid()
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// releasedHostedCaptures lists captures deliberately removed by retention:
// a completed attempt's superseded, non-evidence observation, or any capture of
// a finished attempt released at least the retention period after its last
// transition. Any other release invalidates the snapshot.
func releasedHostedCaptures(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_capture_releases r
JOIN review_hosted_observations o ON o.attempt_id=r.attempt_id AND o.capture_sha256=r.capture_sha256
LEFT JOIN review_execution_attempts a ON a.id=r.attempt_id
LEFT JOIN review_execution_evidence e ON e.attempt_id=r.attempt_id
WHERE NOT COALESCE(`+reviewexec.HostedCaptureReleaseValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// prunedHostedObservations checks every retention marker: a finished attempt
// whose observations up to pruned_through are gone and whose journal resumes at
// the next position. Any other marker invalidates the snapshot.
func prunedHostedObservations(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_observation_prunes p
LEFT JOIN review_execution_attempts a ON a.id=p.attempt_id
WHERE NOT COALESCE(`+reviewexec.HostedObservationPruneValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// releasedUnreadHosted checks that every unread-review release names the
// failed (or later recovered) Hosted operation of its attempt.
func releasedUnreadHosted(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_unread_releases r
LEFT JOIN review_operations o ON o.id=r.operation_id
WHERE NOT COALESCE(`+reviewexec.HostedUnreadReleaseValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// captureReleases answers whether one capture was released, by indexed lookup.
// Release rows grow with review history, so they are never loaded into memory.
type captureReleases struct {
	ctx                   context.Context
	db                    sqlReader
	hostedTable, cliTable bool
}

func (r captureReleases) hosted(attempt, hash string) bool {
	var found bool
	return r.hostedTable && r.db.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_capture_releases WHERE attempt_id=? AND capture_sha256=?)`, attempt, hash).Scan(&found) == nil && found
}

func (r captureReleases) cli(attempt string) bool {
	var found bool
	return r.cliTable && r.db.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM review_cli_capture_releases WHERE attempt_id=?)`, attempt).Scan(&found) == nil && found
}

// releasedCLICaptures checks that every CLI release is valid: a finished
// attempt released at least the retention period after its last transition.
func releasedCLICaptures(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_cli_capture_releases r
LEFT JOIN review_execution_attempts a ON a.id=r.attempt_id
WHERE NOT COALESCE(`+reviewexec.CLICaptureReleaseValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// releasedCLIReference checks a released CLI capture's identifiers without its bytes.
func releasedCLIReference(attempt, captureID, hash string, size int64) bool {
	return attemptID.MatchString(attempt) && digest.MatchString(hash) && captureID == "review_capture_"+hash[:32] && size > 0 && size <= maxCLICaptureBytes
}

func validateObservationReferences(ctx context.Context, db sqlReader, refs map[string]Artifact, released captureReleases) error {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,position,capture_sha256,capture_bytes,CASE WHEN length(CAST(body_json AS BLOB))<=24576 THEN body_json ELSE NULL END FROM review_hosted_observations`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxReviewRows {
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
		if e != nil || string(encoded) != body.String || observation.ID != id || observation.ProjectID != project || observation.AttemptID != attempt || observation.OperationID != operation || observation.Position != position || position < 1 || position > 200 || observation.Input.CaptureSHA256 != hash || observation.Input.CaptureBytes != size || !reference(refs, attempt, observation.Input.CaptureID, hash, size, true) && !(releasedReference(attempt, observation.Input.CaptureID, hash, size) && released.hosted(attempt, hash)) {
			return invalid()
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// Stored DDL omits the final statement delimiter. Otherwise canonical
// definitions must match exactly; inspection never executes an incoming view.
func historyDefinitionSQL(definition string) string {
	return strings.TrimSuffix(strings.TrimSpace(definition), ";")
}

func reviewReservationColumn(name, kind string, notnull, pk int, defaultValue any) bool {
	if name == "execution_ended_at" {
		return kind == "TEXT" && notnull == 1 && pk == 0 && defaultValue == "''"
	}
	expectedKind, expectedPK := "TEXT", 0
	switch name {
	case "provider":
		expectedPK = 1
	case "repository_id":
		expectedKind, expectedPK = "INTEGER", 2
	case "pull_number":
		expectedKind, expectedPK = "INTEGER", 3
	case "action_class":
		expectedPK = 4
	case "account", "attempt_id":
	default:
		return false
	}
	return kind == expectedKind && notnull == 1 && pk == expectedPK && defaultValue == nil
}

// Both integrated and slice lineage shipped a reviews v11. Select the exact
// owning pull table once; independent view/FK/table checks must match the same
// choice. A newer stamp cannot opt out of its required delivery column.
func historyInventoryHasDeliverySelection(ctx context.Context, db sqlReader, version int) (bool, error) {
	if version != 11 {
		return version >= 12, nil
	}
	var definition sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE name='review_pull_versions' AND type='table'`).Scan(&definition); err != nil || !definition.Valid {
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

// The canonical helper is also used by direct current-schema focused tests.
func validateHistoryViews(ctx context.Context, db sqlReader, reviewVersion int, canonicalQueue bool) error {
	return validateHistoryViewsForLayout(ctx, db, reviewVersion, reviewVersion >= 11 && !canonicalQueue, canonicalQueue)
}

func validateHistoryViewsForLayout(ctx context.Context, db sqlReader, reviewVersion int, hasDeliverySelection, canonicalQueue bool) error {
	expected := map[string]string{}
	if reviewVersion >= 4 {
		expected = reviews.HistoryReadViewSQLV6()
		if reviewVersion >= 7 {
			expected = reviews.HistoryReadViewSQLV7()
		}
		if reviewVersion >= 8 {
			expected = reviews.HistoryReadViewSQLV10()
		}
		if hasDeliverySelection {
			expected = reviews.HistoryReadViewSQLV12()
		}
		if reviewVersion >= 13 {
			expected = reviews.HistoryReadViewSQLV13()
		}
		if reviewVersion >= 14 {
			expected = reviews.HistoryReadViewSQL()
		}
	}
	if canonicalQueue {
		expected["review_pulls"] = reviews.CanonicalQueuePullViewSQL()
		expected["review_queue_pulls"] = reviews.CanonicalQueueMembersViewSQL()
	}
	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(name AS BLOB))<=128 THEN name ELSE NULL END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='view' LIMIT ?`, len(expected)+1)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var definition sql.NullString
		if rows.Scan(&name, &definition) != nil || !definition.Valid || seen[name] {
			return invalid()
		}
		want, known := expected[name]
		if !known || historyDefinitionSQL(definition.String) != historyDefinitionSQL(want) {
			return invalid()
		}
		seen[name] = true
	}
	if rows.Err() != nil || len(seen) != len(expected) {
		return invalid()
	}
	return nil
}

type physicalSchemaObject struct{ kind, definition string }

func validateWorkerNameSchema(ctx context.Context, db sqlReader, hasRetirements bool) error {
	definitions := core.WorkerSchemaV6SQL()
	objects := map[string]physicalSchemaObject{
		"workers":              {"table", historyDefinitionSQL(definitions[0])},
		"workers_project_name": {"index", historyDefinitionSQL(definitions[1])},
	}
	if err := validatePhysicalSchemaObjects(ctx, db, objects, []string{"workers"}); err != nil {
		if contextErr := checkContext(ctx); contextErr != nil {
			return contextErr
		}
		return err
	}
	// The lookup index is not unique: retired IDs may retain the name.
	query := `SELECT EXISTS(SELECT 1 FROM workers w`
	if hasRetirements {
		query += ` WHERE NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)`
	}
	query += ` GROUP BY w.project_id,w.name HAVING count(*)>1)`
	var duplicates bool
	if err := db.QueryRowContext(ctx, query).Scan(&duplicates); err != nil || duplicates {
		if contextErr := checkContext(ctx); contextErr != nil {
			return contextErr
		}
		return invalid()
	}
	return nil
}

// Exact canonical DDL binds CHECK, PK, UNIQUE, default and partial-index
// semantics in addition to the independent column/FK inventory below.
func validateHistoryPhysicalSchema(ctx context.Context, db sqlReader, version int, hasHostedDiscovery, hasSnapshotReferenceIndexes, canonicalQueue bool) error {
	return validateHistoryPhysicalSchemaForLayout(ctx, db, version, hasHostedDiscovery, hasSnapshotReferenceIndexes, version >= 11 && !canonicalQueue, canonicalQueue)
}

func validateHistoryPhysicalSchemaForLayout(ctx context.Context, db sqlReader, version int, hasHostedDiscovery, hasSnapshotReferenceIndexes, hasDeliverySelection, canonicalQueue bool) error {
	expected := map[string]physicalSchemaObject{}
	var names []string
	definitions := reviews.HistorySchemaSQLV6()
	if version >= 7 {
		definitions = reviews.HistorySchemaSQLV7()
	}
	if version >= 8 {
		definitions = reviews.HistorySchemaSQLV10()
	}
	if hasDeliverySelection {
		definitions = reviews.HistorySchemaSQLV12()
	}
	if version >= 13 {
		definitions = reviews.HistorySchemaSQLV13()
	}
	expectedTables, expectedObjects := 13, 22
	if version >= 14 {
		definitions = reviews.HistorySchemaSQL()
	}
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
	if version >= 11 || version == 10 && hasHostedDiscovery {
		definitions = append(definitions, reviews.ExternalHostedSchemaSQL()...)
		expectedTables, expectedObjects = 17, 29
	}
	if version >= 14 {
		expectedTables, expectedObjects = expectedTables+1, expectedObjects+1 // review_finding_texts
	}
	if hasSnapshotReferenceIndexes {
		definitions = append(definitions, reviews.SnapshotReferenceIndexSchemaSQL()...)
		expectedObjects += 12
	}
	for _, definition := range definitions {
		if canonicalQueue && strings.HasPrefix(definition, "CREATE TABLE review_pull_versions ") {
			definition = reviews.CanonicalQueuePullVersionTableSQL()
		}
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

// Reviews versions two and three contain exact revision triggers; comparison
// and route-policy domains additionally own exact invalidation/retention triggers.
// Exact text and table binding are required; inspection never executes custom
// trigger programs, and restore must reject them before rotating credentials.
func validateTriggers(ctx context.Context, db sqlReader, baseVersion, reviewVersion, comparisonVersion, routePolicyVersion, adoptionVersion, applicabilityVersion, evidenceVersion, inboxVersion int) error {
	expected := map[string]string{}
	expectedTables := map[string]string{}
	if reviewVersion >= 2 && reviewVersion <= 3 {
		expected["review_runs_snapshot_revision_insert"] = "CREATE TRIGGER review_runs_snapshot_revision_insert BEFORE INSERT ON review_runs WHEN NEW.snapshot_revision IS NOT (SELECT revision FROM review_snapshots WHERE project_id=NEW.project_id AND snapshot_id=NEW.snapshot_id) BEGIN SELECT RAISE(ABORT,'invalid review snapshot revision'); END"
		expected["review_runs_snapshot_revision_update"] = "CREATE TRIGGER review_runs_snapshot_revision_update BEFORE UPDATE OF project_id,snapshot_id,snapshot_revision ON review_runs WHEN NEW.snapshot_revision IS NOT (SELECT revision FROM review_snapshots WHERE project_id=NEW.project_id AND snapshot_id=NEW.snapshot_id) BEGIN SELECT RAISE(ABORT,'invalid review snapshot revision'); END"
		for name := range expected {
			expectedTables[name] = "review_runs"
		}
	}
	var nativeDefinitions []string
	if baseVersion == 4 {
		nativeDefinitions = append(nativeDefinitions, core.ConnectorCredentialV4SchemaSQL()...)
	} else if baseVersion == 5 || baseVersion == 6 {
		nativeDefinitions = append(nativeDefinitions, core.ConnectorCredentialV5SchemaSQL()...)
	} else if baseVersion >= 7 {
		nativeDefinitions = append(nativeDefinitions, core.ConnectorCredentialSchemaSQL()...)
	}
	if evidenceVersion >= 6 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.CLIEvidenceRecoverySchemaSQL()...)
	}
	if comparisonVersion > 0 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.ComparisonSchemaSQL()...)
	}
	if routePolicyVersion > 0 {
		if routePolicyVersion == 1 {
			nativeDefinitions = append(nativeDefinitions, reviewexec.RoutePolicyV1SchemaSQL()...)
		} else {
			nativeDefinitions = append(nativeDefinitions, reviewexec.RoutePolicySchemaSQL()...)
		}
	}
	if adoptionVersion == 1 {
		nativeDefinitions = append(nativeDefinitions, adoptionholds.SchemaV1SQL()...)
	} else if adoptionVersion > 1 {
		nativeDefinitions = append(nativeDefinitions, adoptionholds.SchemaSQL()...)
	}
	if applicabilityVersion > 0 {
		nativeDefinitions = append(nativeDefinitions, reviewexec.ApplicabilitySchemaSQL()...)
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
		if !known || table != expectedTables[name] || want != historyDefinitionSQL(definition.String) {
			return invalid()
		}
		count++
	}
	if rows.Err() != nil || count != len(expected) {
		return invalid()
	}
	return nil
}

// Bind every comparison table/index detail to the frozen owning DDL, including
// primary keys, defaults and both scoped comparison indexes.
func validateComparisonPhysicalSchema(ctx context.Context, db sqlReader) error {
	return validateDomainPhysicalSchema(ctx, db, reviewexec.ComparisonSchemaSQL(), "review_comparison_proofs")
}

// Retained applicability is optional, but its immutable rows and target lookup
// must use exactly the owning schema rather than a weaker names-only shape.
func validateApplicabilityPhysicalSchema(ctx context.Context, db sqlReader) error {
	type object struct{ kind, definition string }
	expected := map[string]object{}
	for _, statement := range reviewexec.ApplicabilitySchemaSQL() {
		fields := strings.Fields(statement)
		if len(fields) < 4 {
			return invalid()
		}
		if fields[1] == "TABLE" || fields[1] == "INDEX" {
			name, _, _ := strings.Cut(fields[2], "(")
			expected[name] = object{strings.ToLower(fields[1]), historyDefinitionSQL(statement)}
		}
	}
	if len(expected) != 2 {
		return invalid()
	}
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name ELSE NULL END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE tbl_name='review_applicability' AND (type='table' OR (type='index' AND sql IS NOT NULL)) LIMIT 3`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind, name string
		var definition sql.NullString
		if rows.Scan(&kind, &name, &definition) != nil || !definition.Valid || seen[name] {
			return invalid()
		}
		want, known := expected[name]
		if !known || kind != want.kind || historyDefinitionSQL(definition.String) != want.definition {
			return invalid()
		}
		seen[name] = true
	}
	if rows.Err() != nil || len(seen) != len(expected) {
		return invalid()
	}
	return nil
}

// These derived tables are optional for supported predecessors. When present,
// every table/index detail must match their owning canonical definitions.
func validateRoutePolicyPhysicalSchema(ctx context.Context, db sqlReader, version int) error {
	definitions := reviewexec.RoutePolicySchemaSQL()
	if version == 1 {
		definitions = reviewexec.RoutePolicyV1SchemaSQL()
	}
	return validateDomainPhysicalSchema(ctx, db, definitions, "review_route_policy_facts", "review_route_policy_invalidations")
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
	"instance_health_settings":          {canonicalFK("projects", "operations_home_project_id", "id", "NO ACTION")},
	"instance_operators":                {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"review_active_queue_versions":      {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_active_queue_positions":     {canonicalFK("review_active_queue_versions", "project_id,version_id", "project_id,id", "CASCADE")},
	"review_active_queue_snapshots":     {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE"), canonicalFK("review_active_queue_versions", "project_id,version_id", "project_id,id", "NO ACTION")},
	"oauth_grants":                      {canonicalFK("oauth_clients", "client_id", "client_id", "NO ACTION"), canonicalFK("credentials", "credential_id", "id", "NO ACTION")},
	"oauth_access_tokens":               {canonicalFK("oauth_grants", "grant_id", "id", "NO ACTION")},
	"connector_event_subscriptions":     {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("credentials", "credential_id", "id", "NO ACTION")},
	"review_hosted_submission_evidence": {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},

	"project_roles":                     {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"project_role_history":              {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"review_pr_followers":               {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"review_queue_priority":             {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_capture_releases":    {canonicalFK("review_hosted_observations", "attempt_id,capture_sha256", "attempt_id,capture_sha256", "NO ACTION")},
	"review_cli_capture_releases":       {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_hosted_unread_releases":     {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_hosted_observation_prunes":  {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_hosted_reply_waits":         {canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_scheduling":                 {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_pull_scheduling":            {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_automatic_selections":       {canonicalFK("review_selections", "selection_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"worker_retirements":                {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"project_archives":                  {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"project_watched_branches":          {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"credential_labels":                 {canonicalFK("credentials", "credential_id", "id", "NO ACTION")},
	"connector_worker_grants":           {canonicalFK("grants", "credential_id,project_id", "credential_id,project_id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"job_blockers":                      {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE"), canonicalFK("jobs", "project_id,blocker_job_id", "project_id,id", "CASCADE")},
	"job_progress":                      {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"worker_launches":                   {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"worker_role_briefs":                {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"worker_host_wake_claims":           {canonicalFK("worker_wake_locations", "project_id,worker_id", "project_id,worker_id", "CASCADE")},
	"worker_wake_locations":             {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"job_progress_history":              {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"project_handles":                   {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"job_summaries":                     {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_summary_history":               {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"review_adoption_sources":           {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_adoption_imports":           {canonicalFK("review_adoption_sources", "project_id,namespace", "project_id,namespace", "NO ACTION")},
	"review_adoption_obligations":       {canonicalFK("review_adoption_imports", "project_id,namespace,source_revision", "project_id,namespace,revision", "NO ACTION")},
	"review_adoption_targets":           {canonicalFK("review_adoption_obligations", "obligation_id,project_id", "id,project_id", "NO ACTION")},
	"review_adoption_resolutions":       {canonicalFK("review_adoption_obligations", "obligation_id", "id", "NO ACTION")},
	"review_adoption_retargets":         {canonicalFK("review_adoption_obligations", "obligation_id", "id", "NO ACTION")},
	"review_front_frames":               {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION")},
	"review_intent_rebindings":          {canonicalFK("review_operations", "successor_operation_id", "id", "NO ACTION"), canonicalFK("review_operations", "predecessor_operation_id", "id", "NO ACTION"), canonicalFK("review_operations", "root_operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_selection_decision_history": {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_selections":                 {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_policy_config", "project_id,policy_revision", "project_id,revision", "NO ACTION")},
	"review_round_adoptions":            {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,grant_revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_controls":             {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,grant_revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_changes":              {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_round_operation_bindings":   {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,grant_revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_completions":          {canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION"), canonicalFK("review_round_operation_bindings", "operation_id,project_id,pull_number,channel,epoch", "operation_id,project_id,pull_number,channel,epoch", "NO ACTION")},
	"review_round_external_credits":     {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_changes", "project_id,pull_number,channel,revision,epoch", "project_id,pull_number,channel,revision,epoch", "NO ACTION")},
	"review_round_external_members":     {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_round_external_credits", "batch_id", "batch_id", "NO ACTION")},
	"coordination_import_messages":      {canonicalFK("inbox_messages", "project_id,message_id", "project_id,id", "NO ACTION"), canonicalFK("inbox_conversations", "project_id,conversation_id", "project_id,id", "NO ACTION"), canonicalFK("coordination_import_batches", "project_id,import_revision", "project_id,revision", "NO ACTION")},
	"coordination_import_state":         {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"coordination_import_records":       {canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION"), canonicalFK("coordination_import_batches", "project_id,import_revision", "project_id,revision", "NO ACTION")},
	"coordination_import_batches":       {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"history_collections":               {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"history_collection_pages":          {canonicalFK("history_collections", "project_id,collection_id", "project_id,id", "NO ACTION")},
	"history_collection_seen":           {canonicalFK("history_collection_pages", "project_id,collection_id,page_id", "project_id,collection_id,id", "NO ACTION")},
	"review_route_policy_facts":         {canonicalFK("review_finding_routes", "route_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_route_policy_invalidations": {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_comparison_proofs":          {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_applicability":              {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION")},
	"project_publications":              {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"public_project_snapshots":          {canonicalFK("project_publications", "project_id", "project_id", "CASCADE")},
	"project_presentations":             {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"project_presentation_history":      {canonicalFK("project_presentations", "project_id", "project_id", "CASCADE")},
	"project_map_entries":               {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"project_map_entry_history":         {canonicalFK("project_map_entries", "project_id,entry_id", "project_id,id", "CASCADE")},
	"job_workstreams":                   {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE"), canonicalFK("project_map_entries", "project_id,workstream_id", "project_id,id", "NO ACTION")},
	"job_workstream_history":            {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE"), canonicalFK("project_map_entries", "project_id,workstream_id", "project_id,id", "NO ACTION")},
	"project_map_import_sources":        {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"project_map_import_history":        {canonicalFK("project_map_import_sources", "project_id,source_key", "project_id,source_key", "CASCADE")},
	"project_map_import_identities":     {canonicalFK("project_map_import_sources", "project_id,source_key", "project_id,source_key", "CASCADE"), canonicalFK("project_map_entries", "project_id,entry_id", "project_id,id", "CASCADE")},
	"project_map_import_approvals":      {canonicalFK("project_map_import_identities", "project_id,source_key,item_key", "project_id,source_key,item_key", "CASCADE"), canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION"), canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "NO ACTION")},
	"project_map_import_membership":     {canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE")},
	"tracking_milestones":               {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"tracking_milestone_history":        {canonicalFK("tracking_milestones", "project_id,milestone_key", "project_id,key", "CASCADE")},
	"tracking_items":                    {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("tracking_milestones", "project_id,milestone_key", "project_id,key", "NO ACTION"), canonicalFK("tracking_items", "project_id,parent_key", "project_id,key", "NO ACTION")},
	"tracking_item_history":             {canonicalFK("tracking_items", "project_id,item_key", "project_id,key", "CASCADE")},
	"tracking_item_links":               {canonicalFK("tracking_items", "project_id,item_key", "project_id,key", "CASCADE")},
	"project_map_import_items":          {canonicalFK("project_map_import_sources", "project_id,source_key", "project_id,source_key", "CASCADE"), canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION"), canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "NO ACTION")},

	"notes":                           {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"note_revisions":                  {canonicalFK("notes", "project_id,note_id", "project_id,id", "CASCADE"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"worker_pause_state":              {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"worker_pause_history":            {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"worker_primary_jobs":             {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"worker_primary_job_history":      {canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION"), canonicalFK("jobs", "project_id,job_id", "project_id,id", "NO ACTION")},
	"job_updates":                     {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_checklists":                  {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_checklist_history":           {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"restore_history":                 {},
	"workers":                         {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"connector_credentials":           {canonicalFK("credentials", "credential_id", "id", "NO ACTION"), canonicalFK("grants", "credential_id,project_id", "credential_id,project_id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"grants":                          {canonicalFK("credentials", "credential_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"events":                          {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"jobs":                            {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"job_history":                     {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"job_checkpoints":                 {canonicalFK("jobs", "project_id,job_id", "project_id,id", "CASCADE")},
	"inbox_conversations":             {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("inbox_messages", "project_id,root_message_id", "project_id,id", "NO ACTION")},
	"inbox_messages":                  {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("inbox_conversations", "project_id,conversation_id", "project_id,id", "NO ACTION"), canonicalFK("workers", "project_id,sender_worker_id", "project_id,id", "NO ACTION"), canonicalFK("workers", "project_id,recipient_worker_id", "project_id,id", "NO ACTION"), canonicalFK("inbox_messages", "project_id,reply_to_message_id", "project_id,id", "NO ACTION")},
	"inbox_attention":                 {canonicalFK("inbox_messages", "project_id,message_id", "project_id,id", "NO ACTION")},
	"inbox_recipient_state":           {canonicalFK("inbox_messages", "project_id,message_id", "project_id,id", "NO ACTION"), canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")},
	"review_snapshots":                {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_workspace":                {canonicalFK("projects", "project_id", "id", "CASCADE"), canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "NO ACTION")},
	"review_queue_versions":           {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_queue_snapshots":          {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE"), canonicalFK("review_queue_versions", "project_id,queue_version", "project_id,id", "NO ACTION")},
	"review_pulls":                    {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE")},
	"review_runs":                     {canonicalFK("review_pulls", "project_id,snapshot_id,pull_number", "project_id,snapshot_id,number", "CASCADE")},
	"review_findings":                 {canonicalFK("review_runs", "project_id,snapshot_id,pull_number,run_id", "project_id,snapshot_id,pull_number,id", "CASCADE")},
	"review_attempts":                 {canonicalFK("review_pulls", "project_id,snapshot_id,pull_number", "project_id,snapshot_id,number", "CASCADE")},
	"review_retired_pulls":            {canonicalFK("review_snapshots", "project_id,snapshot_id", "project_id,snapshot_id", "CASCADE")},
	"review_pull_versions":            {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_run_versions":             {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_finding_versions":         {canonicalFK("review_run_versions", "project_id,run_id,run_version_revision,pull_number", "project_id,id,version_revision,pull_number", "NO ACTION")},
	"review_attempt_versions":         {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_retired_versions":         {canonicalFK("review_snapshots", "project_id,version_revision", "project_id,revision", "NO ACTION")},
	"review_pull_memberships":         {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_pull_versions", "project_id,number,version_revision", "project_id,number,version_revision", "NO ACTION")},
	"review_run_memberships":          {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_run_versions", "project_id,id,version_revision,pull_number", "project_id,id,version_revision,pull_number", "NO ACTION")},
	"review_attempt_memberships":      {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_attempt_versions", "project_id,source,source_attempt_id,version_revision,pull_number", "project_id,source,source_attempt_id,version_revision,pull_number", "NO ACTION")},
	"review_retired_memberships":      {canonicalFK("review_snapshots", "project_id,start_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_snapshots", "project_id,end_revision", "project_id,revision", "NO ACTION"), canonicalFK("review_retired_versions", "project_id,number,version_revision", "project_id,number,version_revision", "NO ACTION")},
	"review_current_pulls":            {canonicalFK("review_pull_memberships", "project_id,number,start_revision,position", "project_id,number,start_revision,position", "NO ACTION")},
	"review_activity_current":         {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_activity_undated":         {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_current_runs":             {canonicalFK("review_run_memberships", "project_id,id,start_revision,pull_number,run_order", "project_id,id,start_revision,pull_number,run_order", "NO ACTION")},
	"review_current_attempts":         {canonicalFK("review_attempt_memberships", "project_id,source,source_attempt_id,start_revision,pull_number,position", "project_id,source,source_attempt_id,start_revision,pull_number,position", "NO ACTION")},
	"review_current_retired":          {canonicalFK("review_retired_memberships", "project_id,number,start_revision,position", "project_id,number,start_revision,position", "NO ACTION")},
	"review_hosted_discovery_state":   {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_hosted_request_times":     {canonicalFK("projects", "project_id", "id", "CASCADE")},
	"review_current_totals":           {canonicalFK("review_current_pulls", "project_id,pull_number", "project_id,number", "CASCADE")},
	"review_current_attempt_order":    {canonicalFK("review_current_attempts", "project_id,source,source_attempt_id", "project_id,source,source_attempt_id", "CASCADE")},
	"review_current_run_order":        {canonicalFK("review_current_runs", "project_id,id", "project_id,id", "CASCADE")},
	"review_policy_config":            {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_execution_config":         {canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_operations":               {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION")},
	"review_execution_attempts":       {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_continuations":     {canonicalFK("review_execution_attempts", "root_attempt", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_operations", "root_operation", "id", "NO ACTION"), canonicalFK("review_selections", "child_selection", "id", "NO ACTION"), canonicalFK("review_operations", "child_operation", "id", "NO ACTION")},
	"review_source_retries":           {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_operation_waits":          {canonicalFK("review_operations", "operation_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "baseline_attempt_id", "id", "NO ACTION")},
	"review_execution_reservations":   {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_execution_transitions":    {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_cli_preflight":            {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_preflight":         {canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_hosted_allowance_queries": {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_cli_evidence_recovery":    {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION")},
	"review_execution_evidence":       {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_activity_evidence":        {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION")},
	"review_hosted_observations":      {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_attempts", "attempt_id", "id", "NO ACTION"), canonicalFK("review_operations", "operation_id", "id", "NO ACTION")},
	"review_adjudication_state":       {canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_adjudication_changes":     {canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_finding_routes":           {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "source_evidence_id", "id", "NO ACTION")},
	"review_finding_route_revisions":  {canonicalFK("review_finding_routes", "route_id", "id", "NO ACTION"), canonicalFK("projects", "project_id", "id", "NO ACTION")},
	"review_source_refreshes":         {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_config", "project_id,configuration_revision", "project_id,revision", "NO ACTION")},
	"review_checkpoint_publications":  {canonicalFK("projects", "project_id", "id", "NO ACTION"), canonicalFK("review_execution_evidence", "evidence_id", "id", "NO ACTION")},
	"review_checkpoint_revisions":     {canonicalFK("review_checkpoint_publications", "publication_id", "id", "NO ACTION")},
	"review_checkpoint_intents":       {canonicalFK("review_checkpoint_publications", "publication_id", "id", "NO ACTION")},

	"project_map_import_approval_history": {canonicalFK("project_map_import_history", "project_id,source_key,source_revision", "project_id,source_key,revision", "CASCADE"), canonicalFK("project_map_entry_history", "project_id,entry_id,entry_revision", "project_id,entry_id,revision", "NO ACTION")},
}

func validateForeignKeys(ctx context.Context, db sqlReader, table string) error {
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_list("`+table+`")`)
	if err != nil {
		return invalid()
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
		groups[id][seq] = component{parent, from.String, to.String, update, onDelete, match}
	}
	if rows.Err() != nil {
		return invalid()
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
	if table == "review_finding_versions" {
		var split bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_finding_texts')`).Scan(&split); err != nil {
			return invalid()
		}
		if split {
			expected[canonicalFK("review_finding_texts", "project_id,run_id,source_finding_id,text_revision", "project_id,run_id,source_finding_id,text_revision", "NO ACTION")]++
		}
	}
	for _, key := range canonicalForeignKeys[table] {
		expected[key]++
	}
	if table == "connector_credentials" {
		// Base v7 bindings may name every worker ("*"), so they no longer
		// reference workers; their worker rows are checked in validateSchema.
		var base int
		if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&base); err != nil {
			return invalid()
		}
		if base >= 7 {
			expected[canonicalFK("workers", "project_id,worker_id", "project_id,id", "NO ACTION")]--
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

// Message provenance is the additive coordination-import v2 table. Compare its
// exact owning declaration, including deferred batch linkage, before reads.
func validateCoordinationMessagesPhysicalSchema(ctx context.Context, db sqlReader) error {
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE tbl_name='coordination_import_messages' AND sql IS NOT NULL LIMIT 2`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var kind, name, definition string
		if rows.Scan(&kind, &name, &definition) != nil || kind != "table" || name != "coordination_import_messages" || historyDefinitionSQL(definition) != historyDefinitionSQL(coordimport.MessageSchemaSQL()) {
			return invalid()
		}
		count++
	}
	if rows.Err() != nil || count != 1 {
		return invalid()
	}
	return nil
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

// Jobs v10 owns exactly this index. Earlier layouts are inspected and
// restored unchanged, without installing the index during backup operations.
func validateJobsWorkerStatusIndex(ctx context.Context, db sqlReader, version int) error {
	var table, kind string
	var definition sql.NullString
	err := db.QueryRowContext(ctx, `SELECT tbl_name,type,CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema WHERE name='jobs_project_worker_status_order'`).Scan(&table, &kind, &definition)
	if ctx.Err() != nil {
		return unavailable()
	}
	if version < 10 && errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || version < 10 || table != "jobs" || kind != "index" || !definition.Valid || historyDefinitionSQL(definition.String) != historyDefinitionSQL(jobs.WorkerStatusIndexSQL) {
		return invalid()
	}
	return nil
}

func workerRetirementColumn(column, kind string, notnull, pk int, defaultValue any) bool {
	expectedPK := 0
	switch column {
	case "project_id":
		expectedPK = 1
	case "worker_id":
		expectedPK = 2
	case "retired_at", "actor_id":
	default:
		return false
	}
	return kind == "TEXT" && notnull == 1 && pk == expectedPK && defaultValue == nil
}

// Bind optional scheduling controls and attribution to their owning declarations.
// Inspection never executes or repairs schema supplied by a bundle.
func validateSchedulingPhysicalSchema(ctx context.Context, db sqlReader, version int) error {
	expected := map[string]physicalSchemaObject{}
	statements := reviewexec.SchedulingSchemaSQL()
	if version >= 2 {
		statements = reviewexec.SchedulingSchemaV2SQL()
	}
	for _, statement := range statements {
		fields := strings.Fields(statement)
		if len(fields) < 4 || fields[0] != "CREATE" || fields[1] != "TABLE" && fields[1] != "INDEX" {
			return invalid()
		}
		name, _, _ := strings.Cut(fields[2], "(")
		expected[name] = physicalSchemaObject{strings.ToLower(fields[1]), historyDefinitionSQL(statement)}
	}
	return validatePhysicalSchemaObjects(ctx, db, expected, []string{"review_scheduling", "review_pull_scheduling", "review_automatic_selections"})
}

// Query only explicitly owned tables, bounding the read to detect one extra
// physical object without trusting the incoming database schema.
func validatePhysicalSchemaObjects(ctx context.Context, db sqlReader, expected map[string]physicalSchemaObject, names []string) error {
	if len(expected) == 0 || len(names) == 0 {
		return invalid()
	}
	placeholders := make([]string, len(names))
	args := make([]any, len(names))
	for i, name := range names {
		placeholders[i] = "?"
		args[i] = name
	}
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name ELSE NULL END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql ELSE NULL END FROM sqlite_schema WHERE (type='table' OR (type='index' AND sql IS NOT NULL)) AND tbl_name IN (`+strings.Join(placeholders, ",")+`) LIMIT `+strconv.Itoa(len(expected)+1), args...)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind, name string
		var definition sql.NullString
		if rows.Scan(&kind, &name, &definition) != nil || !definition.Valid || seen[name] {
			return invalid()
		}
		want, known := expected[name]
		if !known || kind != want.kind || historyDefinitionSQL(definition.String) != want.definition {
			return invalid()
		}
		seen[name] = true
	}
	if rows.Err() != nil || len(seen) != len(expected) {
		return invalid()
	}
	return nil
}

// Statements are repository-owned canonical SQL, never incoming bundle SQL.
// Triggers have their own exact-definition validator; only physical tables and
// explicit indexes belong to this inventory.
func validateDomainPhysicalSchema(ctx context.Context, db sqlReader, statements []string, names ...string) error {
	expected := map[string]physicalSchemaObject{}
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
	}
	if len(seenTables) != len(tables) {
		return invalid()
	}
	return validatePhysicalSchemaObjects(ctx, db, expected, names)
}

func validateInboxAttentionObservationIndex(ctx context.Context, db sqlReader, version int) error {
	var definition sql.NullString
	err := db.QueryRowContext(ctx, `SELECT CASE WHEN type='index' AND tbl_name='events'
 AND length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema WHERE name='inbox_attention_observed_snapshot'`).Scan(&definition)
	if version < 2 && errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || version < 2 || !definition.Valid || historyDefinitionSQL(definition.String) != historyDefinitionSQL(inbox.AttentionObservationIndexSQL) {
		return invalid()
	}
	return nil
}

// Keep administration validation queryable for cancellation and bounded-read proof.
func validateAdministrationContent(ctx context.Context, db sqlReader, versions map[string]int) error {
	if versions["worker_retirements"] > 0 {
		if err := core.ValidateWorkerRetirementsSnapshot(ctx, db); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	if versions["project_management"] > 0 {
		var bad int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM grants WHERE typeof(can_manage)<>'integer' OR can_manage NOT IN (0,1) OR (can_manage=1 AND (can_read<>1 OR can_write<>1))`).Scan(&bad); err != nil || bad != 0 {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	return nil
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

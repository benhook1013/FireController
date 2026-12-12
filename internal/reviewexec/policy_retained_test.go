package reviewexec

import (
	"testing"
)

func TestPolicyChannelPauseMigrationRollsBack(t *testing.T) {
	f := newAttemptFixture(t)
	legacy := `{"required_channels":["cli"],"paused_channels":[],"max_review_files":0}`
	admissionSQL(t, f, `UPDATE review_policy_config SET body_json=? WHERE project_id=?`, legacy, attemptProject)
	admissionSQL(t, f, `UPDATE metadata SET value='1' WHERE key='schema:review_policy'`)
	admissionSQL(t, f, `CREATE TRIGGER policy_migration_fail BEFORE INSERT ON events WHEN NEW.actor_id='system_review_channel_pause_removal' BEGIN SELECT RAISE(ABORT,'injected'); END`)
	before := policyState(t, f)
	if EnsurePolicySchema(t.Context(), f.store) == nil || policyState(t, f) != before {
		t.Fatal("failed migration changed history")
	}
	var version string
	_ = f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_policy'`).Scan(&version)
	if version != "1" {
		t.Fatal(version)
	}
}

package reviewexec

import "testing"

func TestCIWatchFailedJobRowsAddNamesAndLinksOnlyOnOptIn(t *testing.T) {
	rows := []CIWatchFailedJob{{WorkflowID: 1, RunID: 47465401465, RunAttempt: 1, JobID: 145500922123, CheckRunID: 9, GateCheckRunID: 8, Name: "game-session-service (3)"}}
	plain := ciWatchFailedJobRows(rows, CIWatchTarget{IncludeFailedTests: true}, "benhook1013/FireMUD")
	if plain[0].Name != "" || plain[0].URL != "" {
		t.Fatalf("strict callers got new fields: %+v", plain[0])
	}
	got := ciWatchFailedJobRows(rows, CIWatchTarget{IncludeFailedJobs: true}, "benhook1013/FireMUD")
	if got[0].Name != "game-session-service (3)" || got[0].URL != "https://github.com/benhook1013/FireMUD/actions/runs/47465401465/job/145500922123" {
		t.Fatalf("job row = %+v", got[0])
	}
	if bad := ciWatchFailedJobRows(rows, CIWatchTarget{IncludeFailedJobs: true}, "../x"); bad[0].URL != "" {
		t.Fatalf("unsafe repository produced a link: %q", bad[0].URL)
	}
	if rows[0].Name != "game-session-service (3)" {
		t.Fatal("rows were changed in place")
	}
}

package reviewprovider

import (
	"testing"
	"time"
)

func addRetainedAttemptCheck(f *ciAssessmentFixture, conclusion string) {
	old := f.Inventory.Checks[0]
	old.ID = 301 // The historical ID is deliberately higher than the current ID.
	old.Status, old.Conclusion = "completed", conclusion
	old.CompletedAt = f.Inventory.ObservedAt.Add(-time.Hour)
	old.StartedAt = old.CompletedAt.Add(-time.Minute)
	f.Inventory.Checks = append(f.Inventory.Checks, old)
}

func TestAssessRequiredCISameSuiteRerunUsesExactCurrentAttempt(t *testing.T) {
	for _, test := range []struct{ currentStatus, currentConclusion, oldConclusion, want string }{
		{"completed", "success", "failure", "satisfied"},
		{"completed", "failure", "success", "failed"},
		{"queued", "", "success", "pending"},
	} {
		for _, reverse := range []bool{false, true} {
			f := requiredCIFixture()
			setCIJobState(&f, test.currentStatus, test.currentConclusion)
			addRetainedAttemptCheck(&f, test.oldConclusion)
			if reverse {
				f.Inventory.Checks[0], f.Inventory.Checks[1] = f.Inventory.Checks[1], f.Inventory.Checks[0]
			}
			before := string(fixtureJSON(t, f))
			got, err := f.assess()
			if err != nil || got.State != test.want || len(got.Checks) != 1 || got.Checks[0].CheckRunID != 300 || got.Checks[0].RunID != 80 || got.Checks[0].RunAttempt != 2 {
				t.Fatal("retained same-suite attempt replaced exact current job", test, reverse, got, err)
			}
			if string(fixtureJSON(t, f)) != before {
				t.Fatal("selection rewrote retained attempt facts")
			}
		}
	}
}

func TestAssessRequiredCISameSuiteRerunCannotGuessMissingOrAmbiguousCurrentness(t *testing.T) {
	cases := map[string]func(*ciAssessmentFixture){
		"missing current jobs":       func(f *ciAssessmentFixture) { f.Attempts[0].Jobs = []ActionsJob{} },
		"unproven current attempt":   func(f *ciAssessmentFixture) { f.Attempts[0].State = "unproven"; f.Attempts[0].Jobs = []ActionsJob{} },
		"first attempt duplicates":   func(f *ciAssessmentFixture) { f.Actions.Runs[0].RunAttempt = 1; f.Attempts[0].RunAttempt = 1 },
		"unknown historical suite":   func(f *ciAssessmentFixture) { f.Inventory.Checks[1].SuiteID = 999 },
		"unrestricted different app": func(f *ciAssessmentFixture) { f.Authority.Checks[0].AppID = 0; f.Inventory.Checks[1].AppID = 401 },
		"unmatched pending check": func(f *ciAssessmentFixture) {
			f.Inventory.Checks[1].Status = "queued"
			f.Inventory.Checks[1].Conclusion = ""
			f.Inventory.Checks[1].CompletedAt = time.Time{}
		},
		"current job changed": func(f *ciAssessmentFixture) { f.Attempts[0].Jobs[0].Conclusion = "failure" },
		"two current matching jobs": func(f *ciAssessmentFixture) {
			job := f.Attempts[0].Jobs[0]
			job.ID = 501
			job.CheckRunID = 301
			job.Conclusion = "failure"
			f.Attempts[0].Jobs = append(f.Attempts[0].Jobs, job)
		},
		"manual workflow event": func(f *ciAssessmentFixture) {
			f.Actions.Runs[0].Event = "workflow_dispatch"
			f.Attempts[0].Event = "workflow_dispatch"
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			f := requiredCIFixture()
			addRetainedAttemptCheck(&f, "failure")
			edit(&f)
			got, err := f.assess()
			if err != nil || got.State != "unproven" {
				t.Fatal("rerun selection weakened current evidence guard", got, err)
			}
		})
	}
}

// Both runs belong to the same exact observed commit. The API's pull_request
// event cannot tell whether the current successful check ran source validation
// or only preserved a result from a metadata edit.
func TestAssessRequiredCIAmbiguousLateCrossRunRerun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		editOlder  func(*ActionsHeadRun)
		editNewest func(*ciAssessmentFixture)
		want       string
	}{
		{"pending rerun", func(r *ActionsHeadRun) { r.Status, r.Conclusion = "queued", "" }, nil, "unproven"},
		{"failed rerun", func(r *ActionsHeadRun) { r.Conclusion = "failure" }, nil, "unproven"},
		{"second precision tie", func(r *ActionsHeadRun) {
			r.Conclusion = "failure"
			r.UpdatedAt = requiredCIFixture().Actions.Runs[0].CreatedAt
		}, nil, "unproven"},
		{"older first attempt", func(r *ActionsHeadRun) { r.RunAttempt, r.Conclusion = 1, "failure" }, nil, "satisfied"},
		{"different workflow", func(r *ActionsHeadRun) { r.WorkflowID++; r.Conclusion = "failure" }, nil, "satisfied"},
		{"non-PR event", func(r *ActionsHeadRun) { r.Event, r.Conclusion = "push", "failure" }, nil, "satisfied"},
		{"settled before later run", func(r *ActionsHeadRun) {
			r.Conclusion = "failure"
			r.UpdatedAt = requiredCIFixture().Actions.Runs[0].CreatedAt.Add(-time.Second)
		}, nil, "satisfied"},
		{"older successful rerun", func(*ActionsHeadRun) {}, nil, "satisfied"},
		{"newest gate already failed", func(r *ActionsHeadRun) { r.Conclusion = "failure" }, func(f *ciAssessmentFixture) {
			setCIJobState(f, "completed", "failure")
		}, "failed"},
		{"newest gate already pending", func(r *ActionsHeadRun) { r.Conclusion = "failure" }, func(f *ciAssessmentFixture) {
			setCIJobState(f, "queued", "")
		}, "pending"},
		{"legacy successful status cannot override", func(r *ActionsHeadRun) { r.Conclusion = "failure" }, func(f *ciAssessmentFixture) {
			addCIStatus(f, 60, "success")
		}, "unproven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := requiredCIFixture()
			older := f.Actions.Runs[0]
			older.ID, older.CheckSuiteID, older.RunNumber, older.RunAttempt = 70, 89, 11, 2
			older.CreatedAt = older.CreatedAt.Add(-time.Hour)
			tc.editOlder(&older)
			f.Actions.Runs = append(f.Actions.Runs, older)
			if tc.editNewest != nil {
				tc.editNewest(&f)
			}
			got, err := f.assess()
			if err != nil || got.State != tc.want || len(got.Checks) != 1 || got.Checks[0].RunID != 80 || got.Checks[0].RunAttempt != 2 {
				t.Fatalf("assess = %+v, %v, want %s and unchanged latest run identity", got, err, tc.want)
			}
			if tc.want == "unproven" && got.Checks[0].Reason != "ci_later_rerun_unproven" {
				t.Fatalf("check reason = %q", got.Checks[0].Reason)
			}
		})
	}
}

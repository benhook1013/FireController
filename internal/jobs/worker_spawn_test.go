package jobs_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/workerspawn"
)

func TestWorkerSpawnProvisionClaimAndReplay(t *testing.T) {
	a, project, writer, _, dispatcher, _, _ := primaryFixture(t)
	base := "/api/v1/projects/" + project
	req := workerspawn.Request{Name: "New Claude worker", RoleBrief: "Build the assigned feature.", Title: "Implement a feature",
		Brief: "Private job brief", Host: "DevHost", Kind: "claude", Cwd: "/trusted/checkout",
		Model: "sonnet[1m]", Effort: "high", PermissionMode: "acceptEdits", ExtraInstructions: "Use a worktree."}
	spawn := func(key string, want int) workerspawn.Receipt {
		t.Helper()
		response := a.callWorker("POST", base+"/workers/spawn", writer, dispatcher, key, req)
		progressOK(t, response, want)
		var result workerspawn.Receipt
		if want == 200 {
			decodeResponse(t, response, &result)
			if strings.Contains(response.Body.String(), req.Brief) || strings.Contains(response.Body.String(), req.ExtraInstructions) {
				t.Fatal("spawn receipt includes private task text")
			}
		}
		return result
	}
	reader := a.grant(project, "spawn-reader", "read")
	progressOK(t, a.callWorker("POST", base+"/workers/spawn", reader, dispatcher, "no-permission", req), 403)
	before := spawn("spawn", 200)
	if before.State != "pending" || before.Kind != "claude" || before.Host != "devhost" || before.JobID == "" || before.WorkerID == "" {
		t.Fatal(before)
	}
	if got := spawn("spawn", 200); got != before {
		t.Fatal(got)
	}
	req.ExtraInstructions = "Changed"
	spawn("spawn", 409)
	req.ExtraInstructions = "Use a worktree."
	var job client.Job
	decodeResponse(t, a.call("GET", base+"/jobs/"+before.JobID, writer, "", nil), &job)
	if job.WorkerID != before.WorkerID || job.Brief != req.Brief {
		t.Fatalf("unexpected assignment %+v", job)
	}
	var role client.RoleBrief
	decodeResponse(t, a.call("GET", base+"/workers/"+before.WorkerID+"/role-brief", writer, "", nil), &role)
	if role.Body != req.RoleBrief || role.Revision != 1 {
		t.Fatal(role)
	}
	pending := a.call("GET", base+"/wake/launches/next?host=DevHost", a.admin, "", nil)
	progressOK(t, pending, 200)
	var next map[string]string
	decodeResponse(t, pending, &next)
	if next["launch_id"] != before.LaunchID || len(next) != 1 {
		t.Fatal(next)
	}

	launchPath := base + "/wake/launches/" + before.LaunchID
	claim := func(token, host, key string, want int) workerspawn.Claim {
		t.Helper()
		response := a.call("POST", launchPath+"/claim", token, key, map[string]string{"host": host})
		progressOK(t, response, want)
		var out workerspawn.Claim
		if want == 200 {
			decodeResponse(t, response, &out)
		}
		return out
	}
	claim(writer, "devhost", "forbidden", 403)
	if foreign := claim(a.admin, "another-host", "foreign-host", 200); foreign.Launch != nil {
		t.Fatal("wrong host obtained the launch")
	}
	type claimed struct {
		key   string
		value workerspawn.Claim
	}
	claims := make(chan claimed, 2)
	var both sync.WaitGroup
	for _, key := range []string{"helper-a", "helper-b"} {
		both.Go(func() { claims <- claimed{key, claim(a.admin, "devhost", key, 200)} })
	}
	both.Wait()
	close(claims)
	var acquired claimed
	for result := range claims {
		if result.value.Launch != nil {
			if acquired.value.Launch != nil {
				t.Fatal("both helpers received a launch")
			}
			acquired = result
		}
	}
	launched := acquired.value.Launch
	if launched == nil || launched.Kind != req.Kind || launched.PermissionMode != req.PermissionMode ||
		launched.Model != req.Model || launched.Cwd != req.Cwd || launched.Effort != req.Effort {
		t.Fatal(launched)
	}
	for _, expected := range []string{dispatcher, before.WorkerID, before.JobID, project, "doctor", "worker_wake_location_claim", "$CLAUDE_CODE_SESSION_ID", `host "devhost"`, "job_read", "job_update", "inbox_send", req.ExtraInstructions} {
		if !strings.Contains(launched.Message, expected) {
			t.Fatalf("first message missing %q", expected)
		}
	}
	if recovered := claim(a.admin, "devhost", acquired.key, 200); recovered.Launch == nil || *recovered.Launch != *launched {
		t.Fatal("an exact-key claim retry lost its original launch")
	}
	if got := spawn("spawn", 200); got.State != "claimed" || got.LaunchID != before.LaunchID {
		t.Fatal(got)
	}

	finish := workerspawn.Finish{Host: "DevHost", Claim: acquired.key, ChatID: "claude-chat-id"}
	wrong := finish
	wrong.Claim = "unrelated-claim"
	progressOK(t, a.call("POST", launchPath+"/finish", a.admin, "finish-wrong", wrong), 409)
	wake := base + "/workers/" + before.WorkerID + "/wake-location"
	progressOK(t, a.callWorker("PUT", wake, writer, before.WorkerID, "claim-before-finish", map[string]string{
		"kind": "claude", "host": "devhost", "target": finish.ChatID,
	}), 200)
	var location client.WakeLocation
	decodeResponse(t, a.call("GET", wake, writer, "", nil), &location)
	if location.Kind != "claude" || location.Target != finish.ChatID || !location.HostWake {
		t.Fatal(location)
	}
	for range 2 {
		progressOK(t, a.call("POST", launchPath+"/finish", a.admin, "finish", finish), 200)
	}
	after := spawn("spawn", 200)
	if after.WorkerID != before.WorkerID || after.JobID != before.JobID || after.LaunchID != before.LaunchID ||
		after.State != "started" || after.ChatID != finish.ChatID {
		t.Fatal(after)
	}
}

func TestWorkerSpawnExistingJobGuardAndReassignmentBeforeLaunch(t *testing.T) {
	a, project, writer, initialWorker, _, jobID, _ := primaryFixture(t)
	base := "/api/v1/projects/" + project
	progressOK(t, a.call("PATCH", base+"/jobs/"+jobID, writer, "advance-revision", map[string]any{
		"expected_revision": 1, "title": "Changed by another worker",
	}), 200)
	req := workerspawn.Request{Name: "New Codex worker", RoleBrief: "Handle this job.",
		JobID: jobID, ExpectedRevision: 1, Kind: "codex", Host: "fixture", Cwd: "/repo"}
	progressOK(t, a.call("POST", base+"/workers/spawn", a.admin, "stale", req), 409)
	req.ExpectedRevision = 2
	original := a.call("POST", base+"/workers/spawn", a.admin, "existing", req)
	progressOK(t, original, 200)
	var receipt workerspawn.Receipt
	decodeResponse(t, original, &receipt)
	if receipt.JobID != jobID || receipt.WorkerID == initialWorker {
		t.Fatal(receipt)
	}
	progressOK(t, a.call("PATCH", base+"/jobs/"+jobID, writer, "reassigned-after-spawn", map[string]any{
		"expected_revision": 3, "worker_id": initialWorker,
	}), 200)
	result := a.call("POST", base+"/wake/launches/"+receipt.LaunchID+"/claim", a.admin, "local-host", map[string]string{"host": "fixture"})
	progressOK(t, result, 200)
	var claim workerspawn.Claim
	if json.Unmarshal(result.Body.Bytes(), &claim) != nil || claim.Launch != nil {
		t.Fatal("superseded worker received launch input")
	}
	decodeResponse(t, a.call("POST", base+"/workers/spawn", a.admin, "existing", req), &receipt)
	if receipt.State != "failed" || receipt.Reason != "worker_or_job_unavailable" {
		t.Fatal(receipt)
	}
}

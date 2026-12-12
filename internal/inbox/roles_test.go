package inbox_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

// Roles: set, move, vacate and history; messages addressed to a role, the
// project contact or a job reach the current holder or assignee; vacant
// roles refuse; a retired holder leaves the role visibly vacant and the
// contact is told.
func TestRolesRouteMessagesAndSurviveRetirement(t *testing.T) {
	f := setup(t)
	set := func(role, worker string, revision int64, key string, want int) map[string]any {
		t.Helper()
		w := f.request(http.MethodPut, f.path(f.a, "roles/"+role), f.clientA, f.sender, key, map[string]any{"expected_revision": revision, "worker_id": worker})
		if w.Code != want {
			t.Fatal(role, w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	send := func(to, key string, want int) map[string]any {
		t.Helper()
		w := f.request(http.MethodPost, f.path(f.a, "messages"), f.clientA, f.sender, key, map[string]any{"recipient_worker_id": to, "body": "hello " + to})
		if w.Code != want {
			t.Fatal(to, w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	// No contact yet: project refuses and nothing is sent.
	send("project", "to-project-none", http.StatusConflict)
	if got := set("contact", f.recipient, 0, "contact-1", http.StatusOK); got["state"] != "held" || got["revision"] != float64(1) {
		t.Fatal("set contact", got)
	}
	set("contact", f.recipient, 0, "contact-stale", http.StatusConflict)
	if got := send("project", "to-project", http.StatusCreated); got["recipient_worker_id"] != f.recipient {
		t.Fatal("project did not reach the contact", got)
	}
	if got := send("role:contact", "to-role", http.StatusCreated); got["recipient_worker_id"] != f.recipient {
		t.Fatal("role address did not reach its holder", got)
	}
	if got := send(f.recipient, "to-worker", http.StatusCreated); got["recipient_worker_id"] != nil {
		t.Fatal("direct send named a resolved worker", got)
	}
	// Moving the role is one change; history keeps both, newest first.
	set("contact", f.sender, 1, "contact-2", http.StatusOK)
	if got := send("project", "to-project-moved", http.StatusCreated); got["recipient_worker_id"] != f.sender {
		t.Fatal("moved role did not follow", got)
	}
	w := f.request(http.MethodGet, f.path(f.a, "roles/contact/history?limit=1"), f.clientA, f.sender, "", nil)
	var history struct {
		Items []struct {
			Revision int64  `json:"revision"`
			WorkerID string `json:"worker_id"`
		} `json:"items"`
		Cursor  string `json:"cursor"`
		HasMore bool   `json:"has_more"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &history) != nil || len(history.Items) != 1 || history.Items[0].Revision != 2 || !history.HasMore {
		t.Fatal("history", w.Code, w.Body.String())
	}
	// Vacate, then a role in another project stays isolated.
	if got := set("helper", f.recipient, 0, "helper-1", http.StatusOK); got["revision"] != float64(1) {
		t.Fatal(got)
	}
	if got := set("helper", "", 1, "helper-vacate", http.StatusOK); got["state"] != "vacant" {
		t.Fatal("vacate", got)
	}
	send("role:helper", "to-vacant", http.StatusConflict)
	set("contact", f.bRecipient, 2, "cross-project", http.StatusNotFound)

	// A job address reaches its current assignee.
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO jobs(project_id,id,title,brief,worker_id,status,revision,created_at,updated_at) VALUES(?,'job_roles','T','',?,'active',1,'2026-12-05T00:00:00Z','2026-12-05T00:00:00Z'),(?,'job_free','T','',NULL,'active',1,'2026-12-05T00:00:00Z','2026-12-05T00:00:00Z')`, f.a, f.recipient, f.a); err != nil {
		t.Fatal(err)
	}
	if got := send("job:job_roles", "to-job", http.StatusCreated); got["recipient_worker_id"] != f.recipient {
		t.Fatal("job address did not reach the assignee", got)
	}
	send("job:job_free", "to-unassigned", http.StatusConflict)
	send("job:job_missing", "to-missing", http.StatusNotFound)

	// Retiring a holder leaves its role visibly vacant and tells the contact.
	set("review-queue-owner", f.recipient, 0, "rqo-1", http.StatusOK)
	if _, err := f.store.DB().Exec(`UPDATE inbox_recipient_state SET seen=1,acknowledged=1 WHERE worker_id=?`, f.recipient); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`DELETE FROM jobs WHERE worker_id=?`, f.recipient); err != nil {
		t.Fatal(err)
	}
	if r := f.request(http.MethodPost, f.path(f.a, "workers/"+f.recipient+"/retire"), f.clientA, f.sender, "retire", map[string]any{}); r.Code != http.StatusOK {
		t.Fatal("retire", r.Code, r.Body.String())
	}
	w = f.request(http.MethodGet, f.path(f.a, "roles"), f.clientA, f.sender, "", nil)
	var list struct {
		Items []struct {
			Role, State string
		} `json:"items"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	states := map[string]string{}
	for _, item := range list.Items {
		states[item.Role] = item.State
	}
	if states["review-queue-owner"] != "vacant_holder_retired" || states["contact"] != "held" || states["helper"] != "vacant" {
		t.Fatal("role states", states)
	}
	var notices int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE recipient_worker_id=? AND origin_kind='controller' AND body LIKE '%review-queue-owner%'`, f.sender).Scan(&notices); err != nil || notices != 1 {
		t.Fatal("contact not told about the vacant role", notices, err)
	}
}

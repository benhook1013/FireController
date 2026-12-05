package jobs_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestJobHistoryStoredStateRefusalAndLegacyShape(t *testing.T) {
	for _, damage := range []string{"syntax", "duplicate", "unicode", "null", "missing", "unknown", "wrong-job", "oversized", "invalid-progress", "legacy"} {
		t.Run(damage, func(t *testing.T) {
			a, project, token, _, base := progressFixture(t)
			jobID := strings.TrimPrefix(base, "/api/v1/projects/"+project+"/jobs/")
			var original string
			if err := a.store.DB().QueryRow(`SELECT state_json FROM job_history WHERE project_id=? AND job_id=? AND revision=1`, project, jobID).Scan(&original); err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if json.Unmarshal([]byte(original), &fields) != nil {
				t.Fatal("fixture snapshot")
			}
			state := original
			switch damage {
			case "syntax":
				state = `{"title":`
			case "duplicate":
				state = `{"title":"duplicate",` + original[1:]
			case "unicode":
				state = strings.Replace(original, `"brief":`+string(fields["brief"]), `"brief":"\ud800"`, 1)
			case "null":
				fields["brief"] = json.RawMessage(`null`)
			case "missing":
				delete(fields, "worker_id")
			case "unknown":
				fields["unknown"] = json.RawMessage(`true`)
			case "wrong-job":
				fields["id"] = json.RawMessage(`"other-job"`)
			case "oversized":
				state = strings.Repeat(" ", (1<<20)+1) + original
			case "invalid-progress":
				fields["progress"] = json.RawMessage(`{"summary":"x","next":null,"blocker":"","evidence":[]}`)
			case "legacy":
				delete(fields, "progress")
			}
			if state == original {
				encoded, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				state = string(encoded)
			}
			if _, err := a.store.DB().Exec(`UPDATE job_history SET state_json=? WHERE project_id=? AND job_id=? AND revision=1`, state, project, jobID); err != nil {
				t.Fatal(err)
			}
			response := a.call(http.MethodGet, base+"/history", token, "", nil)
			if damage == "legacy" {
				if response.Code != 200 {
					t.Fatalf("supported legacy snapshot refused: %d %s", response.Code, response.Body.String())
				}
				var page struct {
					Items []struct {
						State map[string]json.RawMessage `json:"state"`
					} `json:"items"`
				}
				decodeResponse(t, response, &page)
				if len(page.Items) != 1 {
					t.Fatal("legacy history lost")
				}
				if _, ok := page.Items[0].State["progress"]; ok {
					t.Fatal("legacy shape changed")
				}
			} else {
				var failure struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				decodeResponse(t, response, &failure)
				if response.Code != 500 || failure.Error.Code != "storage_unavailable" {
					t.Fatalf("damaged snapshot response: status=%d code=%s", response.Code, failure.Error.Code)
				}
			}
			var after string
			if err := a.store.DB().QueryRow(`SELECT state_json FROM job_history WHERE project_id=? AND job_id=? AND revision=1`, project, jobID).Scan(&after); err != nil || after != state {
				t.Fatal("history read mutated state", err)
			}
		})
	}
}

func TestJobHistoryEscapedPayloadPaginatesWithoutLosingRevisions(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	brief := strings.Repeat("<", 32768)
	const revisions = 101
	for i := 2; i <= revisions; i++ {
		fields := map[string]any{"expected_revision": i - 1, "title": fmt.Sprintf("Title %d", i)}
		if i == 2 {
			fields["brief"] = brief
		}
		progressOK(t, a.call(http.MethodPatch, base, token, fmt.Sprintf("large-history-%d", i), fields), http.StatusOK)
	}
	const pageBytes = 4 << 20
	nextRevision, pages := 1, 0
	path := base + "/history?limit=100"
	for {
		pages++
		if pages > 10 {
			t.Fatal("history cursor did not converge")
		}
		response := a.call(http.MethodGet, path, token, "", nil)
		progressOK(t, response, http.StatusOK)
		if response.Body.Len() > pageBytes {
			t.Fatalf("encoded page exceeded byte ceiling: %d", response.Body.Len())
		}
		var page struct {
			Items []struct {
				Revision int `json:"revision"`
				State    struct {
					Brief string `json:"brief"`
				} `json:"state"`
			} `json:"items"`
			HasMore bool   `json:"has_more"`
			Cursor  string `json:"cursor"`
		}
		decodeResponse(t, response, &page)
		if len(page.Items) == 0 || (pages == 1 && (!page.HasMore || len(page.Items) >= 100)) {
			t.Fatalf("escaped fixture did not paginate by bytes: %d items, has_more=%t", len(page.Items), page.HasMore)
		}
		for _, item := range page.Items {
			if item.Revision != nextRevision || (item.Revision > 1 && item.State.Brief != brief) {
				t.Fatalf("history lost a revision or changed its brief at %d (got %d)", nextRevision, item.Revision)
			}
			nextRevision++
		}
		if !page.HasMore {
			if page.Cursor != "" || nextRevision != revisions+1 {
				t.Fatalf("bad terminal history page: cursor=%q next_revision=%d", page.Cursor, nextRevision)
			}
			break
		}
		if page.Cursor == "" {
			t.Fatal("partial history omitted continuation")
		}
		path = base + "/history?limit=100&cursor=" + url.QueryEscape(page.Cursor)
	}
}

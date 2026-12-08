package jobs_test

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/inbox"
)

func TestPrimaryFocusExactReplyStillWorksAfterOrdinaryRetirement(t *testing.T) {
	a, project, token, target, actor, selected, next := primaryFixture(t)
	reader := a.grant(project, "focus-reader", "read")
	if err := inbox.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	if _, err := a.store.DB().ExecContext(t.Context(), `INSERT INTO connector_credentials(credential_id,project_id,worker_id)
		SELECT id,?,? FROM credentials WHERE token_sha256=?`, project, actor, hash); err != nil {
		t.Fatal(err)
	}
	const key = "valid-focus-before-retirement"
	path := primaryPath(project, target)
	body := primaryRequest(0, selected)
	first := a.callWorker(http.MethodPut, path, token, actor, key, body)
	progressOK(t, first, http.StatusOK)
	progressOK(t, a.callWorker(http.MethodPut, path, token, actor, "advance-focus-before-retirement", primaryRequest(1, next)), http.StatusOK)
	wantFocus := primaryValue{WorkerID: target, Revision: 2, JobID: next}
	if got := primaryRead(t, a, path, reader); got != wantFocus {
		t.Fatalf("active writer did not advance focus: got %+v, want %+v", got, wantFocus)
	}
	retire := "/api/v1/projects/" + project + "/workers/" + actor + "/retire"
	progressOK(t, a.callWorker(http.MethodPost, retire, token, actor, "valid-focus-retirement", map[string]any{}), http.StatusOK)
	before := primaryCounts(t, a)
	replayed := a.callWorker(http.MethodPut, path, token, actor, key, body)
	progressOK(t, replayed, http.StatusOK)
	if replayed.Body.String() != first.Body.String() || !reflect.DeepEqual(before, primaryCounts(t, a)) {
		t.Fatal("ordinary retirement receipt replay changed retained output or state")
	}
	if got := primaryRead(t, a, path, reader); got != wantFocus {
		t.Fatalf("exact replay changed the newer focus: got %+v, want %+v", got, wantFocus)
	}
}

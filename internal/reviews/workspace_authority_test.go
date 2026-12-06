package reviews

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestWorkspaceWritesRequireCurrentProjectManagement(t *testing.T) {
	for _, op := range []struct {
		path string
		body any
	}{
		{"/observations", reviewRequest(0, []PullInput{samplePull(7, "Observed pull")})},
		{"/queue/edits", queueEditRequest(0, []QueuePullInput{{Number: 7, Title: "Selected pull",
			State: "open", CIState: "unknown", Mergeability: "unknown"}}, nil)},
	} {
		t.Run(op.path, func(t *testing.T) {
			f := newAPIFixture(t)
			const (
				writer  = "workspace-authority-test-writer"
				manager = "workspace-authority-test-manager"
				other   = "workspace-authority-test-other-project"
				key     = "workspace-authority-test"
			)
			if _, err := f.store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?, 'Other project',702,'owner/other')`, other); err != nil {
				t.Fatal(err)
			}
			for _, grant := range []struct {
				token  string
				manage int
			}{{writer, 0}, {manager, 1}} {
				sum := sha256.Sum256([]byte(grant.token))
				if _, err := f.store.DB().Exec(`INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES(?,?,?,0,0)`, grant.token, grant.token, hex.EncodeToString(sum[:])); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.DB().Exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES(?,?,1,1,?)`, grant.token, f.project, grant.manage); err != nil {
					t.Fatal(err)
				}
			}
			path := importBase(f) + op.path
			body := importJSON(t, op.body)
			before := importDatabaseState(t, f)
			requireImportResponse(t, importHTTP(f, path, writer, "", key, body), http.StatusForbidden, "forbidden")
			requireImportResponse(t, importHTTP(f, "/api/v1/projects/"+other+"/reviews"+op.path, manager, "", key, body), http.StatusForbidden, "forbidden")
			if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
				t.Fatal("refusals changed durable state")
			}
			first := importHTTP(f, path, manager, "", key, body)
			requireImportResponse(t, first, http.StatusCreated, "")
			after := importDatabaseState(t, f)
			replay := importHTTP(f, path, manager, "", key, body)
			requireImportResponse(t, replay, http.StatusCreated, "")
			if first.Body.String() != replay.Body.String() || !reflect.DeepEqual(after, importDatabaseState(t, f)) {
				t.Fatal("authorized replay changed its receipt or durable state")
			}

			// The initial scope check happens before reading the body. Change
			// only manage at that boundary so a stale write-only check would
			// still disclose the previously committed receipt.
			var afterRevocation map[string][]string
			reader := &transferRevokingReader{reader: bytes.NewReader(body), beforeRead: func() {
				if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=0 WHERE credential_id=? AND project_id=?`, manager, f.project); err != nil {
					t.Fatal(err)
				}
				afterRevocation = importDatabaseState(t, f)
			}}
			req := httptest.NewRequest(http.MethodPost, path, reader)
			req.Header.Set("Authorization", "Bearer "+manager)
			req.Header.Set("X-FC-Instance", f.store.InstanceID())
			req.Header.Set("Idempotency-Key", key)
			out := httptest.NewRecorder()
			f.mux.ServeHTTP(out, req)
			requireImportResponse(t, out, http.StatusForbidden, "forbidden")
			if afterRevocation == nil || !reflect.DeepEqual(afterRevocation, importDatabaseState(t, f)) {
				t.Fatal("manage revocation was not rechecked before replay")
			}
		})
	}
}

package adoptionholds_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	m "github.com/benhook1013/FireController/internal/adoptionholdsmodel"
	"github.com/benhook1013/FireController/internal/core"
)

func TestManagedImportAndOrdinaryResolutionRecheckAuthorityOnReplay(t *testing.T) {
	f := fresh(t)
	token := "ordinary-adoption-writer"
	sum := sha256.Sum256([]byte(token))
	f.exec(`INSERT INTO credentials VALUES('ordinary_writer','ordinary_principal',?,0,0)`, hex.EncodeToString(sum[:]))
	f.exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('ordinary_writer','project_one',1,1)`)
	request := httptest.NewRequest("POST", base, nil)
	request.SetPathValue("project_id", "project_one")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-FC-Worker", "worker_one")
	scope, err := f.store.Scope(request, "write")
	if err != nil {
		t.Fatal(err)
	}
	foreignToken := "foreign-adoption-writer"
	foreignSum := sha256.Sum256([]byte(foreignToken))
	f.exec(`INSERT INTO credentials VALUES('foreign_writer','foreign_principal',?,0,0)`, hex.EncodeToString(foreignSum[:]))
	f.exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('foreign_writer','project_two',1,1)`)
	readerToken := "readonly-adoption-token"
	readerSum := sha256.Sum256([]byte(readerToken))
	f.exec(`INSERT INTO credentials VALUES('adoption_reader','reader_principal',?,0,0)`, hex.EncodeToString(readerSum[:]))
	f.exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('adoption_reader','project_one',1,0)`)
	managerToken := "adoption-manager"
	managerSum := sha256.Sum256([]byte(managerToken))
	f.exec(`INSERT INTO credentials VALUES('adoption_manager','adoption_manager_principal',?,0,0)`, hex.EncodeToString(managerSum[:]))
	f.exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES('adoption_manager','project_one',1,1,1)`)
	request.Header.Set("Authorization", "Bearer "+managerToken)
	managerScope, err := f.store.AdminScope(request)
	if err != nil {
		t.Fatal(err)
	}
	previewPath, applyPath := base+"/preview", base+"/apply"
	p := decode[m.Preview](t, f.call("POST", previewPath, managerToken, "worker_one", "", batch()), 200)
	input := m.ApplyRequest{Batch: batch(), PreviewSHA256: p.PreviewSHA256}
	for _, denied := range []string{token, readerToken, foreignToken} {
		decode[map[string]any](t, f.call("POST", previewPath, denied, "worker_one", "", batch()), 403)
		decode[map[string]any](t, f.call("POST", applyPath, denied, "worker_one", "writer-import", input), 403)
	}
	decode[map[string]any](t, f.call("POST", previewPath, managerToken, "", "", batch()), 403)
	decode[map[string]any](t, f.call("POST", applyPath, managerToken, "", "writer-import", input), 403)
	decode[map[string]any](t, f.call("POST", previewPath, managerToken, "worker_two", "", batch()), 404)
	decode[map[string]any](t, f.call("POST", applyPath, managerToken, "worker_two", "writer-import", input), 404)
	if f.count("receipts") != 0 || f.count("review_adoption_sources") != 0 {
		t.Fatal("preview or unauthorized import wrote state")
	}
	imported := f.call("POST", applyPath, managerToken, "worker_one", "manager-import", input)
	if receipt := decode[m.Receipt](t, imported, 200); receipt.Outcome != "imported" || receipt.New != 2 {
		t.Fatal("manager import failed", receipt)
	}
	if replay := f.call("POST", applyPath, managerToken, "worker_one", "manager-import", input); replay.Code != 200 || replay.Body.String() != imported.Body.String() {
		t.Fatal("manager import replay changed", replay.Body.String())
	}
	id := f.page("?status=all").Items[0].ID
	one := int64(1)
	resolution := m.ResolveRequest{ExpectedRevision: &one, Reason: "Verified correction and counting effects", Evidence: []string{"commit:verified"}}
	path := base + "/" + id + "/resolve"
	// Invalid attribution and foreign project writers cannot resolve a hold.
	decode[map[string]any](t, f.call("POST", path, token, "", "missing-worker", resolution), 403)
	decode[map[string]any](t, f.call("POST", path, token, "worker_two", "foreign-worker", resolution), 404)
	decode[map[string]any](t, f.call("POST", path, foreignToken, "worker_one", "foreign-project", resolution), 403)
	first := f.call("POST", path, token, "worker_one", "resolve", resolution)
	decode[map[string]any](t, first, 200)
	detail := decode[m.Detail](t, f.call("GET", base+"/"+id, token, "", "", nil), 200)
	if detail.Status != "resolved" || detail.Resolution == nil || detail.Resolution.ActorID != "ordinary_principal" || detail.Resolution.WorkerID != "worker_one" {
		t.Fatal("writer resolution attribution missing", detail)
	}
	if got := f.call("POST", path, token, "worker_one", "resolve", resolution); got.Code != 200 || got.Body.String() != first.Body.String() {
		t.Fatal("writer replay lost original result", got.Body.String())
	}
	// A cookie created while the credential was read-only cannot acquire write
	// capability when its project grant later permits writes.
	f.exec(`UPDATE grants SET can_write=0 WHERE credential_id='ordinary_writer'`)
	login := httptest.NewRequest("POST", "http://localhost"+base, nil)
	login.SetPathValue("project_id", "project_one")
	login.Header.Set("Authorization", "Bearer "+token)
	login.Header.Set("X-FC-Instance", f.store.InstanceID())
	browserID := strings.Repeat("c", 32)
	session, cookie, err := f.store.CreateBrowserSession(login, browserID)
	if err != nil {
		t.Fatal(err)
	}
	if session.AllowWrites {
		t.Fatal("read-only credential created a writable session")
	}
	switchID := strings.Repeat("e", 32)
	switchSession, switchCookie, err := f.store.CreateBrowserSessionWithOptions(login, switchID, true, true)
	if err != nil || switchSession.AllowWrites {
		t.Fatal("switching login did not preserve the read-only project grant", err)
	}
	f.exec(`UPDATE grants SET can_write=1 WHERE credential_id='ordinary_writer'`)
	probe := func(id string, c *http.Cookie) error {
		req := httptest.NewRequest("POST", "http://localhost/api/v1/projects/project_one/messages", nil)
		req.SetPathValue("project_id", "project_one")
		req.Header.Set("X-FC-Browser-Session", id)
		req.Header.Set("X-FC-Instance", f.store.InstanceID())
		req.Header.Set("X-FC-Worker", "worker_one")
		req.Header.Set("Origin", "http://localhost")
		req.AddCookie(c)
		_, err := f.store.Scope(req, "write")
		return err
	}
	for _, session := range []struct {
		name   string
		id     string
		cookie *http.Cookie
	}{{"default", browserID, cookie}, {"switch-enabled", switchID, switchCookie}} {
		var denied *core.Error
		if err := probe(session.id, session.cookie); !errors.As(err, &denied) || denied.Code != "forbidden" {
			t.Fatalf("grant expansion did not preserve the read-only %s session ceiling: %v", session.name, err)
		}
	}
	writeID := strings.Repeat("d", 32)
	writeSession, writable, err := f.store.CreateBrowserSessionWithOptions(login, writeID, true, false)
	if err != nil || !writeSession.AllowWrites {
		t.Fatal("positive control could not create an approved writable session", err)
	}
	if err := probe(writeID, writable); err != nil {
		t.Fatal("positive control could not use the allowlisted route", err)
	}
	// Even the approved cookie cannot use the bearer-only adoption route.
	r := httptest.NewRequest("POST", "http://localhost"+path, strings.NewReader(`{"expected_revision":1,"reason":"Verified correction","evidence":["commit:proof"]}`))
	r.Header.Set("X-FC-Browser-Session", writeID)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", "worker_one")
	r.Header.Set("Idempotency-Key", "cookie-denied")
	r.Header.Set("Origin", "http://localhost")
	r.AddCookie(writable)
	before := f.count("receipts")
	response := httptest.NewRecorder()
	f.mux.ServeHTTP(response, r)
	decode[map[string]any](t, response, 403)
	if f.count("receipts") != before || f.count("review_adoption_resolutions") != 1 {
		t.Fatal("adoption route refusal wrote state")
	}
	currentBatch := batch()
	currentBatch.ExpectedRevision = &one
	if preview, err := f.service.Preview(t.Context(), managerScope, currentBatch); err != nil || preview.SourceRevision != one {
		t.Fatalf("current preview before revocation: %+v, %v", preview, err)
	}
	before = f.count("receipts")
	f.exec(`UPDATE grants SET can_manage=0 WHERE credential_id='adoption_manager'`)
	f.exec(`UPDATE grants SET can_write=0 WHERE credential_id='ordinary_writer'`)
	decode[map[string]any](t, f.call("POST", applyPath, managerToken, "worker_one", "manager-import", input), 403)
	var forbidden *core.Error
	if _, err = f.service.Preview(t.Context(), managerScope, currentBatch); !errors.As(err, &forbidden) || forbidden.Code != "forbidden" || forbidden.Status != http.StatusForbidden {
		t.Fatalf("cached scope preview must reject revoked management grant with forbidden, got %v", err)
	}
	if _, err = f.service.Apply(t.Context(), managerScope, "manager-import", input); err == nil {
		t.Fatal("cached scope import replay bypassed revoked management grant")
	}
	decode[map[string]any](t, f.call("POST", path, token, "worker_one", "resolve", resolution), 403)
	if _, err = f.service.Resolve(t.Context(), scope, id, "resolve", resolution); err == nil {
		t.Fatal("cached writer scope replay bypassed revoked write grant")
	}
	if _, err = f.service.Resolve(t.Context(), scope, id, "new-after-revocation", resolution); err == nil {
		t.Fatal("cached writer scope mutated after write grant revocation")
	}
	f.exec(`UPDATE credentials SET revoked=1 WHERE id='ordinary_writer'`)
	decode[map[string]any](t, f.call("POST", path, token, "worker_one", "resolve", resolution), 401)
	if _, err = f.service.Resolve(t.Context(), scope, id, "resolve", resolution); err == nil {
		t.Fatal("cached scope replay bypassed credential revocation")
	}
	if f.count("receipts") != before || f.count("review_adoption_resolutions") != 1 {
		t.Fatal("refused mutations wrote state")
	}
	f.validate()
}

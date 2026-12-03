package mcpadapter_test

import (
	"crypto/sha256"
	"encoding/hex"
	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/publicsite"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExistingManagementOfficialSDKNativePublicationAndCurrentAuthority(t *testing.T) {
	f := presentationSDKFixture(t)
	if err := publicsite.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=1 WHERE project_id=?`, f.project); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	publicsite.New(f.store, nil).Register(mux, t.Context())
	service := httptest.NewServer(mux)
	defer service.Close()
	session := reviewControlsStdio(t, reviewControlsProfile(t, f, service.URL), "chosen")
	replace := map[string]any{"document": map[string]any{"expected_revision": 0, "presentation": map[string]string{"name": "Selected display"}}, "idempotency_key": "appearance-one"}
	var first client.PresentationReceipt
	decodeResult(t, call(t, session, "presentation_replace", replace), &first)
	if first.ProjectID != f.project || first.Revision != 1 {
		t.Fatal(first)
	}
	var replay client.PresentationReceipt
	decodeResult(t, call(t, session, "presentation_replace", replace), &replay)
	if replay != first {
		t.Fatal("lost-response replay changed mutation", replay)
	}
	var revision client.PresentationRevision
	decodeResult(t, call(t, session, "presentation_revision_read", map[string]any{"revision": 1}), &revision)
	if revision.State.Name != "Selected display" || revision.Revision != 1 {
		t.Fatal(revision)
	}
	input, err := client.DecodePublicationInput([]byte(`{"expected_revision":0,"enabled":true,"manifest":{"slug":"published-example","presentation":{"name":"Approved public display"},"description":"Explicitly approved public text"}}`))
	if err != nil {
		t.Fatal(err)
	}
	// Publication uses current project management, independently of instance administration.
	digest := sha256.Sum256([]byte(token))
	setManage := func(enabled bool) {
		t.Helper()
		result, err := f.store.DB().Exec(`UPDATE grants SET can_manage=? WHERE project_id=? AND credential_id=(SELECT id FROM credentials WHERE token_sha256=?)`, enabled, f.project, hex.EncodeToString(digest[:]))
		if err != nil {
			t.Fatal(err)
		}
		if rows, err := result.RowsAffected(); err != nil || rows != 1 {
			t.Fatal("selected fixture grant was not updated", rows, err)
		}
	}
	setManage(false)
	diagnosticResult(t, call(t, session, "publication_configuration_read", map[string]any{}), "forbidden", false)
	diagnosticResult(t, call(t, session, "publication_preview", map[string]any{"document": input}), "forbidden", false)
	diagnosticResult(t, call(t, session, "publication_unpublish", map[string]any{"expected_revision": 0, "idempotency_key": "manager-unpublish"}), "forbidden", false)
	setManage(true)
	var preview client.PublicationPreview
	decodeResult(t, call(t, session, "publication_preview", map[string]any{"document": input}), &preview)
	if preview.SHA256 == "" {
		t.Fatal("preview lost native guard")
	}
	apply := map[string]any{"document": input, "preview_sha256": preview.SHA256, "idempotency_key": "publish-one"}
	setManage(false)
	diagnosticResult(t, call(t, session, "publication_apply", apply), "forbidden", false)
	setManage(true)
	var unchanged client.PublicationConfiguration
	decodeResult(t, call(t, session, "publication_configuration_read", map[string]any{}), &unchanged)
	if unchanged.Enabled || unchanged.Revision != 0 {
		t.Fatal("denied publication changed configuration", unchanged)
	}
	var published client.PublicationReceipt
	decodeResult(t, call(t, session, "publication_apply", apply), &published)
	if published.Revision != 1 {
		t.Fatal(published)
	}
	var configuration client.PublicationConfiguration
	decodeResult(t, call(t, session, "publication_configuration_read", map[string]any{}), &configuration)
	if configuration.Revision != 1 || !configuration.Enabled || configuration.Manifest == nil || configuration.Manifest.Description != input.Manifest.Description {
		t.Fatal("publication selection changed", configuration)
	}
	var disabled client.PublicationReceipt
	decodeResult(t, call(t, session, "publication_unpublish", map[string]any{"expected_revision": 1, "idempotency_key": "unpublish-one"}), &disabled)
	if disabled.Revision != 2 {
		t.Fatal(disabled)
	}
	// Revoking management must reject original-key replays while retaining
	// the independent scoped read permission for already published revisions.
	setManage(false)
	diagnosticResult(t, call(t, session, "publication_apply", apply), "forbidden", false)
	diagnosticResult(t, call(t, session, "publication_unpublish", map[string]any{"expected_revision": 1, "idempotency_key": "unpublish-one"}), "forbidden", false)
	diagnosticResult(t, call(t, session, "presentation_replace", replace), "forbidden", false)
	var retained client.PresentationRevision
	decodeResult(t, call(t, session, "presentation_revision_read", map[string]any{"revision": 1}), &retained)
	if retained.State.Name != "Selected display" {
		t.Fatal("downgrade changed retained content")
	}
}

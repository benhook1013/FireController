package mcpadapter_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/publicsite"
)

func TestExistingManagementOfficialSDKNativePublicationAndCurrentAuthority(t *testing.T) {
	f := presentationSDKFixture(t)
	if err := publicsite.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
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
	setManage(true)
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	publicsite.New(f.store, nil).Register(mux, t.Context())
	service := httptest.NewServer(mux)
	defer service.Close()
	session := reviewControlsStdio(t, reviewControlsProfile(t, f, service.URL), "chosen")
	discovered, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	wantAuthority := map[string]bool{
		"publication_configuration_read": true,
		"publication_preview":            true,
		"publication_apply":              true,
		"publication_unpublish":          true,
	}
	for _, tool := range discovered.Tools {
		if !wantAuthority[tool.Name] {
			continue
		}
		if !strings.Contains(tool.Description, "Requires project management or instance administration.") ||
			strings.Contains(tool.Description, "Requires instance administration.") {
			t.Errorf("%s advertises incorrect publication authority: %s", tool.Name, tool.Description)
		}
		delete(wantAuthority, tool.Name)
	}
	if len(wantAuthority) != 0 {
		t.Fatalf("publication tools missing from discovery: %v", wantAuthority)
	}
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
	unpublish := map[string]any{"expected_revision": 1, "idempotency_key": "unpublish-one"}
	var disabled client.PublicationReceipt
	decodeResult(t, call(t, session, "publication_unpublish", unpublish), &disabled)
	if disabled.Revision != 2 {
		t.Fatal(disabled)
	}
	// Replaying with the right authority remains stable. A later grant
	// downgrade denies the retained mutation receipts without deleting them.
	decodeResult(t, call(t, session, "presentation_replace", replace), &replay)
	if replay != first {
		t.Fatal("project-management replay changed the receipt", replay)
	}
	var publishedReplay, disabledReplay client.PublicationReceipt
	decodeResult(t, call(t, session, "publication_apply", apply), &publishedReplay)
	decodeResult(t, call(t, session, "publication_unpublish", unpublish), &disabledReplay)
	if publishedReplay != published || disabledReplay != disabled {
		t.Fatalf("publication replay changed a retained receipt: apply=%+v, unpublish=%+v", publishedReplay, disabledReplay)
	}
	var afterReplay client.PublicationConfiguration
	decodeResult(t, call(t, session, "publication_configuration_read", map[string]any{}), &afterReplay)
	if afterReplay.Enabled || afterReplay.Revision != disabled.Revision {
		t.Fatal("publication replay changed the disabled configuration", afterReplay)
	}
	setManage(false)
	diagnosticResult(t, call(t, session, "publication_configuration_read", map[string]any{}), "forbidden", false)
	diagnosticResult(t, call(t, session, "publication_preview", map[string]any{"document": input}), "forbidden", false)
	diagnosticResult(t, call(t, session, "publication_apply", apply), "forbidden", false)
	diagnosticResult(t, call(t, session, "publication_unpublish", unpublish), "forbidden", false)
	diagnosticResult(t, call(t, session, "presentation_replace", replace), "forbidden", false)
	var retained client.PresentationRevision
	decodeResult(t, call(t, session, "presentation_revision_read", map[string]any{"revision": 1}), &retained)
	if retained.State.Name != "Selected display" {
		t.Fatal("downgrade changed retained content")
	}
}

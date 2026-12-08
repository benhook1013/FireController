package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestProjectCreationDerivesStableHandleForNonASCIIName(t *testing.T) {
	f := setup(t)
	const path = "/api/v1/projects"
	const key = "stable-unicode-project-handle"
	const body = `{"name":"发布","repository":"owner/one"}`
	first := request(f.handler, "POST", path, f.admin, key, "", body)
	id := require(t, first, http.StatusOK)["id"].(string)
	digest := sha256.Sum256([]byte("firecontroller/project-handle/v1\x00" + id + "\x000"))
	want := "project-" + hex.EncodeToString(digest[:4])
	handle, err := f.store.ProjectHandle(t.Context(), id)
	if err != nil || handle != want || !core.ValidProjectHandle(handle) {
		t.Fatalf("generated fallback handle=%q, want %q: %v", handle, want, err)
	}
	replay := request(f.handler, "POST", path, f.admin, key, "", body)
	if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() || count(t, f.store, "project_handles") != 1 {
		t.Fatal("idempotent non-ASCII project create changed fallback or receipt", replay.Code)
	}
}

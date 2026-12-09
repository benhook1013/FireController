package projectmap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestCanonicalCaptureGroupRequiresRequestedItemInExactSourceRevision(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := jobs.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	const project = "project-fixture"
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO projects VALUES(?, 'Fixture project', 1, 'fixture/project');
		 INSERT INTO workers VALUES(?, 'worker-fixture', 'Fixture worker')`, project, project); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/", nil)
	request.SetPathValue("project_id", project)
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	request.Header.Set("X-FC-Instance", store.InstanceID())
	request.Header.Set("X-FC-Worker", "worker-fixture")
	scope, err := store.AdminScope(request)
	if err != nil {
		t.Fatal(err)
	}

	fixture, err := decodeImportRecord(prePositionImportRecord)
	if err != nil {
		t.Fatal(err)
	}
	doc := fixture.Document
	other := doc.Entries[0]
	other.SourceKey, other.Entry.Title = "companion", "Companion"
	doc.Entries = append(doc.Entries, other)
	apply := func(key string, next ImportDocument, previous int64) ImportRecord {
		t.Helper()
		next, err := NormalizeImportDocument(next)
		if err != nil {
			t.Fatal(err)
		}
		fingerprint, err := importFingerprint(store.InstanceID(), scope, next, previous)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := applyPreparedImport(ctx, store, scope, key, fingerprint, next); err != nil {
			t.Fatal(err)
		}
		var captured ImportRecord
		if err := store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
			var readErr error
			captured, _, _, readErr = existingImportRecord(ctx, tx, project, next.Source.Key)
			return readErr
		}); err != nil {
			t.Fatal(err)
		}
		return captured
	}
	first := apply("canonical-includes-item", doc, 0)
	omitted := doc
	omitted.Source.Snapshot = "next-snapshot"
	replacement := other
	replacement.SourceKey, replacement.Entry.Title = "replacement", "Replacement"
	omitted.Entries = []ImportItem{other, replacement}
	second := apply("canonical-omits-item", omitted, first.Revision)
	if len(first.Mappings) != 2 || len(second.Mappings) != 2 {
		t.Fatalf("wrong canonical revisions: %+v / %+v", first.Mappings, second.Mappings)
	}
	if err := store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		verify := func(revision int64, mappings ...ImportMapping) error {
			keys := make([]string, 0, len(mappings))
			expected := make(map[string]retainedImportCapture, len(mappings))
			for _, m := range mappings {
				captured, err := readCapturedEntryRevision(ctx, tx, project, m.EntryID, m.EntryRevision)
				if err != nil {
					return err
				}
				keys = append(keys, m.SourceKey)
				m.SourceRevision = revision
				expected[m.SourceKey] = retainedImportCapture{mapping: m, state: captured.State, actor: captured.ActorID}
			}
			encoded, err := json.Marshal(keys)
			if err != nil {
				return err
			}
			return verifyRetainedImportCaptureGroup(ctx, tx, project, doc.Source.Key, revision, encoded, expected)
		}
		if err := verify(first.Revision, first.Mappings...); err != nil {
			t.Fatalf("original canonical record did not verify both items as a group: %v", err)
		}
		if err := verify(second.Revision, second.Mappings...); err != nil {
			t.Fatalf("later canonical record did not verify both items as a group: %v", err)
		}
		var companion ImportMapping
		for _, m := range second.Mappings {
			if m.SourceKey == other.SourceKey {
				companion = m
				break
			}
		}
		if companion.SourceKey == "" {
			t.Fatal("companion was not present in the later revision")
		}
		for _, m := range first.Mappings {
			if m.SourceKey == other.SourceKey {
				continue
			}
			if err := verify(first.Revision, m); err != nil {
				t.Fatalf("original item was not verified in its own source record: %v", err)
			}
			if err := verify(second.Revision, companion); err != nil {
				t.Fatalf("later canonical record with companion was not verified: %v", err)
			}
			var unavailable *core.Error
			if err := verify(second.Revision, companion, m); !errors.As(err, &unavailable) || unavailable.Code != "storage_unavailable" {
				t.Fatalf("companion must not mask the omitted item in the later canonical group: %v", err)
			}
			return nil
		}
		t.Fatal("original item was not present in the setup revision")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

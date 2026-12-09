package projectmap_test

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

func TestImportServicePreservesCanonicalUTF8ProofAcrossSQLiteEncodings(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupImportEncoding(t, encoding)
			doc := importDocument()
			doc.Entries[0].Entry.Title = "Canonical report あ🙂"
			first := f.applyImport(f.previewImport(doc), "first-canonical")
			var proof string
			var storageBytes int
			if err := f.store.DB().QueryRow(`SELECT record_sha256,length(CAST(record_sha256 AS BLOB)) FROM project_map_import_source_proofs WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key).Scan(&proof, &storageBytes); err != nil {
				t.Fatal(err)
			}
			want := 128
			if encoding == "UTF-8" {
				want = 64
			}
			if len(proof) != 64 || storageBytes != want {
				t.Fatalf("digest fixture didn't use %s: %d/%d", encoding, len(proof), storageBytes)
			}
			// Independently frame the retained fields as UTF-8 bytes, not
			// SQLite's on-disk byte representation. The record includes
			// non-ASCII data so the representations cannot coincide.
			var raw, actor, worker, at string
			if err := f.store.DB().QueryRow(`SELECT record_json,actor_id,worker_id,created_at FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key).Scan(&raw, &actor, &worker, &at); err != nil {
				t.Fatal(err)
			}
			var framed []byte
			for _, field := range []string{raw, actor, worker, at} {
				utf8Bytes := []byte(field)
				framed = fmt.Appendf(framed, "%d:%s", len(utf8Bytes), utf8Bytes)
			}
			if expected := fmt.Sprintf("%x", sha256.Sum256(framed)); proof != expected {
				t.Fatalf("retained digest is not canonical UTF-8: got %s, want %s", proof, expected)
			}
			for _, revision := range []int64{0, 1} {
				if got := f.importRecord(revision); got.Revision != first.Revision || got.Document.Entries[0].Entry.Title != doc.Entries[0].Entry.Title {
					t.Fatal("canonical current/history record changed", got)
				}
			}
			doc.Source.Snapshot = "provenance-only replay"
			doc.Entries[0].ExpectedRevision = 1
			second := f.applyImport(f.previewImport(doc), "second-canonical")
			if second.Revision != 2 || second.Unchanged != 1 || second.Updated != 0 {
				t.Fatal("canonical preview did not retain existing captured entry", second)
			}
		})
	}
}

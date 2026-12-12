package projectmap

import (
	"encoding/json"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestImportFingerprintIsolatesProjectAndInstance(t *testing.T) {
	record, err := decodeImportRecord(prePositionImportRecord)
	if err != nil {
		t.Fatal(err)
	}
	scope := core.Scope{ProjectID: "project-original", PrincipalID: "principal-same", WorkerID: "worker-same"}
	const instance = "instance-original"
	baseline, err := importFingerprint(instance, scope, record.Document, record.Revision)
	if err != nil {
		t.Fatal(err)
	}
	newProject := scope
	newProject.ProjectID = "project-next"
	for _, tc := range []struct {
		name, instance string
		scope          core.Scope
	}{
		{"instance", "instance-next", scope},
		{"project", instance, newProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := importFingerprint(tc.instance, tc.scope, record.Document, record.Revision)
			if err != nil || got == baseline {
				t.Fatal("preview fingerprint did not bind changed "+tc.name, err)
			}
		})
	}
}

// Retained bytes emitted by the ordinary predecessor v2 writer at 37d4e7dc
// before position was added. In this synthetic project all IDs are fixtures.
const prePositionImportRecord = `{"source_key":"selected-history","revision":1,"document":{"version":1,"source":{"key":"selected-history","repository_id":1,"kind":"prepared","snapshot":"snapshot-one","collected_at":"2026-10-17T00:00:00Z","transformation_version":1,"scope":"Two deliberately selected sources"},"entries":[{"source_key":"track-one","expected_revision":0,"entry":{"kind":"workstream","title":"Selected track","description":"private description\n\t\u003cliteral\u003e","state":"editorial custom state","where":"where","next":"next","trigger":"","phases":[{"id":"phase_one","name":"Phase One","state":"in progress","archived":false},{"id":"phase_two","name":"Phase Two","state":"","archived":false}],"links":[{"label":"reference","url":"https://example.test/private?q=1\u0026x=2"}],"archived":false},"provenance":{"references":["https://example.invalid/source#section"],"inferred":true,"confidence":"medium","uncertainty":"Private inferred proposal, not verified completion \u003cliteral\u003e"}}]},"mappings":[{"source_key":"track-one","entry_id":"map_entry_518d532e88aaf319f7e3937ca659d8e5","entry_revision":1,"source_revision":1}],"actor_id":"principal_e1549905bbf9d6a4bfd422139e900881","worker_id":"worker_c1493f20f6cd354555121befbf0952db","created_at":"2026-12-02T18:13:49.768682856Z"}`

func TestImportRecordReadsAuthenticV2Encoding(t *testing.T) {
	record, err := decodeImportRecord(prePositionImportRecord)
	if err != nil {
		t.Fatal(err)
	}
	if record.Document.Entries[0].Entry.Position != 0 {
		t.Fatal("legacy record did not use default position")
	}
	encoded, err := json.Marshal(record)
	if err != nil || string(encoded) != prePositionImportRecord {
		t.Fatal("predecessor bytes changed on read", err)
	}
}

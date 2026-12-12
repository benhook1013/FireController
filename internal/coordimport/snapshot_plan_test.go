package coordimport

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
)

func TestSnapshotJobMappingPageSeeksCompositeKey(t *testing.T) {
	s, err := core.Open(t.Context(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err = ValidatePhysicalSchema(t.Context(), s.DB()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+snapshotJobMappingPageSQL, "some-project", "source", "middle-key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var rangeSeek bool
	for rows.Next() {
		var id, parent, aux int
		var detail string
		if err = rows.Scan(&id, &parent, &aux, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "TEMP B-TREE") || strings.HasPrefix(detail, "SCAN coordination_import_records") {
			t.Fatalf("mapping page rescans or sorts: %s", detail)
		}
		rangeSeek = rangeSeek || strings.HasPrefix(detail, "SEARCH coordination_import_records") && strings.Contains(detail, "(project_id,source,source_key)>")
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !rangeSeek {
		t.Fatal("mapping page did not seek its exact composite cursor")
	}
}

func TestSnapshotJobBudgetGroupsScalarCountsNotRetainedBodies(t *testing.T) {
	s, err := core.Open(t.Context(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB().QueryContext(t.Context(), "EXPLAIN "+snapshotJobBudgetSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type record struct{ first, width int }
	type write struct {
		address int
		opcode  string
		input   record
	}
	records := map[int]record{}
	var writes []write
	checkpointCount, jsonArg, scalarCount := -1, -1, -1
	for rows.Next() {
		var address, p1, p2, p3, p5 int
		var opcode string
		var p4, comment sql.NullString
		if err = rows.Scan(&address, &opcode, &p1, &p2, &p3, &p4, &p5, &comment); err != nil {
			t.Fatal(err)
		}
		switch {
		case opcode == "Function" && strings.HasPrefix(p4.String, "json_array_length("):
			checkpointCount, jsonArg, scalarCount = address, p2, p3
		case opcode == "MakeRecord":
			records[p3] = record{first: p1, width: p2}
		case opcode == "Insert" || opcode == "SorterInsert":
			input, ok := records[p2]
			if !ok {
				t.Fatalf("%s at %d has no tracked MakeRecord producer (register %d)", opcode, address, p2)
			}
			writes = append(writes, write{address, opcode, input})
		}
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if checkpointCount < 0 || len(writes) != 2 || writes[0].opcode != "Insert" || writes[1].opcode != "SorterInsert" ||
		writes[0].address <= checkpointCount || writes[1].address <= writes[0].address {
		t.Fatalf("expected scalar count, CTE write, then sorter write: function=%d writes=%+v", checkpointCount, writes)
	}
	first := writes[0].input
	// Both temporary records contain only the project, revision and count.
	// The first record must consume the count, not the retained JSON input.
	if first.width != 3 || writes[1].input.width != 3 ||
		scalarCount < first.first || scalarCount >= first.first+first.width ||
		jsonArg >= first.first && jsonArg < first.first+first.width {
		t.Fatalf("expected three scalar inputs per record, not the retained body: JSON register=%d count register=%d writes=%+v", jsonArg, scalarCount, writes)
	}
}

func TestSnapshotItemByteCostKeepsCanonicalMessageEscapes(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.ExecContext(t.Context(), "PRAGMA encoding='"+encoding+"'"); err != nil {
				t.Fatal(err)
			}
			var actualEncoding string
			if err := db.QueryRowContext(t.Context(), "PRAGMA encoding").Scan(&actualEncoding); err != nil || actualEncoding != encoding {
				t.Fatal("fixture did not use requested encoding", actualEncoding, err)
			}

			for _, body := range []string{
				"R&D says \"ready\".\nPath: C:\\work\\notes.\t<ok>",
				"Café 🐇 says \"ready\".",
			} {
				item, err := inbox.NormalizeNewPreparedMessage(inbox.PreparedMessage{
					SourceKey: "ordinary-message", SenderWorkerID: "worker-a", RecipientWorkerID: "worker-b",
					Body: body, CreatedAt: "2026-12-01T00:00:00Z",
				})
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				want := len(data)
				var got int
				if err := db.QueryRowContext(t.Context(), "SELECT "+snapshotItemByteCostSQL+" FROM (SELECT ?2 AS item_json) item", encoding == "UTF-8", string(data)).Scan(&got); err != nil || got != want {
					t.Fatalf("encoded item cost: got %d, want %d (canonical UTF-8 %d), err=%v", got, want, len(data), err)
				}
			}
		})
	}
}

package reviews

import (
	"context"
	"database/sql"
	"testing"
)

func TestAttachRunFilesReadsCheckpointCount(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	runs := []RunSummary{
		{Source: nativeSource, SourceRunID: "e-cli", PullNumber: 7, Channel: "cli", HeadSHA: "h1"},
		{Source: nativeSource, SourceRunID: "e-hosted", PullNumber: 7, Channel: "hosted", HeadSHA: "h2"},
		{Source: nativeSource, SourceRunID: "e-none", PullNumber: 7, Channel: "hosted", HeadSHA: "h3"},
		{Source: nativeSource, SourceRunID: "e-other-head", PullNumber: 7, Channel: "cli", HeadSHA: "h4"},
		{Source: "manual", SourceRunID: "e-manual", PullNumber: 7, Channel: "manual", HeadSHA: "h5"},
	}
	// Before the checkpoint table exists nothing is attached.
	if err := attachRunFiles(ctx, tx, "p", runs); err != nil || runs[0].Files != nil {
		t.Fatalf("missing table: err=%v files=%v", err, runs[0].Files)
	}
	if _, err := tx.Exec(`CREATE TABLE review_checkpoint_publications(id TEXT PRIMARY KEY,project_id TEXT,evidence_id TEXT,body_json TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range [][2]string{
		{"e-cli", `{"payload":{"pull_number":7,"channel":"cli","head_sha":"h1","files":27}}`},
		{"e-hosted", `{"payload":{"pull_number":7,"channel":"hosted","head_sha":"h2","files":1}}`},
		{"e-none", `{"payload":{"pull_number":7,"channel":"hosted","head_sha":"h3"}}`},
		{"e-other-head", `{"payload":{"pull_number":7,"channel":"cli","head_sha":"zz","files":9}}`},
		{"e-manual", `{"payload":{"pull_number":7,"channel":"manual","head_sha":"h5","files":3}}`},
	} {
		if _, err := tx.Exec(`INSERT INTO review_checkpoint_publications VALUES(?,?,?,?)`, "pub-"+row[0], "p", row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := attachRunFiles(ctx, tx, "p", runs); err != nil {
		t.Fatal(err)
	}
	want := []int64{27, 1, -1, -1, -1}
	for i, run := range runs {
		got := int64(-1)
		if run.Files != nil {
			got = *run.Files
		}
		if got != want[i] {
			t.Errorf("run %s files = %d, want %d", run.SourceRunID, got, want[i])
		}
	}
}

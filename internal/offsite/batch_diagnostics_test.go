package offsite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestBatchDiagnosticsBoundedAndPrivate(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	ts[1].(*memoryTransport).corruptDownload = true
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	got, err := pushBatch(t.Context(), b, cs, ts)
	if err == nil || len(got.Destinations) != 3 || got.Destinations[0].Reason != "" || got.Destinations[1].Reason == "" || got.Destinations[2].Reason != "" {
		t.Fatal("diagnostics changed independent outcomes", got, err)
	}
	var selectors []string
	for _, c := range cs {
		selectors = append(selectors, c.SourceRoot, c.StateDir, c.Remote, c.RcloneConfig, c.InstanceID)
	}
	phases := map[string]int{}
	totals := 0
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var row map[string]any
		if json.Unmarshal([]byte(line), &row) != nil {
			t.Fatal(line)
		}
		for _, selector := range selectors {
			if selector != "" && containsDiagnosticSelector(row, selector) {
				t.Fatal("private selector in diagnostic")
			}
		}
		if row["msg"] == "Offsite batch phase outcome" {
			phases[row["phase"].(string)]++
			if row["duration_ms"].(float64) < 0 {
				t.Fatal(row)
			}
		}
		if row["msg"] == "Offsite batch transport totals" {
			totals++
			if row["calls"].(float64) < 0 || row["failures"].(float64) < 0 {
				t.Fatal(row)
			}
		}
	}
	if phases["destination"] != 3 || phases["source_inspection"] != 1 || phases["archive_pack"] != 1 || phases["archive_validation"] != 1 || totals != 12 {
		t.Fatal(phases, totals)
	}
}

func containsDiagnosticSelector(value any, selector string) bool {
	switch value := value.(type) {
	case string:
		return strings.Contains(value, selector)
	case map[string]any:
		for key, child := range value {
			if strings.Contains(key, selector) || containsDiagnosticSelector(child, selector) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if containsDiagnosticSelector(child, selector) {
				return true
			}
		}
	}
	return false
}

func TestDiagnosticSelectorChecksDecodedPaths(t *testing.T) {
	const private = "C:\\test\\offsite"
	wire, err := json.Marshal(map[string]any{"group": map[string]string{"value": private}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), private) || !containsDiagnosticSelector(decoded, private) {
		t.Fatal("privacy matcher does not handle JSON-escaped paths")
	}
}

type privateReadError struct {
	transport
	err error
}

func (tr privateReadError) read(context.Context, string) ([]byte, error) { return nil, tr.err }
func TestBatchTimingPreservesTransportErrorAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	tr := &batchTimedTransport{transport: memory()}
	_, err := tr.read(ctx, "PRIVATE_REMOTE_MISSING_RECEIPT")
	if err != notFound || tr.timings[0].calls != 1 || tr.timings[0].failures != 1 {
		t.Fatal(err, tr.timings)
	}
	finish := beginBatchPhase(ctx, 2, "destination")
	finish(err)
	providerErr := errors.New("PRIVATE_PROVIDER_ERROR_TEXT")
	tr.transport = privateReadError{transport: memory(), err: providerErr}
	if _, err := tr.read(t.Context(), "ordinary"); err != providerErr {
		t.Fatal(err)
	}
	beginBatchPhase(t.Context(), 2, "destination")(providerErr)
	tr.report(ctx, 2)
	if strings.Contains(logs.String(), "PRIVATE_REMOTE") || strings.Contains(logs.String(), providerErr.Error()) || !strings.Contains(logs.String(), `"cancelled":true`) {
		t.Fatal(logs.String())
	}
}

func TestBatchDiagnosticsReportDestinationCancellationWithParentStillLive(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	beginBatchPhase(t.Context(), 1, "destination")(failure("offsite_cancelled"))
	beginBatchPhase(t.Context(), 2, "destination")(failure("offsite_transport_failed"))
	dec := json.NewDecoder(&logs)
	for i := 0; i < 4; i++ {
		var row map[string]any
		if err := dec.Decode(&row); err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 && (row["msg"] != "Offsite batch phase outcome" || row["cancelled"] != (i == 1)) {
			t.Fatal(row)
		}
	}
}

func TestBatchMetadataDiagnosticCountsArchiveAndReceiptProbes(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	fixture := &completeRetirementProbe{retentionAbsenceFixture: &retentionAbsenceFixture{memoryTransport: memory(), absent: true}, receiptMissing: true}
	tr := &batchTimedTransport{transport: fixture}
	if ok, err := tr.archiveAbsent(t.Context(), "PRIVATE_ARCHIVE"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := tr.receiptAbsent(t.Context(), "PRIVATE_RECEIPT"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	tr.report(t.Context(), 0)
	var probes int
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row["operation"] == "probe_remote_metadata" {
			probes++
			if row["calls"] != float64(2) || row["failures"] != float64(0) {
				t.Fatal("incomplete metadata probe totals", row)
			}
		}
	}
	if probes != 1 || strings.Contains(logs.String(), "probe_archive_metadata") || strings.Contains(logs.String(), "PRIVATE_") {
		t.Fatal("mixed probe diagnostic was mislabeled or exposed object keys")
	}
}

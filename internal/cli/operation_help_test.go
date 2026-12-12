package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func TestOperationHelpIsOfflineBoundedAndDoesNotReadFiles(t *testing.T) {
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer service.Close()
	path := filepath.Join(t.TempDir(), "profiles.json")
	before := []byte("PRIVATE_INVALID_PROFILE")
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"jobs help", "inbox help", "notes help", "jobs read", "jobs revision", "inbox read", "inbox thread", "notes read", "notes revision", "jobs history", "jobs progress-history", "jobs create", "jobs update", "jobs status", "jobs checklist-set", "jobs checklist-item", "inbox send", "inbox ack", "inbox seen", "notes list", "notes add", "notes update", "reviews evidence", "reviews adjudication", "reviews route-create", "reviews route", "reviews routes", "reviews route-decide", "reviews route-fix", "map update", "publication prepare", "reviews request", "reviews start", "reviews run-read", "reviews operation", "reviews runs", "reviews fix", "reviews decide", "reviews decide-batch", "reviews fix-batch", "reviews finalize", "reviews publish", "reviews publication", "reviews publication-recover", "reviews source-operation", "reviews rounds read", "reviews rounds grant", "reviews rounds close", "reviews rounds taper"} {
		spellings := [][]string{append(strings.Fields(operation), "--help"), append([]string{"help"}, strings.Fields(operation)...)}
		if operation == "inbox help" || operation == "notes help" {
			group := strings.Fields(operation)[0]
			spellings = append(spellings, []string{group, "help"}, []string{group, "--help"}, []string{"help", group})
		}
		for _, spelling := range spellings {
			for _, profilePath := range []string{path, filepath.Join(t.TempDir(), "missing.json")} {
				args := append([]string{"--profile=bound-role", "--profiles-file", profilePath}, spelling...)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				var stdout, stderr bytes.Buffer
				code := RunContext(ctx, args, map[string]string{"FC_SERVER": service.URL}, &stdout, &stderr)
				var result operationHelpResponse
				if code != ExitSuccess || stderr.Len() != 0 || stdout.Len() > 4096 || json.Unmarshal(stdout.Bytes(), &result) != nil || !strings.Contains(result.Usage, operation) || len(result.Required)+len(result.Optional) == 0 || len(result.Semantics) == 0 || result.Example == "" {
					t.Fatalf("%v: code=%d stdout=%s stderr=%s", args, code, &stdout, &stderr)
				}
				if strings.Contains(stdout.String(), profilePath) || strings.Contains(stdout.String(), service.URL) || strings.Contains(stdout.String(), string(before)) {
					t.Fatal("help leaked selected configuration")
				}
			}
		}
	}
	if requests.Load() != 0 {
		t.Fatal("help contacted a service")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatal("help changed configuration", err)
	}
}

func TestOperationHelpRequiresExactGrammarAndValidGlobalFlags(t *testing.T) {
	for _, args := range [][]string{
		{"jobs", "update", "--help", "extra"}, {"jobs", "update", "--help=true"},
		{"jobs", "update", "--help", "--profile=a", "--profile=b"},
		{"jobs", "update", "--help", "--profile"},
		{"jobs", "update", "--help", "--profiles-file="},
		{"jobs", "update", "--help", "--profile= padded "},
		{"jobs", "update", "--help", "--profiles-file=bad\npath"},
		{"help", "jobs", "update", "--unknown"}, {"help", "unknown", "operation"},
		{"notes", "update", "NOTE_ID", "--help"},
		{"notes", "list", "--help", "extra"}, {"notes", "list", "--help=true"},
		{"publication", "prepare", "--file", "/private/not-read", "--help"},
		{"inbox", "help", "extra"}, {"help", "inbox", "extra"}, {"inbox", "--help=true"}, {"inbox", "--help", "--unknown"},
		{"notes", "help", "extra"}, {"help", "notes", "extra"}, {"notes", "--help=true"}, {"notes", "--help", "--profiles-file="},
		{"reviews", "help", "extra"}, {"help", "reviews", "extra"},
		{"reviews", "--help", "--unknown"}, {"reviews", "help", "--profile= padded "},
		{"reviews", "rounds", "grant", "--help", "--pr", "42"},
		{"reviews", "rounds", "close", "--help=true"},
		{"reviews", "rounds", "close", "--pr", "42", "--help"},
		{"reviews", "rounds", "grant", "--expect-revision", "null", "--help"},
		{"help", "reviews", "rounds", "grant", "extra"},
		{"help", "reviews", "rounds", "close", "--key", "not-a-help-option"},
		{"help", "reviews", "rounds", "unknown"},
	} {
		var stdout, stderr bytes.Buffer
		if code := RunContext(t.Context(), args, nil, &stdout, &stderr); code != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "invalid_arguments") {
			t.Fatalf("%v: %d %s %s", args, code, &stdout, &stderr)
		}
	}
}

func TestReviewHelpDiscoveryIsLocalAndKeepsOperationSemantics(t *testing.T) {
	for _, args := range [][]string{{"reviews", "help"}, {"reviews", "--help"}, {"help", "reviews"}} {
		args = append(args, "--profiles-file", filepath.Join(t.TempDir(), "missing.json"), "--profile", "bound")
		var stdout, stderr bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var result operationHelpResponse
		if code := RunContext(ctx, args, nil, &stdout, &stderr); code != ExitSuccess || stderr.Len() != 0 || stdout.Len() > 4096 || json.Unmarshal(stdout.Bytes(), &result) != nil || result.Usage != "<bound launcher> reviews help" || !strings.Contains(stdout.String(), "publish --help") || !strings.Contains(stdout.String(), "scheduling --help") || !strings.Contains(stdout.String(), "activity --help") {
			t.Fatalf("review help read configuration or failed discovery: %v %s %s", args, &stdout, &stderr)
		}
	}
	evidence := "review_evidence_0123456789abcdef0123456789abcdef"
	for _, args := range [][]string{
		{"reviews", "decide", evidence, "--key", "decision", "--expect-revision", "0", "--finding", "0", "--disposition", "accepted", "--reason", "Verified against current source"},
		{"reviews", "decide", evidence, "--key", "decision", "--expect-revision", "2", "--finding", "0", "--disposition", "rejected", "--reason", "Wrong target", "--expect-route-revision", "1"},
		{"reviews", "finalize", evidence, "--key", "finalize", "--expect-revision", "2"},
		{"reviews", "publish", evidence, "--key", "checkpoint", "--expect-revision", "3", "--wait-seconds", "0"},
	} {
		call, ok := parseInvocation(args)
		if !ok || call.mutation == nil || call.helpOperation != "" || call.mutation.operation != "reviews "+args[1] {
			t.Fatalf("help advertises invalid or misdirected edit: %v", args)
		}
	}
	for operation, expected := range map[string][]string{
		"reviews decide":       {"accepted|rejected", "zero-based", "--expect-route-revision", "route-create", "queues a GitHub summary", "does not wait for GitHub"},
		"reviews finalize":     {"finalize automatically", "current already-finalized revision", "freezes the original counts", "await fixes"},
		"reviews route-create": {"enrolled PR", "never a worker or job", "source adjudication revision", "--expect-route-revision", "source_revision", "No provider"},
		"reviews route":        {"superseded history", "route revision", "source adjudication revision", "Provider-free"},
		"reviews routes":       {"incoming routes", "default 5", "has_more", "without automatic pagination"},
		"reviews route-decide": {"receiving-route revision", "Acceptance without fix proof remains pending", "No provider"},
		"reviews route-fix":    {"receiving-route revision", "active accepted route", "--expect-sha=", "No provider"},
		"reviews publish":      {"GitHub", "current source adjudication", "pending receipt", "reviews publication"},
	} {
		help, ok := operationHelp(operation)
		b, _ := json.Marshal(help)
		if !ok {
			t.Fatal("missing review help", operation)
		}
		for _, term := range expected {
			if !strings.Contains(string(b), term) {
				t.Fatalf("%s omits essential semantic %q", operation, term)
			}
		}
	}
}

func TestRunHelpDescribesCompactAdapterAndRetainedRunIdentity(t *testing.T) {
	call, ok := parseInvocation([]string{"reviews", "runs", "42", "--snapshot", "review_snapshot_0123456789abcdef0123456789abcdef", "--limit", "2", "--cursor", "retained-page"})
	if !ok || call.mutation != nil || call.pullNumber != 42 || call.limit != 2 || call.cursor != "retained-page" || call.helpOperation != "" {
		t.Fatal("help example does not select the bounded stored run read")
	}
	help, ok := operationHelp("reviews runs")
	if !ok || !strings.Contains(strings.Join(help.Semantics, " "), "omit unrelated workspace-origin") || !strings.Contains(strings.Join(help.Semantics, " "), "API retains") || !strings.Contains(strings.Join(help.Semantics, " "), "original native operation/evidence anchors") || !strings.Contains(strings.Join(help.Semantics, " "), "Snapshot identity, revision and continuation") {
		t.Fatal("run help lost the adapter/API boundary or retained run identity")
	}
}

func TestExpandedOperationHelpExamplesMatchRealParsers(t *testing.T) {
	for _, args := range [][]string{
		{"reviews", "rounds", "read", "--pr", "42", "--channel", "cli"},
		{"reviews", "rounds", "taper", "--pr", "42", "--channel", "hosted", "--expect-revision", "2", "--taper", "2", "--key", "hosted-taper"},
		{"reviews", "rounds", "grant", "--pr", "42", "--channel", "hosted", "--expect-revision", "1", "--min", "2", "--max", "3", "--key", "hosted-42-grant"},
		{"reviews", "rounds", "grant", "--pr", "42", "--channel", "cli", "--expect-revision", "0", "--exact", "2", "--key", "cli-42-exact"},
		{"reviews", "rounds", "close", "--pr", "42", "--channel", "cli", "--expect-revision", "2", "--key", "cli-42-close"},
		{"jobs", "status", "job_0123456789abcdef0123456789abcdef"},
		{"reviews", "operation", "review_operation_0123456789abcdef0123456789abcdef", "--wait-seconds", "40", "--diagnostics"},
		{"reviews", "queue", "--active", "--limit", "20"},
		{"reviews", "evidence", "review_evidence_0123456789abcdef0123456789abcdef"},
		{"reviews", "adjudication", "review_evidence_0123456789abcdef0123456789abcdef"},
		{"reviews", "route-create", "review_evidence_0123456789abcdef0123456789abcdef", "--finding", "0", "--target-pr", "84", "--expect-revision", "2", "--reason", "Owned by the receiving PR", "--key", "route-create-1"},
		{"reviews", "route", "review_route_0123456789abcdef0123456789abcdef"},
		{"reviews", "routes", "--pr", "84", "--limit", "5"},
		{"reviews", "route-decide", "review_route_0123456789abcdef0123456789abcdef", "--expect-revision", "1", "--disposition", "accepted", "--reason", "Verified receiving scope", "--key", "route-decision-1"},
		{"reviews", "route-fix", "review_route_0123456789abcdef0123456789abcdef", "--expect-revision", "2", "--expect-sha=", "--fix-sha", "0123456789abcdef0123456789abcdef01234567", "--proof", "Verified published fix", "--key", "route-fix-1"},
	} {
		call, ok := parseInvocation(args)
		if !ok || call.command == "help" || call.helpOperation != "" {
			t.Fatal("help example does not select its real operation", args)
		}
	}
	for _, operation := range []string{"reviews decide-batch", "reviews fix-batch"} {
		help, ok := operationHelp(operation)
		body, err := json.Marshal(help.FileExample)
		if !ok || err != nil {
			t.Fatal("missing batch file example", operation, err)
		}
		if operation == "reviews decide-batch" {
			_, err = client.DecodeReviewDecisionBatchRequest(body)
		} else {
			_, err = client.DecodeReviewFixBatchRequest(body)
		}
		if err != nil {
			t.Fatal("help batch example violates strict file contract", operation, err)
		}
		path := filepath.Join(t.TempDir(), "selected.json")
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		args := append(strings.Fields(operation), "review_evidence_0123456789abcdef0123456789abcdef", "--file", path, "--key", "selected-batch-1")
		if call, ok := parseInvocation(args); !ok || call.mutation == nil || call.mutation.operation != operation || call.command == "help" {
			t.Fatal("help batch example does not select one file-backed mutation", args)
		}
	}
}

func TestExpandedOperationHelpExplainsGuardsAndCompactReads(t *testing.T) {
	for operation, expected := range map[string][]string{
		"reviews help":         {"reviews decide-batch --help", "reviews fix-batch --help"},
		"reviews rounds":       {"reviews rounds read --help", "reviews rounds grant --help", "reviews rounds close --help", "reviews rounds taper --help"},
		"reviews rounds grant": {"--expect-revision", "--expected-revision", "do not combine revision flags", "--max", "--min", "--exact", "beyond the current round", "complete-unfinalized", "Preserves earned dry streak", "after taper", "without provider dispatch", "same key, exact request"},
		"reviews rounds taper": {"--expect-revision", "--expected-revision", "do not combine revision flags", "--taper", "1-1000", "Preserves minimum", "does not reopen", "No provider dispatch", "same key, exact request"},
		"reviews rounds close": {"--expect-revision", "--expected-revision", "do not combine revision flags", "Does not cancel", "Preserves earned dry streak", "no provider dispatch", "same key, exact request"},
		"reviews decide-batch": {"2 MiB", "1-100", "unique", "reason", "expected_route_revision", "atomically", "rolls back", "implicit finalization", "same key, exact request"},
		"reviews fix-batch":    {"expected_sha", "explicit empty string", "proof_note", "accepted source findings", "same key, exact request"},
		"jobs status":          {"progress_summary", "1024", "512", "truncation flags", "evidence_count", "without brief", "jobs read"},
		"reviews operation":    {"--diagnostics", "compact status", "stage, reason", "evidence_id", "next_action", "0-900", "refused local database read admission", "original selected deadline", "does not prove the provider is still running", "publication-safe fixes", "do not repost or grant credit"},
		"reviews queue":        {"--active", "before pagination", "scalar", "merged/closed history", "same view", "without provider work"},
	} {
		help, ok := operationHelp(operation)
		body, _ := json.Marshal(help)
		if !ok {
			t.Fatal("missing selected operation help", operation)
		}
		for _, term := range expected {
			if !strings.Contains(string(body), term) {
				t.Fatalf("%s omits %q", operation, term)
			}
		}
	}
}

func TestOperationErrorsPointToSelectedHelpWithoutEchoingArguments(t *testing.T) {
	for _, operation := range []string{"jobs read", "jobs revision", "inbox read", "inbox thread", "notes read", "notes revision", "jobs create", "jobs update", "jobs checklist-item", "inbox send", "inbox ack", "inbox seen", "notes list", "notes add", "notes update", "reviews evidence", "reviews adjudication", "reviews route-create", "reviews route", "reviews routes", "reviews route-decide", "reviews route-fix", "map update", "publication prepare", "reviews fix", "reviews decide", "reviews finalize", "reviews publish", "reviews publication", "reviews publication-recover", "reviews source-operation", "reviews runs"} {
		var stdout, stderr bytes.Buffer
		args := append(strings.Fields(operation), "--private-typo=DO_NOT_ECHO")
		if code := RunContext(t.Context(), args, map[string]string{"FC_PROFILE": "missing"}, &stdout, &stderr); code != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), operation+" --help") || strings.Contains(stderr.String(), "DO_NOT_ECHO") {
			t.Fatalf("%v: %d %s %s", args, code, &stdout, &stderr)
		}
	}
}

func TestHelpLookingFieldValuesAreStillData(t *testing.T) {
	id := "job_0123456789abcdef0123456789abcdef"
	note := "note_0123456789abcdef0123456789abcdef"
	for _, args := range [][]string{
		{"jobs", "update", id, "--expect-revision", "1", "--key", "test", "--brief", "--help"},
		{"jobs", "update", id, "--expect-revision=1", "--key=test", "--next=--help"},
		{"inbox", "send", "--to", "worker_0123456789abcdef0123456789abcdef", "--key", "test", "--body", "--help"},
		{"inbox", "send", "--to", "worker_0123456789abcdef0123456789abcdef", "--key=test", "--body=--help"},
		{"notes", "add", "--key", "test", "--body", "--help"},
		{"notes", "update", note, "--expect-revision", "1", "--key", "test", "--body", "--help"},
	} {
		call, ok := parseInvocation(args)
		if !ok || call.command == "help" || call.helpOperation != "" {
			t.Fatalf("ordinary help-looking data changed interpretation: %v", args)
		}
		var stdout, stderr bytes.Buffer
		// A normal command reaches profile selection rather than local help.
		if code := RunContext(context.Background(), args, nil, &stdout, &stderr); code != ExitConfig || stdout.Len() != 0 || !strings.Contains(stderr.String(), "profile_required") {
			t.Fatalf("%v: %d %s %s", args, code, &stdout, &stderr)
		}
	}
}

func TestOperationHelpExamplesMatchRealParsers(t *testing.T) {
	id := "job_0123456789abcdef0123456789abcdef"
	note := "note_0123456789abcdef0123456789abcdef"
	mapID := "map_0123456789abcdef0123456789abcdef"
	for _, args := range [][]string{
		{"jobs", "update", id, "--expect-revision", "3", "--key", "job-next-1", "--next", "Run focused validation"},
		{"notes", "add", "--body", "Revisit after the API settles", "--key", "reminder-1"},
		{"notes", "update", note, "--expect-revision", "2", "--key", "reminder-consumed-1", "--status", "consumed"},
		{"map", "update", mapID, "--expect-revision", "3", "--file", filepath.Join(t.TempDir(), "changes.json"), "--key", "project-state-1"},
		{"publication", "prepare", "--file", filepath.Join(t.TempDir(), "changes.json"), "--output", filepath.Join(t.TempDir(), "approved.json")},
	} {
		if _, ok := parseInvocation(args); !ok {
			t.Fatalf("documented example refused: %v", args)
		}
	}
	mapHelp, _ := operationHelp("map update")
	mapRaw, _ := json.Marshal(mapHelp.FileExample)
	if _, err := client.DecodeProjectMapChanges(mapRaw); err != nil {
		t.Fatal("documented map file refused", err)
	}
	pubHelp, _ := operationHelp("publication prepare")
	pubRaw, _ := json.Marshal(pubHelp.FileExample)
	if _, err := client.DecodePublicationChanges(pubRaw); err != nil {
		t.Fatal("documented publication plan refused", err)
	}
}

func TestOperationHelpAdvertisedEditsReachExistingSemantics(t *testing.T) {
	job := "job_0123456789abcdef0123456789abcdef"
	worker := "worker_0123456789abcdef0123456789abcdef"
	note := "note_0123456789abcdef0123456789abcdef"
	for _, edit := range [][]string{
		{"--title", "A useful title"}, {"--brief", ""}, {"--worker", worker}, {"--worker", ""},
		{"--status", "active"}, {"--status", "blocked"}, {"--status", "parked"}, {"--status", "completed"},
		{"--progress", ""}, {"--next", ""}, {"--blocker", ""}, {"--evidence", ""},
		{"--evidence", "first", "--evidence", "second"},
	} {
		args := append([]string{"jobs", "update", job, "--expect-revision", "2", "--key", "edit"}, edit...)
		if call, ok := parseInvocation(args); !ok || call.mutation == nil || call.command == "help" {
			t.Fatalf("advertised job edit refused: %v", args)
		}
	}
	bodyPath := filepath.Join(t.TempDir(), "body.txt")
	if err := os.WriteFile(bodyPath, []byte("Retained reminder"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, edit := range [][]string{
		{"--worker", worker}, {"--clear-worker"}, {"--job", job}, {"--clear-job"},
		{"--phase", "later"}, {"--clear-phase"}, {"--kind", "reminder"}, {"--kind", "source"},
		{"--body", "Updated reminder"}, {"--body-file", bodyPath},
		{"--status", "pending"}, {"--status", "consumed"}, {"--status", "dismissed", "--reason", "No longer relevant"},
		{"--reason", ""},
	} {
		args := append([]string{"notes", "update", note, "--expect-revision", "2", "--key", "edit"}, edit...)
		if call, ok := parseInvocation(args); !ok || call.notes == nil || call.command == "help" {
			t.Fatalf("advertised note edit refused: %v", args)
		}
	}
	// Body-file choice and explicit non-worker scopes are also valid on add.
	for _, args := range [][]string{
		{"notes", "add", "--key", "add", "--body-file", bodyPath},
		{"notes", "add", "--key", "add", "--body", "Reminder", "--clear-worker", "--job", job},
		{"notes", "add", "--key", "add", "--body", "Reminder", "--clear-worker", "--job", job, "--phase", "later", "--kind", "source"},
	} {
		if _, ok := parseInvocation(args); !ok {
			t.Fatalf("advertised note creation refused: %v", args)
		}
	}
}

func TestUnknownReviewSubgroupPointsToOfflineSiblingHelp(t *testing.T) {
	for _, args := range [][]string{{"reviews", "controls", "--help"}, {"help", "reviews", "controls"}, {"reviews", "controls"}, {"reviews", "roundz", "--help"}} {
		args = append([]string{"--profiles-file", filepath.Join(t.TempDir(), "missing.json"), "--profile", "bound"}, args...)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var stdout, stderr bytes.Buffer
		code := RunContext(ctx, args, nil, &stdout, &stderr)
		if code != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "invalid_arguments") || !strings.Contains(stderr.String(), "reviews --help") || !strings.Contains(stderr.String(), "reviews rounds --help") {
			t.Fatalf("%v: %d %s %s", args, code, &stdout, &stderr)
		}
	}
}

func TestEvidenceReadIDErrorsAreSpecificOfflineAndDoNotEchoInput(t *testing.T) {
	for _, command := range []string{"evidence", "adjudication", "assess"} {
		for _, id := range []string{strings.Repeat("a", 32), "review_evidence_" + strings.Repeat("A", 32), "review_evidence_" + strings.Repeat("b", 31), "PRIVATE_DO_NOT_ECHO"} {
			args := []string{"--profiles-file", filepath.Join(t.TempDir(), "missing.json"), "--profile", "bound", "reviews", command, id}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var stdout, stderr bytes.Buffer
			code := RunContext(ctx, args, nil, &stdout, &stderr)
			if code != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "review_evidence_") || !strings.Contains(stderr.String(), "32 lowercase hexadecimal") || !strings.Contains(stderr.String(), "reviews "+command+" --help") || strings.Contains(stderr.String(), id) {
				t.Fatalf("%s: %d %s %s", command, code, &stdout, &stderr)
			}
		}
	}
}

func TestManagementGroupHelpIsStructuredAndLocal(t *testing.T) {
	for _, tc := range []struct {
		group, documentation string
		operations           []string
	}{
		{"credentials", "docs/local-api.md", []string{"credentials grant --help", "credentials update --help", "credentials revoke --help"}},
		{"workers", "docs/worker-pause.md", []string{"workers create --help", "workers retirement --help", "workers retire --help", "workers list --help", "workers pause-state --help", "workers pause --help", "workers resume --help", "workers pause-history --help"}},
	} {
		for _, spelling := range [][]string{{tc.group, "help"}, {tc.group, "--help"}, {"help", tc.group}} {
			t.Run(strings.Join(spelling, "/"), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				var out, errout bytes.Buffer
				args := append([]string{"--profiles-file", filepath.Join(t.TempDir(), "missing-private-profile.json")}, spelling...)
				code := RunContext(ctx, args, nil, &out, &errout)
				if code != ExitSuccess || errout.Len() != 0 || out.Len() > 4096 || strings.Contains(out.String(), "private-profile") {
					t.Fatalf("local group help: code=%d stdout=%s stderr=%s", code, &out, &errout)
				}
				var help operationHelpResponse
				if err := json.Unmarshal(out.Bytes(), &help); err != nil {
					t.Fatalf("help must be a structured object: %v; stdout=%s", err, &out)
				}
				if help.Usage != "<bound launcher> "+tc.group+" help" || help.Required == nil || len(help.Required) != 0 || help.Optional == nil || len(help.Semantics) == 0 || help.Documentation != tc.documentation {
					t.Fatalf("group help lost its command contract: %+v", help)
				}
				for _, operation := range tc.operations {
					if !slices.Contains(help.Optional, operation) {
						t.Errorf("group help omits %q: %+v", operation, help)
					}
				}
			})
		}
	}
}

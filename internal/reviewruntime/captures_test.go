package reviewruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprocess"
)

func captureTestRecord(capture reviewprocess.Capture) CaptureRecord {
	return CaptureRecord{Capture: capture, StartedAt: time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC), FinishedAt: time.Date(2026, 1, 2, 3, 4, 6, 987654321, time.UTC)}
}

func newTestCaptureStore(t *testing.T) (*CaptureStore, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "captures")
	store, err := NewCaptureStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return store, root
}

func requireCaptureError(t *testing.T, err error, code string) {
	t.Helper()
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("wanted safe %s, got %v", code, err)
	}
	for _, secret := range []string{"synthetic-private-token", "private-capture-path"} {
		if strings.Contains(fmt.Sprintf("%+v %#v", err, err), secret) {
			t.Fatal("error exposed private material")
		}
	}
}

func TestCaptureDiskAttributionRequiresWrappedFilesystemErrno(t *testing.T) {
	type errnoCase struct {
		err  error
		code string
	}
	var cases []errnoCase
	switch runtime.GOOS {
	case "linux":
		cases = []errnoCase{{syscall.Errno(28), "capture_disk_full"}, {syscall.Errno(122), "capture_disk_quota"}}
	case "windows":
		cases = []errnoCase{{syscall.Errno(112), "capture_disk_full"}, {syscall.Errno(39), "capture_disk_full"}, {syscall.Errno(1816), "capture_disk_quota"}}
	default:
		t.Skip("fixture errno values cover Linux and Windows")
	}
	for _, test := range cases {
		err := fmt.Errorf("write private-capture-path: %w", test.err)
		failure := captureStorageFailure(err)
		requireCaptureError(t, failure, test.code)
		if got := cliCaptureRetentionFailureReason(failure); got != test.code {
			t.Fatalf("safe disk reason did not reach CLI retention status: got %q want %q", got, test.code)
		}
	}

	for _, err := range []error{
		errors.New("child process reported ENOSPC at /private-capture-path"),
		errors.New("child process reported out of memory"),
		&reviewprocess.Error{FailureStage: reviewprocess.FailureStageCommandNotStarted, Code: "process_failed"},
	} {
		if got := captureDiskFailureCode(err); got != "" {
			t.Fatalf("non-filesystem evidence inferred a disk fault: %q", got)
		}
		requireCaptureError(t, captureStorageFailure(err), "capture_unavailable")
		if got := cliCaptureRetentionFailureReason(err); got != "capture_retention_failed" {
			t.Fatalf("unknown retention failure changed reason: %q", got)
		}
	}
}

func TestCaptureRoundTripAndImmutableReference(t *testing.T) {
	store, root := newTestCaptureStore(t)
	if strings.Contains(fmt.Sprintf("%v %#v", store, store), root) {
		t.Fatal("store formatting exposed its path")
	}
	for i, input := range []reviewprocess.Capture{
		{Stdout: []byte{0, 255, 0xc0, '\n', '"'}, Stderr: []byte("synthetic-private-token\x00"), ExitCode: -1, Started: true},
		{Stdout: []byte{}, Stderr: []byte{}, ExitCode: 0, Started: false},
		{Stdout: []byte("failure retained honestly"), Stderr: []byte("error"), ExitCode: 255, Started: true},
	} {
		id := fmt.Sprintf("attempt-%d", i)
		ref, err := store.Save(context.Background(), id, captureTestRecord(input))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, id+".json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(data)
		if ref.SHA256 != hex.EncodeToString(digest[:]) || ref.ID != "review_capture_"+ref.SHA256[:32] || ref.Bytes != int64(len(data)) {
			t.Fatalf("reference does not identify exact envelope bytes: %+v", ref)
		}
		if strings.Contains(fmt.Sprint(ref), root) || strings.Contains(fmt.Sprint(ref), "synthetic-private-token") {
			t.Fatal("reference exposed private material")
		}
		loaded, readRef, err := store.Read(context.Background(), id)
		if err != nil || !reflect.DeepEqual(loaded, captureTestRecord(input)) || readRef != ref {
			t.Fatalf("round trip changed capture or reference: %+v %v", loaded, err)
		}
		before, _ := os.Stat(path)
		again, err := store.Save(context.Background(), id, captureTestRecord(input))
		after, _ := os.Stat(path)
		if err != nil || again != ref || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
			t.Fatal("exact retry replaced the artifact")
		}
		changed := input
		changed.ExitCode = 1
		_, err = store.Save(context.Background(), id, captureTestRecord(changed))
		requireCaptureError(t, err, "capture_conflict")
		unchanged, _ := os.ReadFile(path)
		if !bytes.Equal(data, unchanged) {
			t.Fatal("conflict modified immutable bytes")
		}
		if runtime.GOOS != "windows" && after.Mode().Perm() != 0600 {
			t.Fatal("capture is not private")
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 3 {
		t.Fatalf("temporary files leaked: %d entries", len(entries))
	}
}

func TestCaptureConcurrentNoReplace(t *testing.T) {
	for _, different := range []bool{false, true} {
		t.Run(fmt.Sprint(different), func(t *testing.T) {
			store, root := newTestCaptureStore(t)
			start := make(chan struct{})
			type result struct {
				ref CaptureReference
				err error
			}
			results := make(chan result, 2)
			for i := 0; i < 2; i++ {
				go func(i int) {
					<-start
					output := "same"
					if different {
						output = fmt.Sprint(i)
					}
					ref, err := store.Save(context.Background(), "concurrent", captureTestRecord(reviewprocess.Capture{Stdout: []byte(output), Started: true}))
					results <- result{ref, err}
				}(i)
			}
			close(start)
			a, b := <-results, <-results
			if !different {
				if a.err != nil || b.err != nil || a.ref != b.ref {
					t.Fatalf("same capture lost idempotence: %v %v", a.err, b.err)
				}
			} else {
				if a.err != nil {
					a, b = b, a
				}
				if a.err != nil {
					t.Fatal("no immutable winner")
				}
				requireCaptureError(t, b.err, "capture_conflict")
			}
			_, retained, err := store.Read(context.Background(), "concurrent")
			if err != nil || retained != a.ref {
				t.Fatal("retained artifact differs from winner")
			}
			entries, _ := os.ReadDir(root)
			if len(entries) != 1 {
				t.Fatal("concurrent save left disposable files")
			}
		})
	}
}

func TestCaptureCancellationAndInputBounds(t *testing.T) {
	store, root := newTestCaptureStore(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := store.Save(cancelled, "cancelled", captureTestRecord(reviewprocess.Capture{}))
	requireCaptureError(t, err, "capture_unavailable")
	_, _, err = store.Read(cancelled, "cancelled")
	requireCaptureError(t, err, "capture_unavailable")
	for _, id := range []string{"", "../escape", "nested/file", "a.b", "a b", "é", strings.Repeat("a", 129), "a\x00b"} {
		_, err := store.Save(context.Background(), id, captureTestRecord(reviewprocess.Capture{}))
		requireCaptureError(t, err, "validation_failed")
		_, _, err = store.Read(context.Background(), id)
		requireCaptureError(t, err, "validation_failed")
	}
	for _, input := range []reviewprocess.Capture{
		{Stdout: make([]byte, maxCaptureStdout+1)}, {Stderr: make([]byte, maxCaptureStderr+1)}, {ExitCode: -2},
	} {
		_, err := store.Save(context.Background(), "bad", captureTestRecord(input))
		requireCaptureError(t, err, "validation_failed")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatal("invalid or cancelled input created artifacts")
	}
	// Exercise the actual byte limits, including base64 expansion on disk.
	input := reviewprocess.Capture{Stdout: bytes.Repeat([]byte{255}, maxCaptureStdout), Stderr: bytes.Repeat([]byte{0}, maxCaptureStderr), ExitCode: -1, Started: true}
	ref, err := store.Save(context.Background(), strings.Repeat("a", 128), captureTestRecord(input))
	if err != nil || ref.Bytes > maxCaptureFile {
		t.Fatalf("maximum capture rejected: %v", err)
	}
	loaded, _, err := store.Read(context.Background(), strings.Repeat("a", 128))
	if err != nil || !reflect.DeepEqual(loaded, captureTestRecord(input)) {
		t.Fatal("maximum capture did not round trip")
	}
}

func TestCaptureRejectsMalformedRetainedArtifactsWithoutReplacement(t *testing.T) {
	store, root := newTestCaptureStore(t)
	const valid = `{"version":2,"attempt_id":"bad","started_at":"2026-01-02T03:04:05.123456789Z","finished_at":"2026-01-02T03:04:06.987654321Z","capture":{"stdout":"","stderr":"","exit_code":0,"started":false}}`
	cases := []string{
		`{"version":1,"attempt_id":"bad","capture":{"stdout":"","stderr":"","exit_code":0,"started":false}}`,
		`{`, valid + `{}`, string(append([]byte(valid), 255)), strings.Replace(valid, `"version":2`, `"version":3`, 1),
		strings.Replace(valid, `"version":2`, `"version":2,"version":2`, 1),
		strings.Replace(valid, `"version"`, `"Version"`, 1),
		strings.Replace(valid, `"stdout":""`, `"Stdout":""`, 1),
		strings.Replace(valid, `"stdout":""`, `"stdout":"","Stdout":""`, 1),
		strings.Replace(valid, `"version":2`, `"version":null`, 1),
		strings.Replace(valid, `"attempt_id":"bad"`, `"attempt_id":null`, 1),
		strings.Replace(valid, `"attempt_id":"bad"`, `"attempt_id":"other"`, 1),
		strings.Replace(valid, `"stdout":""`, `"stdout":"\ud800"`, 1),
		strings.Replace(valid, `"stdout":""`, `"stdout":"not base64"`, 1),
		strings.Replace(valid, `"exit_code":0`, `"exit_code":4294967296`, 1),
		strings.Replace(valid, `"capture":{`, `"unknown":true,"capture":{`, 1),
	}
	for _, field := range []string{"started_at", "finished_at"} {
		value := "2026-01-02T03:04:05.123456789Z"
		if field == "finished_at" {
			value = "2026-01-02T03:04:06.987654321Z"
		}
		pair := fmt.Sprintf(`"%s":"%s"`, field, value)
		cases = append(cases, strings.Replace(valid, pair+",", "", 1), strings.Replace(valid, pair, `"`+field+`":null`, 1), strings.Replace(valid, pair, pair+","+pair, 1), strings.Replace(valid, pair, `"`+strings.ToUpper(field)+`":"`+value+`"`, 1))
		for _, badTime := range []string{"", "not a timestamp", "0001-01-01T00:00:00Z", "0000-01-01T00:00:00Z", "10000-01-01T00:00:00Z", "2026-13-02T03:04:05Z", "2026-01-02T03:04:05+00:00", "2026-01-02T03:04:05.000Z", "2026-01-02T03:04:05.1234567891Z"} {
			cases = append(cases, strings.Replace(valid, pair, `"`+field+`":"`+badTime+`"`, 1))
		}
	}
	cases = append(cases, strings.Replace(valid, "2026-01-02T03:04:06.987654321Z", "2026-01-02T03:04:04Z", 1))
	for _, field := range []string{`"stdout":""`, `"stderr":""`, `"exit_code":0`, `"started":false`} {
		name := strings.SplitN(field, ":", 2)[0]
		cases = append(cases, strings.Replace(valid, field, name+":null", 1))
		missing := strings.Replace(valid, field+",", "", 1)
		if missing == valid {
			missing = strings.Replace(valid, ","+field, "", 1)
		}
		cases = append(cases, missing)
	}
	cases = append(cases, strings.Replace(valid, `,"started":false`, "", 1), strings.Replace(valid, `"capture":{"stdout":"","stderr":"","exit_code":0,"started":false}`, `"capture":null`, 1))
	for i, raw := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			path := filepath.Join(root, "bad.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			before, _ := os.Stat(path)
			_, _, err := store.Read(context.Background(), "bad")
			requireCaptureError(t, err, "capture_unavailable")
			_, err = store.Save(context.Background(), "bad", captureTestRecord(reviewprocess.Capture{}))
			requireCaptureError(t, err, "capture_unavailable")
			after, _ := os.Stat(path)
			got, _ := os.ReadFile(path)
			if !bytes.Equal(got, []byte(raw)) || !os.SameFile(before, after) {
				t.Fatal("corrupt final artifact replaced")
			}
		})
	}
	path := filepath.Join(root, "oversize.json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxCaptureFile + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Read(context.Background(), "oversize")
	requireCaptureError(t, err, "capture_unavailable")
}

func TestCaptureTimingCanonicalReopenAndImmutableReplay(t *testing.T) {
	store, root := newTestCaptureStore(t)
	input := captureTestRecord(reviewprocess.Capture{Stdout: []byte{0, 255, '\n'}, Stderr: []byte("synthetic stderr"), ExitCode: -1, Started: false})
	// Equivalent instants, including a non-UTC input zone, have one canonical
	// persisted identity. The process-start flag is independent of timing.
	input.StartedAt = input.StartedAt.In(time.FixedZone("fixture", 13*60*60))
	input.FinishedAt = input.FinishedAt.In(time.FixedZone("fixture", -7*60*60))
	ref, err := store.Save(context.Background(), "timed", input)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "timed.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope captureEnvelope
	if json.Unmarshal(before, &envelope) != nil || envelope.Version != 2 || envelope.StartedAt != input.StartedAt.UTC().Format(time.RFC3339Nano) || envelope.FinishedAt != input.FinishedAt.UTC().Format(time.RFC3339Nano) {
		t.Fatal("persisted timing was not canonical version 2")
	}
	// CaptureStore has no open handles: a fresh instance reads only the durable
	// artifact, without access to invocation-local timing or output buffers.
	reopened, err := NewCaptureStore(root)
	if err != nil {
		t.Fatal(err)
	}
	got, readRef, err := reopened.Read(context.Background(), "timed")
	if err != nil || readRef != ref || !reflect.DeepEqual(got.Capture, input.Capture) || !got.StartedAt.Equal(input.StartedAt) || !got.FinishedAt.Equal(input.FinishedAt) || got.StartedAt.Location() != time.UTC || got.FinishedAt.Location() != time.UTC {
		t.Fatal("reopen lost exact raw bytes, timestamps, or reference", err)
	}
	again, err := reopened.Save(context.Background(), "timed", got)
	if err != nil || again != ref {
		t.Fatal("canonical timing replay changed reference", err)
	}
	for _, change := range []func(*CaptureRecord){
		func(r *CaptureRecord) { r.StartedAt = r.StartedAt.Add(time.Nanosecond) },
		func(r *CaptureRecord) { r.FinishedAt = r.FinishedAt.Add(time.Nanosecond) },
	} {
		changed := got
		change(&changed)
		_, err := reopened.Save(context.Background(), "timed", changed)
		requireCaptureError(t, err, "capture_conflict")
	}
	for i, bad := range []CaptureRecord{
		{Capture: input.Capture, FinishedAt: got.FinishedAt},
		{Capture: input.Capture, StartedAt: got.StartedAt},
		{Capture: input.Capture, StartedAt: got.FinishedAt, FinishedAt: got.StartedAt},
		{Capture: input.Capture, StartedAt: time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC), FinishedAt: got.FinishedAt},
		{Capture: input.Capture, StartedAt: got.StartedAt, FinishedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		_, err := reopened.Save(context.Background(), fmt.Sprintf("invalid-time-%d", i), bad)
		requireCaptureError(t, err, "validation_failed")
		_, err = reopened.Save(context.Background(), "timed", bad)
		requireCaptureError(t, err, "validation_failed")
	}
	after, _ := os.ReadFile(path)
	entries, _ := os.ReadDir(root)
	if !bytes.Equal(before, after) || len(entries) != 1 {
		t.Fatal("invalid/conflicting timing replaced bytes or created an artifact")
	}
	got.FinishedAt = got.StartedAt
	if _, err := reopened.Save(context.Background(), "zero-duration", got); err != nil {
		t.Fatal("equal nonzero timestamps must be valid", err)
	}
}

func TestCaptureRejectsUnsafeFilesystem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink and mode fixture proof")
	}
	store, root := newTestCaptureStore(t)
	ref, err := store.Save(context.Background(), "good", captureTestRecord(reviewprocess.Capture{}))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "good.json")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Read(context.Background(), "good")
	requireCaptureError(t, err, "capture_unavailable")
	_, err = store.Save(context.Background(), "good", captureTestRecord(reviewprocess.Capture{}))
	requireCaptureError(t, err, "capture_unavailable")
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(root, "link.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "directory.json"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"link", "directory"} {
		_, _, err := store.Read(context.Background(), id)
		requireCaptureError(t, err, "capture_unavailable")
		_, err = store.Save(context.Background(), id, captureTestRecord(reviewprocess.Capture{}))
		requireCaptureError(t, err, "capture_unavailable")
	}
	parent := t.TempDir()
	link := filepath.Join(parent, "redirect")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{link, path, ""} {
		_, err := NewCaptureStore(bad)
		requireCaptureError(t, err, "configuration_invalid")
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	_, err = NewCaptureStore(root)
	requireCaptureError(t, err, "configuration_invalid")
	_, _, err = store.Read(context.Background(), "good")
	requireCaptureError(t, err, "capture_unavailable")
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	_, retained, err := store.Read(context.Background(), "good")
	if err != nil || retained != ref {
		t.Fatal("unsafe-path errors modified retained artifact")
	}
}

func TestCaptureNonregularFIFO(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux FIFO proof")
	}
	if root := os.Getenv("FC_CAPTURE_FIFO_FIXTURE"); root != "" {
		store, err := NewCaptureStore(root)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = store.Read(context.Background(), "fifo")
		requireCaptureError(t, err, "capture_unavailable")
		_, err = store.Save(context.Background(), "fifo", captureTestRecord(reviewprocess.Capture{}))
		requireCaptureError(t, err, "capture_unavailable")
		return
	}
	_, root := newTestCaptureStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "mkfifo", "-m", "600", filepath.Join(root, "fifo.json")).CombinedOutput(); err != nil {
		t.Fatalf("FIFO fixture: %v %s", err, output)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestCaptureNonregularFIFO$", "-test.count=1")
	child.Env = append(os.Environ(), "FC_CAPTURE_FIFO_FIXTURE="+root)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("nonregular guard failed or exceeded external bound: %v %s", err, output)
	}
}

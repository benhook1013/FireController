package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
)

func queueEditCLIDocument(revision int) []byte {
	return []byte(fmt.Sprintf(`{"expected_revision":%d,"repository_id":1,"source":"deliberate queue editor","queue":[{"number":1,"title":"PRIVATE_SELECTED_METADATA","state":"closed","ci_state":"unknown","mergeability":"unknown"}]}`, revision))
}
func TestReviewQueueEditCLIArgumentsAndPrivateFilesBeforeCredentials(t *testing.T) {
	file := importCLIFile(t, queueEditCLIDocument(0))
	cases := [][]string{
		{"reviews", "queue-edit"},
		{"reviews", "queue-edit", "--file", file},
		{"reviews", "queue-edit", "--file", "relative.json", "--key", "key"},
		{"reviews", "queue-edit", "--file", file, "--key", "key", "--file", file},
		{"reviews", "queue-edit", "--file", file, "--key", "key", "--key", "key"},
		{"reviews", "queue-edit", "--file", file, "--key", "bad\nkey"},
		{"reviews", "queue-edit", "--file", file, "--idempotency-key", "key"},
		{"reviews", "queue-edit", "--file", file, "--key", "key", "--preview", strings.Repeat("a", 64)},
		{"reviews", "queue-edit", "--file", file, "--key", "key", "extra"},
	}
	for _, args := range cases {
		code, out, stderr := run(append([]string{"--profiles-file", "/missing/config"}, args...), map[string]string{"FC_PROFILE": "missing"})
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatal("invalid syntax reached credentials", code, out, stderr)
		}
	}
	paths := []string{filepath.Join(t.TempDir(), "missing"), t.TempDir()}
	for _, doc := range [][]byte{
		[]byte(`null`), []byte(`[]`), []byte(`{"expected_revision":0,"repository_id":1,"source":"PRIVATE_INVALID_BODY","queue":null}`),
		[]byte(`{"expected_revision":0,"repository_id":1,"source":"PRIVATE_INVALID_BODY","order":null}`),
		[]byte(`{"expected_revision":0,"repository_id":1,"source":"PRIVATE_INVALID_BODY","order":[]}`),
		[]byte(`{"expected_revision":0,"repository_id":1,"source":"PRIVATE_INVALID_BODY","order":[1,1]}`),
		[]byte(`{"expected_revision":0,"repository_id":1,"source":"PRIVATE_INVALID_BODY","order":[null]}`),
		[]byte(`{"expected_revision":0,"repository_id":1,"source":"PRIVATE_INVALID_BODY","order":[2147483648]}`),
		[]byte(strings.Replace(string(queueEditCLIDocument(0)), `"number":1`, `"number":1,"number":2`, 1)),
		[]byte(strings.Replace(string(queueEditCLIDocument(0)), `PRIVATE_SELECTED_METADATA`, `\ud800`, 1)),
		[]byte(strings.Replace(string(queueEditCLIDocument(0)), `"title":`, `"runs":[],"title":`, 1)),
		[]byte(strings.Replace(string(queueEditCLIDocument(0)), `"title":`, `"base_ref":null,"title":`, 1)),
		bytes.Repeat([]byte("x"), (256<<10)+1),
	} {
		paths = append(paths, importCLIFile(t, doc))
	}
	symlink := filepath.Join(t.TempDir(), "symlink")
	if err := os.Symlink(file, symlink); err == nil {
		paths = append(paths, symlink)
	}
	if runtime.GOOS != "windows" {
		public := importCLIFile(t, queueEditCLIDocument(0))
		if err := os.Chmod(public, 0644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, public)
	}
	if program, err := exec.LookPath("mkfifo"); err == nil {
		fifo := filepath.Join(t.TempDir(), "fifo")
		if err = exec.Command(program, fifo).Run(); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, fifo)
	}
	for _, path := range paths {
		code, out, stderr := run([]string{"--profiles-file", "/missing/config", "reviews", "queue-edit", "--file", path, "--key", "key"}, map[string]string{"FC_PROFILE": "missing"})
		if code != cli.ExitUsage || out != "" || strings.Contains(stderr, "profiles_") || strings.Contains(stderr, path) || strings.Contains(stderr, "PRIVATE_INVALID_BODY") || strings.Contains(stderr, `\ud800`) {
			t.Fatal("invalid file leaked/reached credentials", code, out, stderr)
		}
	}
	code, out, stderr := run([]string{"--profiles-file", "/missing/config", "reviews", "queue-edit", "--file", file, "--key", "key"}, map[string]string{"FC_PROFILE": "missing"})
	if code != cli.ExitConfig || out != "" || strings.Contains(stderr, "PRIVATE_SELECTED_METADATA") {
		t.Fatal("valid file did not reach profile boundary safely", code, out, stderr)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderrBuffer bytes.Buffer
	code = cli.RunContext(ctx, []string{"reviews", "queue-edit", "--file", file, "--key", "key"}, nil, &stdout, &stderrBuffer)
	if code != cli.ExitCancelled || stdout.Len() != 0 {
		t.Fatal("preparation cancellation ignored", code, stderrBuffer.String())
	}
}

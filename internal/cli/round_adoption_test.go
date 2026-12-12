package cli_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func cliAdoptionControl() client.PreparedReviewRoundControl {
	zero := int64(0)
	return client.PreparedReviewRoundControl{Version: 1, RepositoryID: 1, ExpectedRevision: &zero, PullNumber: 2, Channel: "cli", Source: "sealed source projection", SourceKey: "2:cli", SourceSHA256: strings.Repeat("a", 64), MaximumRemaining: 4, InitialDry: 2, Taper: 3}
}

func TestRoundAdoptionCLIFileAndSyntaxBeforeCredentials(t *testing.T) {
	for _, args := range [][]string{
		{"reviews", "rounds", "adopt"}, {"reviews", "rounds", "adopt", "preview", "--file", "relative"}, {"reviews", "rounds", "adopt", "preview", "--file", "/missing", "--key", "forbidden"}, {"reviews", "rounds", "adopt", "apply", "--file", "/missing"}, {"reviews", "rounds", "adopt", "preview", "--file", "/missing", "--file", "/other"},
	} {
		code, out, stderr := run(append([]string{"--profiles-file", "/missing/profile"}, args...), nil)
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatal(args, code, stderr)
		}
	}
	valid, _ := json.Marshal(cliAdoptionControl())
	dir := t.TempDir()
	file := filepath.Join(dir, "control.json")
	for _, raw := range [][]byte{[]byte("null"), []byte(strings.Repeat(" ", 16<<10) + string(valid)), []byte(`{"version":1}`)} {
		if e := os.WriteFile(file, raw, 0600); e != nil {
			t.Fatal(e)
		}
		code, out, stderr := run([]string{"--profiles-file", "/missing/profile", "reviews", "rounds", "adopt", "preview", "--file", file}, nil)
		if code == 0 || out != "" || strings.Contains(stderr, "profile") {
			t.Fatal("invalid file reached credential lookup", code, stderr)
		}
	}
	if runtime.GOOS != "windows" {
		if e := os.WriteFile(file, valid, 0644); e != nil {
			t.Fatal(e)
		}
		if e := os.Chmod(file, 0644); e != nil {
			t.Fatal(e)
		}
		code, _, stderr := run([]string{"reviews", "rounds", "adopt", "preview", "--file", file}, nil)
		if code == 0 || !strings.Contains(stderr, "invalid_import_file") {
			t.Fatal("world readable prepared control accepted", code, stderr)
		}
	}
}

func TestRoundAdoptionCLIV2UnboundedReadAndExplicitFiniteReplacement(t *testing.T) {
	f, project, worker, enroll := reviewExecutionBeforeEnrollmentFixture(t)
	server := httptest.NewServer(f.handler)
	defer server.Close()
	profiles := mutationProfiles(t, f, server.URL, map[string][2]string{"admin": {project, worker}})
	p := cliAdoptionControl()
	p.Version = 2
	p.MaximumUnbounded = true
	p.MaximumRemaining = 0
	p.MinimumRemaining = 1001
	raw, _ := json.Marshal(p)
	file := importCLIFile(t, raw)
	before := f.resolverHit.Load()
	code, out, stderr := mutationInvoke(t, profiles, "admin", "reviews", "rounds", "adopt", "preview", "--file", file)
	var preview client.ReviewRoundAdoptionPreview
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &preview) != nil {
		t.Fatal("v2 preview refused", code, stderr)
	}
	code, _, stderr = mutationInvoke(t, profiles, "admin", "reviews", "rounds", "adopt", "apply", "--file", file, "--preview", preview.PreviewSHA256, "--key", "unbounded-source")
	if code != 0 || stderr != "" {
		t.Fatal("v2 apply refused", code, stderr)
	}
	code, out, stderr = mutationInvoke(t, profiles, "admin", "reviews", "rounds", "read", "--pr", "2", "--channel", "cli")
	var got client.ReviewRoundControl
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &got) != nil || !got.MaximumUnbounded || got.Maximum != 0 || got.Minimum != 1001 || got.Used != 0 {
		t.Fatal("read invented finite maximum", code, stderr)
	}
	enroll()
	code, _, stderr = mutationInvoke(t, profiles, "admin", "reviews", "rounds", "grant", "--pr", "2", "--channel", "cli", "--expected-revision", "1", "--max", "5", "--key", "finite-again")
	if code != 0 || stderr != "" {
		t.Fatal("finite replacement refused", code, stderr)
	}
	code, out, stderr = mutationInvoke(t, profiles, "admin", "reviews", "rounds", "read", "--pr", "2", "--channel", "cli")
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &got) != nil || strings.Contains(out, "maximum_unbounded") || got.Maximum != 5 {
		t.Fatal("finite read retained unbounded flag", code, stderr)
	}
	if f.resolverHit.Load() != before {
		t.Fatal("configuration contacted provider")
	}
}

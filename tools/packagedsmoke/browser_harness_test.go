//go:build packaged_smoke && linux

package packagedsmoke

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// browserSmokeInput pins the unchanged packaged fcd and the Node driver host
// shared by the browser smokes; none of them builds assets or installs Chromium.
type browserSmokeInput struct {
	ctx                   context.Context
	label                 string
	private, binary, node string
	hash                  [32]byte
}

func packagedBrowserInput(t *testing.T, label string, timeout time.Duration) browserSmokeInput {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	// Run owned-daemon cleanups before cancellation, including assertion failures.
	t.Cleanup(cancel)
	in := browserSmokeInput{ctx: ctx, label: label, private: privateFixtureDirectory(t)}
	if os.Chmod(in.private, 0700) != nil {
		t.Fatalf("private %s fixture unavailable", label)
	}
	binDir := os.Getenv("FC_SMOKE_BIN_DIR")
	if binDir == "" {
		binDir, _ = filepath.Abs("../../bin")
	}
	if !filepath.IsAbs(binDir) {
		t.Fatal("FC_SMOKE_BIN_DIR must be absolute")
	}
	in.binary = filepath.Join(binDir, "fcd")
	if info, err := os.Stat(in.binary); err != nil || !info.Mode().IsRegular() {
		t.Fatal("packaged fcd missing; build before browser smoke")
	}
	in.hash = binaryHash(t, in.binary)
	t.Logf("%s packaged input fcd sha256=%x", label, in.hash)
	t.Cleanup(func() {
		if binaryHash(t, in.binary) != in.hash {
			t.Errorf("%s smoke modified fcd", label)
		}
	})
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("Node is required for %s smoke", label)
	}
	if in.node, err = filepath.Abs(node); err != nil {
		t.Fatal("Node executable unavailable")
	}
	return in
}

// playwrightEnvironment validates an optional supplied Chromium and preserves
// only the browser installation selector, never installed profiles or
// application/provider credentials. HOME remains the disposable fixture.
func playwrightEnvironment(t *testing.T, env []string) (string, []string) {
	t.Helper()
	executable := os.Getenv("FC_BROWSER_EXECUTABLE")
	if executable != "" {
		if !filepath.IsAbs(executable) {
			t.Fatal("FC_BROWSER_EXECUTABLE must be absolute")
		}
		if info, err := os.Stat(executable); err != nil || !info.Mode().IsRegular() {
			t.Fatal("FC_BROWSER_EXECUTABLE unavailable")
		}
		t.Log("browser executable supplied by FC_BROWSER_EXECUTABLE")
	} else {
		t.Log("browser executable from Playwright browser cache")
	}
	browserPath := os.Getenv("PLAYWRIGHT_BROWSERS_PATH")
	if browserPath == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			t.Fatal("Playwright browser cache unavailable")
		}
		browserPath = filepath.Join(cache, "ms-playwright")
	}
	if !filepath.IsAbs(browserPath) {
		t.Fatal("PLAYWRIGHT_BROWSERS_PATH must be absolute")
	}
	return executable, append(env, "PLAYWRIGHT_BROWSERS_PATH="+browserPath)
}

// browserProofDirectory returns the optional absolute diagnostic directory.
func browserProofDirectory(t *testing.T) string {
	t.Helper()
	directory := os.Getenv("FC_BROWSER_PROOF_DIR")
	if directory != "" && !filepath.IsAbs(directory) {
		t.Fatal("FC_BROWSER_PROOF_DIR must be absolute")
	}
	return directory
}

// runBrowserDriver runs one Node driver against a private configuration file,
// kills its owned process groups on exit and requires a clean, silent result.
func (in browserSmokeInput) runBrowserDriver(t *testing.T, script string, env []string, config any) (*browserOutput, *exec.Cmd) {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("private %s configuration unavailable", in.label)
	}
	configFile := filepath.Join(in.private, strings.ReplaceAll(in.label, " ", "-")+".json")
	if os.WriteFile(configFile, raw, 0600) != nil {
		t.Fatalf("private %s configuration unavailable", in.label)
	}
	script, _ = filepath.Abs(script)
	command := exec.Command(in.node, script, configFile)
	command.Env, command.SysProcAttr, command.WaitDelay = env, &syscall.SysProcAttr{Setpgid: true}, time.Second
	output, stderr := &browserOutput{}, &boundedOutput{}
	command.Stdout, command.Stderr = output, stderr
	if command.Start() != nil {
		t.Fatalf("%s driver could not start", in.label)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	joined := false
	t.Cleanup(func() {
		if pid := output.browserPID(); pid > 1 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if !joined {
			select {
			case <-done:
			case <-time.After(stepTimeout):
				t.Errorf("owned %s driver did not join", in.label)
			}
		}
	})
	select {
	case err = <-done:
		joined = true
	case <-in.ctx.Done():
		t.Fatalf("%s workload deadline", in.label)
	}
	t.Logf("%s driver: %s", in.label, output.bytes())
	if err != nil || stderr.len() != 0 {
		t.Fatalf("%s failed; stderr_bytes=%d", in.label, stderr.len())
	}
	return output, command
}

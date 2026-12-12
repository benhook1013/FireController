package offsite

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestInspectBatchInstallationMissingTransportReadOnly(t *testing.T) {
	path, b, c := preflightConfigFixture(t)
	got, err := InspectBatchInstallation(path)
	if err != nil || got.InstallationReady {
		t.Fatal("inspection", got, err)
	}
	missing := map[string]bool{}
	for _, d := range got.Dependencies {
		if d.State == "missing" {
			missing[d.Role] = true
		}
	}
	for _, role := range []string{"batch_state", "source", "provider_state", "transport_executable", "transport_configuration"} {
		if !missing[role] {
			t.Fatal("missing dependency hidden", role)
		}
	}
	for _, p := range []string{b.StateDir, c.StateDir, c.SourceRoot, c.RcloneBinary, c.RcloneConfig} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatal("inspection created dependency", p, err)
		}
	}
}

func TestInspectBatchInstallationCredentialNotParsedOrExecuted(t *testing.T) {
	path, b, c := preflightConfigFixture(t)
	for _, p := range []string{b.StateDir, c.StateDir, c.SourceRoot} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture already places the transport on a resolved temporary root.
	// A real Unix executable leaves a private marker if inspection runs it.
	// On Windows the fixture still proves malformed credentials are not parsed.
	marker := filepath.Join(filepath.Dir(c.RcloneBinary), "inspection-executed-transport")
	executable := "never execute this"
	if runtime.GOOS != "windows" {
		executable = "#!/bin/sh\n: > \"${0%/*}/inspection-executed-transport\"\n"
	}
	for p, body := range map[string]string{c.RcloneBinary: executable, c.RcloneConfig: "PRIVATE INVALID CREDENTIAL SENTINEL"} {
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(c.RcloneBinary, 0700); err != nil {
		t.Fatal(err)
	}
	got, err := InspectBatchInstallation(path)
	if err != nil || got.InstallationReady {
		t.Fatal(got, err)
	}
	want := []InstallationDependency{
		{"batch_configuration", -1, path, "present"},
		{"batch_state", -1, b.StateDir, "present"},
		{"source", -1, c.SourceRoot, "present"},
		{"provider_configuration", 0, b.Configs[0], "present"},
		{"provider_state", 0, c.StateDir, "present"},
		{"transport_executable", 0, c.RcloneBinary, "present"},
		{"transport_configuration", 0, c.RcloneConfig, "present"},
	}
	if !slices.Equal(got.Dependencies, want) {
		t.Fatalf("unexpected dependency inventory: %v", got.Dependencies)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("inspection executed transport", err)
	}
	raw, err := os.ReadFile(c.RcloneConfig)
	if err != nil || string(raw) != "PRIVATE INVALID CREDENTIAL SENTINEL" {
		t.Fatal("credentials changed")
	}
}

func TestInstallationPathStateRefusals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix mode/alias contract")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("inert"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if got := installationPathState(file, "file", true); got != "not_private" {
		t.Fatal(got)
	}
	if got := installationPathState(file, "executable", false); got != "not_executable" {
		t.Fatal(got)
	}
	if got := installationPathState(filepath.Join(root, "absent"), "file", false); got != "missing" {
		t.Fatal(got)
	}
	if got := installationPathState(root, "file", false); got != "wrong_type" {
		t.Fatal(got)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if got := installationPathState(filepath.Join(alias, "file"), "file", false); got != "symlink" {
		t.Fatal(got)
	}
}

func TestInspectBatchInstallationUsesCanonicalInvalidity(t *testing.T) {
	path, b, c := preflightConfigFixture(t)
	c.RcloneConfig = filepath.Join(b.StateDir, "credentials")
	savePreflightJSON(t, b.Configs[0], c)
	if _, err := InspectBatchInstallation(path); err == nil {
		t.Fatal("canonical overlap violation bypassed")
	}
}

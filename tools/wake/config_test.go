package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverKeepsDuplicateProfilesAsCandidates(t *testing.T) {
	dir := t.TempDir()
	profile := func(sub, name, worker string) {
		path := filepath.Join(dir, sub)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		data := `{"version":1,"profiles":{"` + name + `":{"server_url":"http://localhost:8080","instance_id":"instance-one","project_id":"project-one","worker_id":"` + worker + `","credential_file":"missing.token"}}}`
		if err := os.WriteFile(filepath.Join(path, "profiles.json"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile("a-manager", "manager", "worker-one")
	profile("project/claude", "claude", "worker-one")
	profile("project/other", "other", "worker-two")
	c := &Config{}
	if err := c.discover(dir); err != nil {
		t.Fatal(err)
	}
	if len(c.Workers) != 2 {
		t.Fatalf("workers = %d, want 2", len(c.Workers))
	}
	w := c.Workers[0]
	if w.name() != "manager" || len(w.candidates) != 2 || w.problemKey() != "instance-one/project-one/worker-one" {
		t.Fatalf("first worker = %s with %d candidates", w.name(), len(w.candidates))
	}
	if from, to, moved := w.rotate(); !moved || from != "manager" || to != "claude" {
		t.Fatalf("rotate = %s -> %s (%v)", from, to, moved)
	}
	if file, name := w.profile(); name != "claude" || file != filepath.Join(dir, "project", "claude", "profiles.json") {
		t.Fatalf("active profile = %s %s", file, name)
	}
	if _, to, _ := w.rotate(); to != "manager" {
		t.Fatalf("rotate did not wrap: %s", to)
	}
	if _, _, moved := c.Workers[1].rotate(); moved {
		t.Fatal("single-profile worker rotated")
	}
}

func TestLoadConfigWarnsOnUnknownTopLevelFields(t *testing.T) {
	var warnings bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&warnings)
	t.Cleanup(func() { log.SetOutput(previous) })
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"host":"configured","future_setting":{"private":"fixture-value"},"settle_seconds":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := loadConfig(path)
	if err != nil || config.Host != "configured" || config.SettleSeconds != 7 {
		t.Fatalf("expected valid known settings to survive: %+v, %v", config, err)
	}
	got := warnings.String()
	if strings.Count(got, `WARNING: unknown field "future_setting" ignored; upgrade fc-wake`) != 1 || strings.Contains(got, "fixture-value") {
		t.Fatalf("unexpected config warning: %s", got)
	}
}

func TestLoadConfigRejectsInvalidKnownFields(t *testing.T) {
	for _, data := range []string{
		`{"settle_seconds":"fast"}`,
		`{"settle_seconds":-1}`,
		`{"quiet_hours":{"start":"09:00","end":"18:00","invalid_nested":1}}`,
		`{"spawn_roots":{"invalid":[]},"host_wake_profiles":["manager"]}`,
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Errorf("invalid known setting accepted: %s", data)
		}
	}
}

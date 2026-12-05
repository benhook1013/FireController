package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The committed browser types must match the current Go structs.
func TestGeneratedBrowserTypesCurrent(t *testing.T) {
	repo := filepath.Join("..", "..")
	want, err := generate(repo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(repo, output))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale; run make browser-types and commit the result", output)
	}
}

package core

import (
	"path/filepath"
	"testing"
)

func TestEnsureIncrementalVacuumConvertsNoneAndFull(t *testing.T) {
	for _, original := range []string{"NONE", "FULL"} {
		t.Run(original, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := s.writer.Exec("PRAGMA auto_vacuum=" + original); err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec("VACUUM"); err != nil {
				t.Fatal(err)
			}
			var mode int
			expect := 0
			if original == "FULL" {
				expect = 1
			}
			if err := s.writer.QueryRow("PRAGMA auto_vacuum").Scan(&mode); err != nil || mode != expect {
				t.Fatalf("original mode = %d; want %d: %v", mode, expect, err)
			}
			if err := s.EnsureIncrementalVacuum(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.DB().QueryRow("PRAGMA auto_vacuum").Scan(&mode); err != nil || mode != 2 {
				t.Fatalf("converted mode = %d; want 2: %v", mode, err)
			}
		})
	}
}

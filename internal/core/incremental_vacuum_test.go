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
			defer func() {
				if s != nil {
					_ = s.Close()
				}
			}()
			if _, err := s.writer.Exec(`INSERT INTO projects(id,name,github_repository_id,repository)
				VALUES('retained-project','Retained Project',41,'owner/retained')`); err != nil {
				t.Fatal(err)
			}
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
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.DB().QueryRow("PRAGMA auto_vacuum").Scan(&mode); err != nil || mode != 2 {
				t.Fatalf("reopened mode = %d; want 2: %v", mode, err)
			}
			var name, repository string
			var repositoryID int
			if err := s.DB().QueryRow(`SELECT name,github_repository_id,repository FROM projects
				WHERE id='retained-project'`).Scan(&name, &repositoryID, &repository); err != nil ||
				name != "Retained Project" || repositoryID != 41 || repository != "owner/retained" {
				t.Fatalf("reopened project = %q %d %q: %v", name, repositoryID, repository, err)
			}
		})
	}
}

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
				VALUES('retained-project','Retained Project',41,'owner/retained');
				INSERT INTO project_handles(project_id,handle) VALUES('retained-project','retained-project')`); err != nil {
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
			if original == "NONE" {
				ready, err := s.PrepareIncrementalVacuum(t.Context(), false)
				if err != nil || ready {
					t.Fatalf("reuse without rebuild = %v, %v", ready, err)
				}
				if err := s.DB().QueryRow("PRAGMA auto_vacuum").Scan(&mode); err != nil || mode != 0 {
					t.Fatalf("unconverted mode = %d; want 0: %v", mode, err)
				}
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
			var name, repository, handle string
			var repositoryID int
			if err := s.DB().QueryRow(`SELECT p.name,p.github_repository_id,p.repository,h.handle
				FROM projects p JOIN project_handles h ON h.project_id=p.id
				WHERE p.id='retained-project'`).Scan(&name, &repositoryID, &repository, &handle); err != nil ||
				name != "Retained Project" || repositoryID != 41 || repository != "owner/retained" || handle != "retained-project" {
				t.Fatalf("reopened project = %q %d %q %q: %v", name, repositoryID, repository, handle, err)
			}
		})
	}
}

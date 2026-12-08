package core

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectGrantsDefinitionMatchesComments(t *testing.T) {
	withComment := func(comment string) string {
		return strings.Replace(projectLegacyGrantsTable, "TEXT NOT NULL", "TEXT"+comment+"NOT NULL", 1)
	}
	for _, tc := range []struct {
		name, definition string
		want             bool
	}{
		{"explicit binary grant identity", strings.Replace(projectLegacyGrantsTable, "TEXT NOT NULL REFERENCES", "TEXT NOT NULL COLLATE BINARY REFERENCES", 1), true},
		{"explicit quoted binary before null check", strings.Replace(projectLegacyGrantsTable, "TEXT NOT NULL", `TEXT COLLATE "binary" NOT NULL`, 1), true},
		{"wrong grant collation", strings.Replace(projectLegacyGrantsTable, "TEXT NOT NULL REFERENCES", "TEXT NOT NULL COLLATE NOCASE REFERENCES", 1), false},
		{"duplicate grant collation", strings.Replace(projectLegacyGrantsTable, "TEXT NOT NULL", "TEXT COLLATE BINARY NOT NULL COLLATE BINARY", 1), false},
		{"extra key collation", strings.Replace(projectLegacyGrantsTable, "credential_id,project_id))", "credential_id COLLATE BINARY,project_id))", 1), false},
		{"block separator", withComment("/* retained owner */"), true},
		{"line separator", withComment("-- retained owner\r\n"), true},
		{"unclosed block", projectLegacyGrantsTable + " /* open", false},
		{"NUL in comment", withComment("/*\x00*/"), false},
		{"noncanonical constraint", strings.Replace(withComment("/* retained owner */"), "NOT NULL", "NULL", 1), false},
		{"quoted keyword", strings.Replace(withComment("/* retained owner */"), "NOT NULL", `"NOT" NULL`, 1), false},
		{"noncanonical literal", strings.Replace(withComment("/* retained owner */"), "IN(0,1)", "IN('0',1)", 1), false},
		{"byte limit", withComment("/*" + strings.Repeat(" ", maxProjectGrantsDefinitionBytes) + "*/"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProjectGrantsDefinitionMatches(tc.definition, false); got != tc.want {
				t.Fatalf("definition match = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProjectManagementMigratesCommentedGrantsDefinition(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	legacy := strings.Replace(projectLegacyGrantsTable, "TEXT NOT NULL", "TEXT /* retained owner */ NOT NULL COLLATE BINARY", 1)
	legacy = strings.Replace(legacy, "can_write INTEGER", "can_write -- retained write grant\n INTEGER", 1)
	for _, statement := range []string{
		`INSERT INTO projects VALUES('one','One',1,'owner/one'); INSERT INTO project_handles VALUES('one','one')`,
		`INSERT INTO credentials VALUES('writer','principal-writer','` + tokenHash("synthetic-writer") + `',0,0)`,
		`DROP TABLE grants`, legacy,
		`INSERT INTO grants VALUES('writer','one',1,1)`,
		`DELETE FROM metadata WHERE key='schema:project_management'`,
	} {
		if _, err := s.DB().ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := ValidateProjectGrantsDefinition(ctx, s.DB(), false); err != nil {
		t.Fatalf("predecessor rejected: %v", err)
	}
	if err := s.ensureProjectManagement(ctx); err != nil {
		t.Fatalf("migration rejected: %v", err)
	}
	var definition string
	var read, write, manage int
	if err := s.DB().QueryRowContext(ctx, boundedProjectGrantsDefinition).Scan(&definition); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(definition, "/* retained owner */ NOT NULL COLLATE BINARY") || !strings.Contains(definition, "-- retained write grant\n") {
		t.Fatalf("fixture did not retain both comments: %q", definition)
	}
	if err := s.DB().QueryRowContext(ctx, `SELECT can_read,can_write,can_manage FROM grants WHERE credential_id='writer'`).Scan(&read, &write, &manage); err != nil || read != 1 || write != 1 || manage != 0 {
		t.Fatalf("grant changed: read=%d write=%d manage=%d err=%v", read, write, manage, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
}

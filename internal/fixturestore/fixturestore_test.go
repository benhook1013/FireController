package fixturestore

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFixtureFileDoesNotReplaceExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "firecontroller.sqlite")
	if err := writeNewFixtureFile(path, []byte("original fixture contents")); err != nil {
		t.Fatal(err)
	}
	if err := writeNewFixtureFile(path, []byte("template copy")); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("existing fixture refused with %v, want ErrExist", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "original fixture contents" {
		t.Fatalf("existing fixture changed: %v", err)
	}
}

func TestFixtureIdentityRequiresExactlyOneActiveBootstrapRow(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		wantErr     bool
	}{
		{"one", `INSERT INTO credentials VALUES('old','old-principal','old-hash',1,0)`, false},
		{"none", `INSERT INTO credentials VALUES('old','old-principal','old-hash',0,0)`, true},
		{"revoked", `INSERT INTO credentials VALUES('old','old-principal','old-hash',1,1)`, true},
		{"multiple", `INSERT INTO credentials VALUES('old','old-principal','old-hash',1,0),('second','second-principal','second-hash',1,0)`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "synthetic.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE metadata(key TEXT PRIMARY KEY,value TEXT);
				INSERT INTO metadata VALUES('instance_id','original'),('signing_key','original');
				CREATE TABLE credentials(id TEXT PRIMARY KEY,principal_id TEXT,token_sha256 TEXT,is_admin INTEGER,revoked INTEGER);` + tc.extra); err != nil {
				t.Fatal(err)
			}
			if err := initializeFixtureIdentity(db, "new-instance", "new-signing", "new-credential", "new-principal", "new-hash"); (err != nil) != tc.wantErr {
				t.Fatalf("unexpected fixture identity result: %v", err)
			}
			var instance, storedHash string
			if err := db.QueryRow(`SELECT value,(SELECT token_sha256 FROM credentials ORDER BY id LIMIT 1) FROM metadata WHERE key='instance_id'`).Scan(&instance, &storedHash); err != nil {
				t.Fatal(err)
			}
			if tc.wantErr && (instance != "original" || storedHash != "old-hash") {
				t.Fatal("refused template rewrite left partial fixture state")
			}
			if !tc.wantErr && (instance != "new-instance" || storedHash != "new-hash") {
				t.Fatal("fixture did not get the selected identity")
			}
		})
	}
}

func TestExistingDatabaseURIForOrdinaryFixturePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "café fixture.sqlite")
	raw, err := ExistingDatabaseURI(path)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.ToSlash(path)
	if !strings.HasPrefix(want, "/") {
		want = "/" + want
	}
	if parsed.Scheme != "file" || parsed.Host != "" || parsed.Path != want ||
		!strings.Contains(parsed.EscapedPath(), "caf%C3%A9%20fixture.sqlite") || parsed.Query().Get("mode") != "rw" {
		t.Fatalf("unexpected fixture database URI: %s", raw)
	}
}

func TestFixtureClonesStoreDistinctSyntheticBootstrapIdentities(t *testing.T) {
	var priorID, priorPrincipal, priorHash string
	for range 2 {
		dir := filepath.Join(t.TempDir(), "private café fixture")
		store := Open(t, dir, "identity-proof")
		var ordinal int
		var name, opened string
		if err := store.DB().QueryRow(`PRAGMA database_list`).Scan(&ordinal, &name, &opened); err != nil || name != "main" {
			t.Fatalf("cannot identify fixture database: %s %v", name, err)
		}
		copied, err := os.Stat(filepath.Join(dir, "firecontroller.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		actual, err := os.Stat(opened)
		if err != nil || !os.SameFile(copied, actual) {
			t.Fatalf("opened database is not the copied fixture: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
		if err != nil {
			t.Fatal(err)
		}
		want := sha256.Sum256([]byte(strings.TrimSpace(string(data))))
		var id, principal, hash string
		if err := store.DB().QueryRow(`SELECT id,principal_id,token_sha256 FROM credentials WHERE is_admin=1 AND revoked=0`).Scan(&id, &principal, &hash); err != nil {
			t.Fatal(err)
		}
		if hash != hex.EncodeToString(want[:]) || id == priorID || principal == priorPrincipal || hash == priorHash {
			t.Fatal("fixture clone did not isolate its stored synthetic bootstrap identity")
		}
		priorID, priorPrincipal, priorHash = id, principal, hash
	}
}

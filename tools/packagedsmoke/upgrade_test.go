//go:build packaged_smoke

package packagedsmoke

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type upgradeState struct {
	version   int
	metadata  map[string]string
	tables    map[string][32]byte
	counts    map[string]int
	sequences map[string]int64
}

// Snapshot only; never call core.Open here, which could migrate before fcd.
func readUpgradeState(t *testing.T, ctx context.Context, data string) upgradeState {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	path := filepath.ToSlash(filepath.Join(data, "firecontroller.sqlite"))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal("upgrade snapshot unavailable")
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("upgrade snapshot transaction unavailable")
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `PRAGMA query_only=ON`); err != nil {
		t.Fatal("upgrade snapshot is not read-only")
	}
	var integrity string
	if err = tx.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatal("upgrade integrity failure")
	}
	fk, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal("upgrade foreign-key check unavailable")
	}
	invalid := fk.Next()
	fkErr := fk.Err()
	fk.Close()
	if invalid || fkErr != nil {
		t.Fatal("upgrade foreign-key failure")
	}
	out := upgradeState{metadata: map[string]string{}, tables: map[string][32]byte{}, counts: map[string]int{}, sequences: map[string]int64{}}
	if tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&out.version) != nil {
		t.Fatal("upgrade base version unavailable")
	}
	// instance_health:boot_stage: keys belong to instance_boots rows, so they
	// change on every daemon start like the excluded instance_boots table below.
	const bootStages = `key NOT LIKE 'instance\_health:boot\_stage:%' ESCAPE '\'`
	rows, err := tx.QueryContext(ctx, `SELECT key,value FROM metadata WHERE `+bootStages+` ORDER BY key`)
	if err != nil {
		t.Fatal("upgrade metadata unavailable")
	}
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) != nil {
			t.Fatal("upgrade metadata unreadable")
		}
		out.metadata[k] = v
	}
	rowErr := rows.Err()
	rows.Close()
	if rowErr != nil {
		t.Fatal("upgrade metadata interrupted")
	}
	// instance_boots records every daemon start, and instance_health_issues
	// records what the running daemon observes (a forced stop, as on Windows,
	// is an unclean restart). Neither is retained upgrade state.
	rows, err = tx.QueryContext(ctx, `SELECT s.name,l.wr FROM sqlite_schema s LEFT JOIN pragma_table_list l ON l.schema='main' AND l.name=s.name
 WHERE s.type='table' AND (s.name NOT LIKE 'sqlite_%' OR s.name='sqlite_sequence') AND s.name NOT IN ('instance_boots','instance_health_issues') ORDER BY s.name`)
	if err != nil {
		t.Fatal("upgrade table inventory unavailable")
	}
	type table struct {
		name         string
		withoutRowID bool
	}
	var tables []table
	for rows.Next() {
		var entry table
		if rows.Scan(&entry.name, &entry.withoutRowID) != nil {
			t.Fatal("upgrade inventory unreadable")
		}
		tables = append(tables, entry)
	}
	rowErr = rows.Err()
	rows.Close()
	if rowErr != nil {
		t.Fatal("upgrade inventory interrupted")
	}
	quote := func(identifier string) string { return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"` }
	for _, entry := range tables {
		name := entry.name
		order := "rowid"
		if entry.withoutRowID {
			// Preserve full deterministic row-image hashing for sparse projection
			// tables; unlike legacy tables, their declared primary key is the row order.
			keys, keyErr := tx.QueryContext(ctx, `SELECT name FROM pragma_table_xinfo(?) WHERE pk>0 ORDER BY pk`, name)
			if keyErr != nil {
				t.Fatal("upgrade retained primary key unavailable", name, keyErr)
			}
			var columns []string
			for keys.Next() {
				var column string
				if keyErr = keys.Scan(&column); keyErr != nil {
					keys.Close()
					t.Fatal("upgrade retained primary key unreadable", name, keyErr)
				}
				columns = append(columns, quote(column))
			}
			keyErr = keys.Err()
			keys.Close()
			if keyErr != nil || len(columns) == 0 {
				t.Fatal("upgrade retained primary key incomplete", name, keyErr)
			}
			order = strings.Join(columns, ",")
		}
		where := ""
		if name == "metadata" {
			where = ` WHERE ` + bootStages
		}
		rows, err = tx.QueryContext(ctx, `SELECT * FROM `+quote(name)+where+` ORDER BY `+order)
		if err != nil {
			t.Fatal("upgrade retained table unavailable", name, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal("upgrade retained columns unavailable")
		}
		h := sha256.New()
		encoder := json.NewEncoder(h)
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if rows.Scan(ptrs...) != nil || encoder.Encode(values) != nil {
				t.Fatal("upgrade retained rows unreadable")
			}
			out.counts[name]++
		}
		rowErr = rows.Err()
		rows.Close()
		if rowErr != nil {
			t.Fatal("upgrade retained read interrupted")
		}
		if _, ok := out.counts[name]; !ok {
			out.counts[name] = 0
		}
		var sum [32]byte
		copy(sum[:], h.Sum(nil))
		out.tables[name] = sum
	}
	rows, err = tx.QueryContext(ctx, `SELECT name,seq FROM sqlite_sequence ORDER BY name`)
	if err != nil {
		t.Fatal("upgrade sequences unavailable")
	}
	for rows.Next() {
		var name string
		var seq int64
		if err := rows.Scan(&name, &seq); err != nil {
			rows.Close()
			t.Fatal("upgrade sequence unreadable", err)
		}
		if _, exists := out.sequences[name]; exists {
			rows.Close()
			t.Fatal("duplicate upgrade sequence", name)
		}
		out.sequences[name] = seq
	}
	rowErr = rows.Err()
	rows.Close()
	if rowErr != nil {
		t.Fatal("upgrade sequence read interrupted", rowErr)
	}
	return out
}

func upgradeFileHashes(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			t.Fatal("upgrade bundle contains symlink")
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = binaryHash(t, path)
		return nil
	})
	if err != nil {
		t.Fatal("upgrade bundle inventory unavailable")
	}
	return out
}

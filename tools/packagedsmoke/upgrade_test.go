//go:build packaged_smoke

package packagedsmoke

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backup"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/server"
)

// jobsFixtureBaseVersion is the current base schema used by this fixture.
// The historical reconstruction below changes only the jobs component.
const jobsFixtureBaseVersion = 7

// This reconstructs the supported add-only jobs12 schema, with other components
// current. It proves packaged migration composition, not old-binary compatibility,
// container mounts, or disaster Restore (which deliberately replaces identity).
func TestPackagedUpgradeSmoke(t *testing.T) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	private := privateFixtureDirectory(t)
	if os.Chmod(private, 0700) != nil {
		t.Fatal("private upgrade fixture unavailable")
	}
	binDir := os.Getenv("FC_SMOKE_BIN_DIR")
	if binDir == "" {
		binDir, _ = filepath.Abs("../../bin")
	}
	if !filepath.IsAbs(binDir) {
		t.Fatal("FC_SMOKE_BIN_DIR must be absolute")
	}
	name := "fcd"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(binDir, name)
	hash := binaryHash(t, binary)
	t.Logf("upgrade packaged input fcd sha256=%x", hash)
	t.Cleanup(func() {
		if binaryHash(t, binary) != hash {
			t.Error("upgrade smoke modified fcd")
		}
	})
	var external atomic.Int64
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { external.Add(1); w.WriteHeader(502) }))
	t.Cleanup(deny.Close)
	env := []string{"HOME=" + private, "USERPROFILE=" + private, "TMPDIR=" + private, "TEMP=" + private, "TMP=" + private, "PATH=", "HTTP_PROXY=" + deny.URL, "HTTPS_PROXY=" + deny.URL, "NO_PROXY=127.0.0.1,localhost"}
	for _, key := range []string{"SYSTEMROOT", "WINDIR"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	source := filepath.Join(private, "source")
	bootstrap := startDaemon(t, ctx, binary, source, env)
	health(t, ctx, bootstrap.address)
	admin, err := os.ReadFile(filepath.Join(source, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal("upgrade bootstrap credential unavailable")
	}
	bootstrap.stop(t)
	project, worker, recipient, credential := seedAccess(t, ctx, source, bootstrap.instance, strings.TrimSpace(string(admin)), private)
	token, err := os.ReadFile(credential)
	if err != nil {
		t.Fatal("upgrade fixture credential unavailable")
	}
	store, err := core.Open(ctx, source)
	if err != nil {
		t.Fatal("stopped upgrade fixture unavailable")
	}
	t.Cleanup(func() { _ = store.Close() })
	mux := server.New(store)
	jobs.Register(mux, store)
	inbox.Register(mux, store)
	prefix := "/api/v1/projects/" + project
	request := func(method, path, actor, key string, body []byte) *http.Request {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		req.Header.Set("X-FC-Instance", bootstrap.instance)
		req.Header.Set("X-FC-Worker", actor)
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		return req
	}
	local := func(method, path, actor, key string, body []byte, status int) []byte {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request(method, path, actor, key, body))
		if response.Code != status {
			t.Fatalf("trusted upgrade handler failed (status=%d)", response.Code)
		}
		return bytes.Clone(response.Body.Bytes())
	}
	create := []byte(`{"title":"Retained upgrade job","brief":"Original <literal> brief","status":"active","worker_id":"` + worker + `"}`)
	receipt := local("POST", prefix+"/jobs", worker, "upgrade-create", create, 201)
	var created struct {
		ID string `json:"id"`
	}
	decode(t, receipt, &created)
	if created.ID == "" {
		t.Fatal("upgrade job missing")
	}
	job := prefix + "/jobs/" + created.ID
	local("PATCH", job, worker, "upgrade-edit", []byte(`{"expected_revision":1,"brief":"Current <literal> brief"}`), 200)
	local("PATCH", job, worker, "upgrade-progress", []byte(`{"expected_revision":2,"progress":{"summary":"Retained checkpoint","next":"Continue explicitly","blocker":"","evidence":["synthetic-reference"]}}`), 200)
	local("POST", prefix+"/messages", worker, "upgrade-message", []byte(`{"recipient_worker_id":"`+recipient+`","body":"Retained <literal> message"}`), 201)
	reads := []struct{ path, actor string }{{job, worker}, {job + "/history?limit=20", worker}, {job + "/checkpoints?limit=20", worker}, {prefix + "/inbox/" + recipient + "?limit=20", recipient}}
	expected := make([][]byte, len(reads))
	for i, r := range reads {
		expected[i] = local("GET", r.path, r.actor, "", nil, 200)
	}
	// Reconstruct jobs12 by removing later empty coordination tables.
	// Compare all earlier tables and exact API responses after startup.
	var claims int
	if err := store.DB().QueryRowContext(ctx, `SELECT count(*) FROM worker_host_wake_claims`).Scan(&claims); err != nil || claims != 0 {
		t.Fatal("jobs12 fixture reconstruction requires an empty host wake claim table")
	}
	if _, err = store.DB().ExecContext(ctx, `DROP TABLE worker_launches; DROP TABLE worker_host_wake_claims; UPDATE metadata SET value='12' WHERE key='schema:jobs'`); err != nil {
		t.Fatal("jobs12 fixture reconstruction failed")
	}
	if err = store.Close(); err != nil {
		t.Fatal("stopped fixture did not close")
	}
	before := readUpgradeState(t, ctx, source)
	if before.version != jobsFixtureBaseVersion || before.metadata["schema:jobs"] != "12" || before.counts["jobs"] != 1 || before.counts["job_history"] != 3 || before.counts["job_progress_history"] != 1 || before.counts["inbox_messages"] != 1 || before.counts["receipts"] < 8 {
		t.Fatal("upgrade fixture lacks truthful retained state")
	}
	for _, table := range []string{"review_operations", "review_execution_attempts", "review_execution_reservations", "review_source_refreshes", "review_checkpoint_publications"} {
		if before.counts[table] != 0 {
			t.Fatal("upgrade fixture contains native work")
		}
	}
	sourceHash := binaryHash(t, filepath.Join(source, "firecontroller.sqlite"))
	backupCtx, stopBackup := context.WithTimeout(ctx, stepTimeout)
	bundle, err := backup.CreateFromDirectory(backupCtx, source, filepath.Join(private, "bundles"))
	stopBackup()
	if err != nil {
		t.Fatalf("canonical jobs12 backup unavailable (code=%s)", upgradeBackupErrorCode(err))
	}
	if bundle.ArtifactCount != 0 {
		t.Fatalf("canonical jobs12 fixture has unexpected artifacts (count=%d)", bundle.ArtifactCount)
	}
	bundleHashes := upgradeFileHashes(t, bundle.Path)
	inspectCtx, stopInspect := context.WithTimeout(ctx, stepTimeout)
	_, err = backup.Inspect(inspectCtx, bundle.Path)
	stopInspect()
	if err != nil {
		t.Fatalf("canonical jobs12 inspection failed (code=%s)", upgradeBackupErrorCode(err))
	}
	if binaryHash(t, filepath.Join(source, "firecontroller.sqlite")) != sourceHash || !reflect.DeepEqual(before, readUpgradeState(t, ctx, source)) || !reflect.DeepEqual(bundleHashes, upgradeFileHashes(t, bundle.Path)) {
		t.Fatal("backup or inspection mutated retained source/bundle")
	}
	upgraded := filepath.Join(private, "upgrade")
	if os.Mkdir(upgraded, 0700) != nil {
		t.Fatal("exclusive upgrade directory unavailable")
	}
	copied, err := os.ReadFile(filepath.Join(bundle.Path, "firecontroller.sqlite"))
	if err != nil || os.WriteFile(filepath.Join(upgraded, "firecontroller.sqlite"), copied, 0600) != nil {
		t.Fatal("canonical upgrade copy unavailable")
	}
	if !reflect.DeepEqual(before, readUpgradeState(t, ctx, upgraded)) {
		t.Fatal("canonical copy lost retained state")
	}
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: stepTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	httpRequests := 0
	remote := func(daemon *daemonProcess, method, path, actor, key string, body []byte, status int) []byte {
		t.Helper()
		bounded, stop := context.WithTimeout(ctx, stepTimeout)
		defer stop()
		req := request(method, path, actor, key, body).WithContext(bounded)
		req.URL.Scheme, req.URL.Host = "http", daemon.address
		req.RequestURI = ""
		response, err := client.Do(req)
		httpRequests++
		if err != nil {
			t.Fatal("packaged upgrade HTTP failed")
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
		if err != nil || response.StatusCode != status || len(raw) > 64<<10 || !json.Valid(raw) || bytes.Contains(raw, bytes.TrimSpace(token)) || bytes.Contains(raw, bytes.TrimSpace(admin)) {
			t.Fatal("packaged upgrade HTTP returned invalid/private output")
		}
		return raw
	}
	var migrated upgradeState
	for round := 0; round < 2; round++ {
		daemon := startDaemon(t, ctx, binary, upgraded, env)
		if daemon.instance != bootstrap.instance {
			t.Fatal("planned upgrade changed identity")
		}
		health(t, ctx, daemon.address)
		state := readUpgradeState(t, ctx, upgraded)
		if round == 0 {
			assertJobsTwelveUpgrade(t, before, state)
			migrated = state
		} else if !reflect.DeepEqual(migrated, state) {
			t.Fatal("restart changed retained state")
		}
		for i, r := range reads {
			if !bytes.Equal(expected[i], remote(daemon, "GET", r.path, r.actor, "", nil, 200)) {
				t.Fatal("upgrade changed retained public read", r.path)
			}
		}
		if !bytes.Equal(receipt, remote(daemon, "POST", prefix+"/jobs", worker, "upgrade-create", create, 201)) {
			t.Fatal("upgrade lost exact original receipt")
		}
		if !reflect.DeepEqual(migrated, readUpgradeState(t, ctx, upgraded)) {
			t.Fatal("reads/replay added history/events or changed retained rows")
		}
		daemon.stop(t)
		if !reflect.DeepEqual(migrated, readUpgradeState(t, ctx, upgraded)) {
			t.Fatal("daemon stop changed retained state")
		}
	}
	if external.Load() != 0 || !reflect.DeepEqual(bundleHashes, upgradeFileHashes(t, bundle.Path)) || binaryHash(t, filepath.Join(source, "firecontroller.sqlite")) != sourceHash {
		t.Fatal("upgrade changed protected inputs or attempted external HTTP")
	}
	t.Logf("reconstructed jobs12 upgrade passed: total=%s retained_tables_including_sqlite_sequence=%d new_empty_tables=1 http=%d source_bundle_unchanged=true external_http=0 owned_processes=0; other components current, no predecessor-binary/container claim", time.Since(started).Round(time.Millisecond), len(before.tables), httpRequests)
}

// Only fixed local error classifications are diagnostic output. Backup errors
// may wrap private paths or retained data; never log the raw error here.
func upgradeBackupErrorCode(err error) string {
	var failure *core.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "backup_invalid", "backup_unavailable", "backup_interrupted":
			return failure.Code
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	return "unclassified"
}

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

func assertJobsTwelveUpgrade(t *testing.T, before, after upgradeState) {
	t.Helper()
	expected := maps.Clone(before.metadata)
	expected["schema:jobs"] = "14"
	if before.version != jobsFixtureBaseVersion || after.version != jobsFixtureBaseVersion || !reflect.DeepEqual(expected, after.metadata) {
		t.Fatal("upgrade changed undeclared metadata/base")
	}
	added := []string{"worker_host_wake_claims", "worker_launches"}
	if len(after.tables) != len(before.tables)+len(added) {
		t.Fatal("upgrade changed the number of tables beyond its declared additions")
	}
	for _, name := range added {
		_, hadTable := before.tables[name]
		_, hasTable := after.tables[name]
		if hadTable || !hasTable || after.counts[name] != 0 {
			t.Fatalf("upgrade must add an empty %s table", name)
		}
	}
	for name, hash := range before.tables {
		if after.counts[name] != before.counts[name] || (name != "metadata" && after.tables[name] != hash) {
			t.Fatal("upgrade changed retained table", name)
		}
	}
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

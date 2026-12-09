package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
)

const multiConnectorToken = "synthetic-multi-project-connector-token"

func multiConnectorProject(index int) string { return fmt.Sprintf("project-%02d", index) }

func multiConnectorFixture(t *testing.T, projects int) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.DB().Exec(`INSERT INTO credentials VALUES('connector','connector-principal',?,0,0)`, tokenHash(multiConnectorToken)); err != nil {
		t.Fatal(err)
	}
	for i := range projects {
		project := multiConnectorProject(i)
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO projects VALUES(?,?,?,?)`, []any{project, project, i + 1, "synthetic/" + project}},
			{`INSERT INTO project_handles VALUES(?,?)`, []any{project, project}},
			{`INSERT INTO workers VALUES(?,'worker','Worker'),(?,'other-worker','Other worker')`, []any{project, project}},
			{`INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES('connector',?,1,1,1)`, []any{project}},
		} {
			if _, err := s.DB().Exec(statement.query, statement.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s, dir
}

func multiConnectorBind(t *testing.T, s *Store, projects ...int) {
	t.Helper()
	tx, err := s.writer.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, project := range projects {
		if err := BindConnectorCredential(t.Context(), tx, "connector", multiConnectorProject(project), "worker"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func multiConnectorRequest(s *Store, project, worker string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://synthetic.test/", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+multiConnectorToken)
	r.Header.Set("X-FC-Worker", worker)
	r.Header.Set("X-FC-Instance", s.InstanceID())
	return r
}

func multiConnectorAccess(t *testing.T, s *Store) ConnectorAccess {
	t.Helper()
	access, token, err := s.AuthenticateConnector(multiConnectorRequest(s, "", ""))
	if err != nil || token != multiConnectorToken {
		t.Fatalf("connector authentication: %v", err)
	}
	return access
}

func multiConnectorExec(t *testing.T, s *Store, statement string, args ...any) {
	t.Helper()
	if _, err := s.DB().Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

func TestMultiProjectConnectorBindingsBoundedImmutableAndActive(t *testing.T) {
	s, _ := multiConnectorFixture(t, 18)
	if MaxConnectorProjects != 16 {
		t.Fatal("connector project limit changed")
	}
	multiConnectorBind(t, s, 15)
	// SQLite REPLACE can bypass delete triggers: the insert guard must reject
	// rebinding the same project before the overall project cap is reached.
	if _, err := s.DB().Exec(`INSERT OR REPLACE INTO connector_credentials VALUES('connector','project-15','other-worker')`); err == nil {
		t.Fatal("replacement bypassed immutable project/worker binding")
	}
	// Reverse insertion order must not affect deterministic discovery order.
	multiConnectorExec(t, s, `INSERT INTO connector_credentials VALUES('connector','project-14','other-worker')`)
	for i := 13; i >= 0; i-- {
		multiConnectorBind(t, s, i)
	}
	access := multiConnectorAccess(t, s)
	if !access.MultiProject || len(access.Bindings) != 16 {
		t.Fatalf("bounded multi-project access: %+v", access)
	}
	for i, binding := range access.Bindings {
		worker := "worker"
		if i == 14 {
			worker = "other-worker"
		}
		if binding != (ConnectorBinding{ProjectID: multiConnectorProject(i), WorkerID: worker, write: true, manage: true}) {
			t.Fatalf("discovery order or permission snapshot changed: %+v", access)
		}
	}
	for _, statement := range []string{
		`UPDATE connector_credentials SET worker_id='other-worker' WHERE project_id='project-00'`,
		`UPDATE connector_credentials SET project_id='project-16' WHERE project_id='project-00'`,
		`DELETE FROM connector_credentials WHERE project_id='project-00'`,
		`INSERT INTO connector_credentials VALUES('connector','project-00','other-worker')`,
		`INSERT INTO connector_credentials VALUES('connector','project-16','worker')`,
	} {
		if _, err := s.DB().Exec(statement); err == nil {
			t.Fatalf("immutable binding or project cap bypassed: %s", statement)
		}
	}
	// Revoking a grant neither releases the cap nor removes connector identity.
	multiConnectorExec(t, s, `UPDATE grants SET can_read=0,can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	if _, err := s.DB().Exec(`INSERT INTO connector_credentials VALUES('connector','project-16','worker')`); err == nil {
		t.Fatal("grant revocation released an immutable binding slot")
	}
	access = multiConnectorAccess(t, s)
	if !access.MultiProject || len(access.Bindings) != 15 || access.Bindings[0].ProjectID != "project-01" {
		t.Fatalf("revocation affected other projects: %+v", access)
	}

	for _, kind := range []string{"admin", "revoked", "ordinary"} {
		admin, revoked := kind == "admin", kind == "revoked"
		multiConnectorExec(t, s, `INSERT INTO credentials VALUES(?,?,?,?,?)`, kind, kind+"-principal", tokenHash("synthetic-"+kind), admin, revoked)
		multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES(?,'project-17',1,1)`, kind)
		if kind != "ordinary" {
			if _, err := s.DB().Exec(`INSERT INTO connector_credentials VALUES(?,'project-17','worker')`, kind); err == nil {
				t.Fatalf("%s credential received a connector binding", kind)
			}
		}
	}
	for _, statement := range []string{
		`INSERT INTO connector_credentials VALUES('ordinary','project-00','worker')`, // No grant.
		`INSERT INTO connector_credentials VALUES('ordinary','project-17','missing-worker')`,
	} {
		if _, err := s.DB().Exec(statement); err == nil {
			t.Fatalf("binding checks or foreign keys bypassed: %s", statement)
		}
	}
	// The same eligible project and worker can take a second credential's
	// first binding while the original credential remains at its own cap.
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('ordinary','project-16',1,1)`)
	multiConnectorExec(t, s, `INSERT INTO connector_credentials VALUES('ordinary','project-16','worker')`)
	if _, err := s.DB().Exec(`INSERT INTO connector_credentials VALUES('connector','project-16','worker')`); err == nil {
		t.Fatal("another credential's binding changed the original credential's cap")
	}
	// Satisfy all foreign keys so a missing CHECK cannot masquerade as
	// enforcement by an unrelated binding constraint.
	multiConnectorExec(t, s, `INSERT INTO projects VALUES('','Empty project fixture',9001,'synthetic/empty-project')`)
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('ordinary','',1,1)`)
	multiConnectorExec(t, s, `INSERT INTO workers VALUES('','worker','Fixture parent'),('project-17','','Fixture empty worker')`)
	for _, statement := range []string{
		`INSERT INTO connector_credentials VALUES('ordinary','','worker')`,
		`INSERT INTO connector_credentials VALUES('ordinary','project-17','')`,
	} {
		_, err := s.DB().Exec(statement)
		var sqlite interface{ Code() int }
		if !errors.As(err, &sqlite) || sqlite.Code() != 275 { // SQLITE_CONSTRAINT_CHECK
			t.Fatalf("nonempty binding check was not the refusing constraint: %v", err)
		}
	}
	// The public transaction helper still enforces worker activity for issuance.
	multiConnectorExec(t, s, `INSERT INTO worker_retirements VALUES('project-17','worker','2026-11-01T00:00:00Z','synthetic-actor')`)
	tx, err := s.writer.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = BindConnectorCredential(t.Context(), tx, "ordinary", "project-17", "worker")
	_ = tx.Rollback()
	receiptCode(t, err, "worker_retired")
	if got := receiptRows(t, s.DB(), `PRAGMA foreign_key_check`); len(got) != 0 {
		t.Fatal("connector schema has invalid foreign keys", got)
	}
}

func TestMultiProjectConnectorModeUsesHistoricalBindings(t *testing.T) {
	s, _ := multiConnectorFixture(t, 4)
	multiConnectorBind(t, s, 2)
	if access := multiConnectorAccess(t, s); access.MultiProject || len(access.Bindings) != 1 || access.Bindings[0].ProjectID != "project-02" {
		t.Fatalf("single binding lost legacy mode: %+v", access)
	}
	multiConnectorBind(t, s, 3, 1, 0)
	multiConnectorExec(t, s, `UPDATE grants SET can_read=0,can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	multiConnectorExec(t, s, `INSERT INTO worker_retirements VALUES('project-01','worker','2026-11-01T00:00:00Z','synthetic-actor')`)
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-03'`)
	access := multiConnectorAccess(t, s)
	want := ConnectorAccess{MultiProject: true, Bindings: []ConnectorBinding{
		{ProjectID: "project-02", WorkerID: "worker", write: true, manage: true},
		{ProjectID: "project-03", WorkerID: "worker"},
	}}
	if !reflect.DeepEqual(access, want) {
		t.Fatalf("inactive bindings or permission changes not isolated: got %+v, want %+v", access, want)
	}
	multiConnectorExec(t, s, `UPDATE grants SET can_read=0 WHERE credential_id='connector' AND project_id='project-03'`)
	if access := multiConnectorAccess(t, s); !access.MultiProject || len(access.Bindings) != 1 || access.Bindings[0].ProjectID != "project-02" {
		t.Fatalf("one survivor incorrectly reverted to legacy mode: %+v", access)
	}
	multiConnectorExec(t, s, `UPDATE grants SET can_read=0,can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-02'`)
	access, token, err := s.AuthenticateConnector(multiConnectorRequest(s, "", ""))
	receiptCode(t, err, "unauthorized")
	if len(access.Bindings) != 0 || access.MultiProject || token != "" {
		t.Fatal("unusable connector returned access or a token")
	}
	// Authentication still recognizes a connector, even with no active grant.
	identity, err := s.Authenticate(multiConnectorRequest(s, "", ""))
	if err != nil || !identity.connector {
		t.Fatal("connector identity depended on current grants", err)
	}
}

func TestMultiProjectConnectorNativeScopeAndBrowserIsolation(t *testing.T) {
	s, _ := multiConnectorFixture(t, 4)
	multiConnectorBind(t, s, 2, 0)
	multiConnectorExec(t, s, `INSERT INTO connector_credentials VALUES('connector','project-01','other-worker')`)
	multiConnectorExec(t, s, `UPDATE grants SET can_manage=0 WHERE credential_id='connector' AND project_id='project-01'`)
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-02'`)
	for _, tc := range []struct {
		project, worker, permission, code string
	}{
		{"project-00", "worker", "read", ""},
		{"project-00", "worker", "write", ""},
		{"project-00", "worker", "admin", ""},
		{"project-01", "other-worker", "write", ""},
		{"project-01", "other-worker", "admin", "forbidden"},
		{"project-01", "worker", "read", "forbidden"},
		{"project-02", "worker", "read", ""},
		{"project-02", "worker", "write", "forbidden"},
		{"project-02", "worker", "admin", "forbidden"},
		{"project-00", "other-worker", "read", "forbidden"},
		{"project-01", "", "read", "forbidden"},
		{"project-03", "worker", "read", "forbidden"}, // Grant exists, but no binding.
		{"project-03", "worker", "admin", "forbidden"},
		{"", "", "admin", "forbidden"},
	} {
		t.Run(tc.project+"/"+tc.worker+"/"+tc.permission, func(t *testing.T) {
			r := multiConnectorRequest(s, tc.project, tc.worker)
			var scope Scope
			var err error
			if tc.permission == "admin" {
				scope, err = s.AdminScope(r)
			} else {
				scope, err = s.Scope(r, tc.permission)
			}
			if tc.code != "" {
				receiptCode(t, err, tc.code)
				return
			}
			if err != nil || scope.ProjectID != tc.project || scope.WorkerID != tc.worker || !scope.connector {
				t.Fatal("selected connector scope changed", err)
			}
			if err := s.Read(t.Context(), scope, func(context.Context, *sql.Tx) error { return nil }); err != nil {
				t.Fatal("valid scope failed transaction reauthorization", err)
			}
			forged := scope
			forged.WorkerID = "other-worker"
			if forged.WorkerID == scope.WorkerID {
				forged.WorkerID = "worker"
			}
			for _, attributed := range []bool{scope.connector, false} {
				// The worker must be checked both with the original cached
				// attribution and with it absent.
				forged.connector = attributed
				called := false
				err = s.Read(t.Context(), forged, func(context.Context, *sql.Tx) error { called = true; return nil })
				receiptCode(t, err, "forbidden")
				if called {
					t.Fatalf("mismatched worker invoked read callback (cached attribution=%t)", attributed)
				}
			}
			forged = scope
			forged.ProjectID = "project-03"
			err = s.Read(t.Context(), forged, func(context.Context, *sql.Tx) error { t.Fatal("unbound project invoked read callback"); return nil })
			receiptCode(t, err, "forbidden")
		})
	}
	const ordinaryToken = "synthetic-browser-eligible-token"
	multiConnectorExec(t, s, `INSERT INTO credentials VALUES('browser-eligible','ordinary-principal',?,0,0)`, tokenHash(ordinaryToken))
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('browser-eligible','project-00',1,1)`)
	const browserID = "0123456789abcdef0123456789abcdef"
	control := multiConnectorRequest(s, "project-00", "worker")
	control.Header.Set("Authorization", "Bearer "+ordinaryToken)
	if _, cookie, err := s.CreateBrowserSession(control, browserID); err != nil || cookie == nil {
		t.Fatalf("ordinary credential did not receive a browser session: %v", err)
	}
	for i := range 4 {
		worker := "worker"
		if i == 1 {
			worker = "other-worker"
		}
		r := multiConnectorRequest(s, multiConnectorProject(i), worker)
		_, cookie, err := s.CreateBrowserSession(r, browserID)
		receiptCode(t, err, "forbidden")
		if cookie != nil {
			t.Fatal("connector received a browser cookie")
		}
	}
	// Revoking one project cannot turn the same credential into an unbound
	// native principal on an unbound grant in a different project.
	multiConnectorExec(t, s, `UPDATE grants SET can_read=0,can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	_, err := s.Scope(multiConnectorRequest(s, "project-03", "other-worker"), "read")
	receiptCode(t, err, "forbidden")
	if _, err := s.Scope(multiConnectorRequest(s, "project-01", "other-worker"), "write"); err != nil {
		t.Fatal("another project's revocation removed valid native access", err)
	}
}

func TestMultiProjectConnectorNativeMutationAfterUnrelatedGrantDowngrade(t *testing.T) {
	s, _ := multiConnectorFixture(t, 2)
	multiConnectorBind(t, s, 0, 1)
	scope, err := s.Scope(multiConnectorRequest(s, "project-01", "worker"), "write")
	if err != nil {
		t.Fatal("acquire native write scope:", err)
	}
	mutation := Mutation{
		Operation: "test.native-connector-write",
		Target:    "project-01",
		Key:       "unaffected-native-write",
		Request:   struct{}{},
	}
	receipt, err := s.Mutate(t.Context(), scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
		_, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('test:unaffected-native-write','committed')`)
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal("authorized native mutation failed:", err)
	}
	var marker string
	if err := s.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='test:unaffected-native-write'`).Scan(&marker); err != nil || marker != "committed" {
		t.Fatalf("native mutation did not commit a durable marker: %q, %v", marker, err)
	}
	noReplayCallback := func(context.Context, *sql.Tx) (any, error) {
		t.Fatal("exact receipt replay invoked the mutation callback")
		return nil, nil
	}
	// Downgrading the unrelated project must not affect fresh writes or
	// recovery of a committed receipt in the already authorized project.
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	fresh := mutation
	fresh.Key = "fresh-after-unrelated-downgrade"
	const freshMarkerKey = "test:fresh-native-write-after-unrelated-downgrade"
	if _, err := s.Mutate(t.Context(), scope, fresh, func(ctx context.Context, tx *sql.Tx) (any, error) {
		_, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?)`, freshMarkerKey, "committed")
		return struct{}{}, err
	}); err != nil {
		t.Fatal("unrelated downgrade blocked a fresh mutation:", err)
	}
	marker = ""
	if err := s.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key=?`, freshMarkerKey).Scan(&marker); err != nil || marker != "committed" {
		t.Fatalf("fresh native mutation did not commit after unrelated downgrade: %q, %v", marker, err)
	}
	if replay, found, err := s.Replay(t.Context(), scope, mutation); err != nil || !found || !bytes.Equal(replay, receipt) {
		t.Fatalf("unrelated downgrade changed exact replay: found=%t, err=%v", found, err)
	}
	if replay, err := s.Mutate(t.Context(), scope, mutation, noReplayCallback); err != nil || !bytes.Equal(replay, receipt) {
		t.Fatalf("unrelated downgrade changed exact mutation replay: %v", err)
	}
	// The selected project must use its own grant even while another
	// project remains writable through this connector.
	multiConnectorExec(t, s, `UPDATE grants SET can_write=1,can_manage=1 WHERE credential_id='connector' AND project_id='project-00'`)
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-01'`)
	if _, err := s.Scope(multiConnectorRequest(s, "project-00", "worker"), "write"); err != nil {
		t.Fatal("unrelated project is not writable during selected downgrade:", err)
	}
	if _, err := s.Scope(multiConnectorRequest(s, "project-01", "worker"), "read"); err != nil {
		t.Fatal("write downgrade unexpectedly removed read access:", err)
	}
	if replay, found, err := s.Replay(t.Context(), scope, mutation); found || len(replay) != 0 {
		t.Fatal("selected downgrade disclosed the committed write receipt")
	} else {
		receiptCode(t, err, "forbidden")
	}
	if replay, err := s.Mutate(t.Context(), scope, mutation, noReplayCallback); len(replay) != 0 {
		t.Fatal("selected downgrade disclosed the committed receipt through mutation")
	} else {
		receiptCode(t, err, "forbidden")
	}
	called := false
	_, err = s.Mutate(t.Context(), scope, Mutation{
		Operation: "test.native-connector-write",
		Target:    "project-01",
		Key:       "selected-project-now-read-only",
		Request:   struct{}{},
	}, func(context.Context, *sql.Tx) (any, error) {
		called = true
		return struct{}{}, nil
	})
	receiptCode(t, err, "forbidden")
	if called {
		t.Fatal("mutation callback ran after selected project became read-only")
	}
}

func TestMultiProjectConnectorReauthorizationIsSelectedAndPermissionPinned(t *testing.T) {
	for _, tc := range []struct {
		name, change       string
		initiallyWriteOnly bool
	}{
		{"read revoked", `UPDATE grants SET can_read=0,can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`, false},
		{"write removed", `UPDATE grants SET can_write=0 WHERE credential_id='connector' AND project_id='project-00'`, true},
		{"management removed", `UPDATE grants SET can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`, false},
		{"worker retired", `INSERT INTO worker_retirements VALUES('project-00','worker','2026-11-01T00:00:00Z','synthetic-actor')`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := multiConnectorFixture(t, 2)
			multiConnectorBind(t, s, 1, 0)
			if tc.initiallyWriteOnly {
				multiConnectorExec(t, s, `UPDATE grants SET can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
			}
			original := multiConnectorAccess(t, s)
			if len(original.Bindings) != 2 || original.Bindings[0].ProjectID != "project-00" || original.Bindings[1].ProjectID != "project-01" {
				t.Fatalf("expected both ordered project bindings, got %+v", original.Bindings)
			}
			if tc.initiallyWriteOnly {
				binding := original.Bindings[0]
				if binding.ProjectID != "project-00" || !binding.write || binding.manage {
					t.Fatal("write revocation fixture must capture precisely read/write authority")
				}
			}
			multiConnectorExec(t, s, tc.change)
			receiptCode(t, s.ReauthorizeConnector(t.Context(), multiConnectorToken, original.Bindings[0]), "unauthorized")
			if err := s.ReauthorizeConnector(t.Context(), multiConnectorToken, original.Bindings[1]); err != nil {
				t.Fatal("unrelated project change invalidated selected response", err)
			}
			current := multiConnectorAccess(t, s)
			if !current.MultiProject {
				t.Fatal("remaining project lost its multi-project identity")
			}
			var found bool
			for _, binding := range current.Bindings {
				found = found || binding == original.Bindings[1]
			}
			if !found {
				t.Fatalf("rediscovery lost the unaffected binding: %+v", current.Bindings)
			}
			forged := original.Bindings[1]
			forged.WorkerID = "other-worker"
			receiptCode(t, s.ReauthorizeConnector(t.Context(), multiConnectorToken, forged), "unauthorized")
			multiConnectorExec(t, s, `UPDATE credentials SET revoked=1 WHERE id='connector'`)
			receiptCode(t, s.ReauthorizeConnector(t.Context(), multiConnectorToken, original.Bindings[1]), "unauthorized")
			_, _, err := s.AuthenticateConnector(multiConnectorRequest(s, "", ""))
			receiptCode(t, err, "unauthorized")
		})
	}
	// A read-only snapshot can remain usable when a later write upgrade is
	// removed again; reauthorization pins original permissions, not later ones.
	s, _ := multiConnectorFixture(t, 2)
	multiConnectorBind(t, s, 0, 1)
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	readOnly := multiConnectorAccess(t, s).Bindings[0]
	multiConnectorExec(t, s, `UPDATE grants SET can_write=1 WHERE credential_id='connector' AND project_id='project-00'`)
	if err := s.ReauthorizeConnector(t.Context(), multiConnectorToken, readOnly); err != nil {
		t.Fatal("permission upgrade invalidated a read-only result", err)
	}
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0 WHERE credential_id='connector' AND project_id='project-00'`)
	if err := s.ReauthorizeConnector(t.Context(), multiConnectorToken, readOnly); err != nil {
		t.Fatal("original read-only permission snapshot was not retained", err)
	}
	multiConnectorExec(t, s, `UPDATE grants SET can_read=0 WHERE credential_id='connector' AND project_id='project-00'`)
	receiptCode(t, s.ReauthorizeConnector(t.Context(), multiConnectorToken, readOnly), "unauthorized")
}

func TestMultiProjectConnectorManagementReplayAndRetainedAdministrator(t *testing.T) {
	s, _ := multiConnectorFixture(t, 3)
	multiConnectorBind(t, s, 1, 0)
	var scopes []Scope
	checkReceiptProject := func(raw json.RawMessage, project string) {
		t.Helper()
		var fields map[string]string
		if err := json.Unmarshal(raw, &fields); err != nil || fields["project_id"] != project {
			t.Fatalf("receipt project = %q, want %q (decode: %v)", fields["project_id"], project, err)
		}
	}
	mutation := Mutation{Operation: "test.connector.manage", Target: "settings", Key: "original-key", Request: "original"}
	for i := range 2 {
		scope, err := s.AdminScope(multiConnectorRequest(s, multiConnectorProject(i), "worker"))
		if err != nil {
			t.Fatal(err)
		}
		scopes = append(scopes, scope)
		receipt, err := s.Mutate(t.Context(), scope, mutation, func(context.Context, *sql.Tx) (any, error) {
			return map[string]string{"project_id": scope.ProjectID}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		checkReceiptProject(receipt, multiConnectorProject(i))
	}
	checkRetained := func(project, worker, code string) {
		t.Helper()
		tx, err := s.writer.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		err = CheckProjectAdministrator(t.Context(), tx, project, "connector-principal", worker)
		_ = tx.Rollback()
		if code == "" {
			if err != nil {
				t.Fatal("retained selected project manager was rejected", err)
			}
		} else {
			receiptCode(t, err, code)
		}
	}
	checkRetained("project-00", "worker", "")
	checkRetained("project-01", "worker", "")
	checkRetained("project-01", "other-worker", "forbidden")
	checkRetained("project-02", "worker", "forbidden")
	multiConnectorExec(t, s, `UPDATE grants SET can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	checkRetained("project-00", "worker", "forbidden")
	checkRetained("project-01", "worker", "")
	err := s.Read(t.Context(), scopes[0], func(context.Context, *sql.Tx) error {
		t.Fatal("downgraded management read invoked callback")
		return nil
	})
	receiptCode(t, err, "forbidden")
	deniedReplay, found, err := s.Replay(t.Context(), scopes[0], mutation)
	receiptCode(t, err, "forbidden")
	if found || len(deniedReplay) != 0 {
		t.Fatalf("downgraded management replay returned receipt: found=%v bytes=%d", found, len(deniedReplay))
	}
	deniedMutation, err := s.Mutate(t.Context(), scopes[0], mutation, func(context.Context, *sql.Tx) (any, error) {
		t.Fatal("downgraded replay invoked mutation")
		return nil, nil
	})
	receiptCode(t, err, "forbidden")
	if len(deniedMutation) != 0 {
		t.Fatalf("downgraded management mutation returned %d receipt bytes", len(deniedMutation))
	}
	replayed, found, err := s.Replay(t.Context(), scopes[1], mutation)
	if err != nil || !found {
		t.Fatal("another project's downgrade invalidated management replay", err)
	}
	checkReceiptProject(replayed, "project-01")
	multiConnectorExec(t, s, `INSERT INTO worker_retirements VALUES('project-01','worker','2026-11-01T00:00:00Z','synthetic-actor')`)
	checkRetained("project-01", "worker", "forbidden")
	err = s.Read(t.Context(), scopes[1], func(context.Context, *sql.Tx) error { t.Fatal("retired manager invoked callback"); return nil })
	receiptCode(t, err, "unauthorized")
	deniedReplay, found, err = s.Replay(t.Context(), scopes[1], mutation)
	receiptCode(t, err, "unauthorized")
	if found || len(deniedReplay) != 0 {
		t.Fatalf("retired manager replay returned receipt: found=%v bytes=%d", found, len(deniedReplay))
	}
	deniedMutation, err = s.Mutate(t.Context(), scopes[1], mutation, func(context.Context, *sql.Tx) (any, error) {
		t.Fatal("retired manager replay invoked mutation")
		return nil, nil
	})
	receiptCode(t, err, "unauthorized")
	if len(deniedMutation) != 0 {
		t.Fatalf("retired manager mutation returned %d receipt bytes", len(deniedMutation))
	}
}

func TestMultiProjectConnectorRetainedAdministratorAfterCredentialRevocation(t *testing.T) {
	s, _ := multiConnectorFixture(t, 2)
	multiConnectorBind(t, s, 0, 1)
	checkManager := func() error {
		t.Helper()
		tx, err := s.writer.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return CheckProjectAdministrator(t.Context(), tx, "project-01", "connector-principal", "worker")
	}
	if err := checkManager(); err != nil {
		t.Fatal("active selected project manager was rejected", err)
	}
	// Keep the same active worker, binding and full grant; revoke only its credential.
	multiConnectorExec(t, s, `UPDATE credentials SET revoked=1 WHERE id='connector'`)
	receiptCode(t, checkManager(), "forbidden")
}

func TestMultiProjectConnectorRejectsNonConnectorAndMalformedBearers(t *testing.T) {
	s, _ := multiConnectorFixture(t, 1)
	multiConnectorBind(t, s, 0)
	multiConnectorExec(t, s, `INSERT INTO credentials VALUES('ordinary','ordinary-principal',?,0,0),('admin','admin-principal',?,1,0)`, tokenHash("synthetic-ordinary-token"), tokenHash("synthetic-admin-token"))
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('ordinary','project-00',1,1)`)
	// Model an opaque hash from a retained store. If the connector accidentally
	// skips its grammar check, the malformed presentation is not rejected merely
	// because its hash has no corresponding usable binding.
	commaToken := multiConnectorToken + ","
	multiConnectorExec(t, s, `INSERT INTO credentials VALUES('comma','comma-principal',?,0,0)`, tokenHash(commaToken))
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('comma','project-00',1,1)`)
	multiConnectorExec(t, s, `INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES('comma','project-00','worker')`)

	bearer := "Bearer " + multiConnectorToken
	// Verify the parser itself so the absence of a credential with this
	// opaque token cannot hide a framing regression.
	for _, malformed := range []string{bearer + " ", "Bearer \t" + multiConnectorToken} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", malformed)
		token, err := bearerToken(r)
		receiptCode(t, err, "unauthorized")
		if token != "" {
			t.Fatal("malformed bearer framing yielded a token")
		}
	}
	for _, tc := range []struct {
		name    string
		headers []string
	}{
		{"missing header", nil},
		{"unknown credential", []string{"Bearer missing-token"}},
		{"empty credential", []string{"Bearer"}},
		{"wrong scheme", []string{"Basic " + multiConnectorToken}},
		{"duplicate Authorization fields", []string{bearer, bearer}},
		{"comma in retained credential", []string{"Bearer " + commaToken}},
		{"trailing space", []string{bearer + " "}},
		{"empty after separator", []string{"Bearer   "}},
		{"tab after space", []string{"Bearer \t" + multiConnectorToken}},
		{"ordinary credential", []string{"Bearer synthetic-ordinary-token"}},
		{"administrator credential", []string{"Bearer synthetic-admin-token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			for _, header := range tc.headers {
				r.Header.Add("Authorization", header)
			}
			access, token, err := s.AuthenticateConnector(r)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != "unauthorized" || failure.Status != http.StatusUnauthorized ||
				!failure.bearerChallenge || token != "" || len(access.Bindings) != 0 {
				t.Fatal("invalid connector did not fail closed with a bearer challenge")
			}
		})
	}
	for _, prefix := range []string{"Bearer ", "bearer ", "bEaReR ", "Bearer   "} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", prefix+multiConnectorToken)
		access, token, err := s.AuthenticateConnector(r)
		if err != nil || token != multiConnectorToken || len(access.Bindings) != 1 || access.Bindings[0].ProjectID != "project-00" {
			t.Fatalf("%s did not retain ordinary connector authentication: %v", prefix, err)
		}
	}

	// Native ordinary and instance-administrator behavior remains unchanged.
	r := multiConnectorRequest(s, "project-00", "other-worker")
	r.Header.Set("Authorization", "Bearer synthetic-ordinary-token")
	if _, err := s.Scope(r, "write"); err != nil {
		t.Fatal("ordinary credential became worker-bound", err)
	}
	r.Header.Set("Authorization", "Bearer synthetic-admin-token")
	r.SetPathValue("project_id", "")
	r.Header.Del("X-FC-Worker")
	if _, err := s.AdminScope(r); err != nil {
		t.Fatal("instance administrator lost native access", err)
	}
}

// Replace the current worker table with the predecessor physical layout before
// an upgrade fixture is reopened. Keep references to the original table name.
func multiConnectorPredecessorWorkers(t *testing.T, s *Store) {
	t.Helper()
	conn, err := s.writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, statement := range []string{
		"PRAGMA foreign_keys=OFF", "BEGIN EXCLUSIVE",
		"CREATE TABLE workers_predecessor" + predecessorWorkerColumns,
		"INSERT INTO workers_predecessor SELECT * FROM workers",
		"DROP TABLE workers", "DELETE FROM metadata WHERE key='schema:worker_display_order'", "PRAGMA legacy_alter_table=ON",
		"ALTER TABLE workers_predecessor RENAME TO workers",
		"PRAGMA legacy_alter_table=OFF", "COMMIT", "PRAGMA foreign_keys=ON",
	} {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("construct predecessor workers: %s: %v", statement, err)
		}
	}
}

// frozenConnectorCredentialV4DDL is the predecessor writer layout. Keep it
// independent of the production schema validator so compatibility tests detect
// revisions to its exact sqlite_schema expectations.
const frozenConnectorCredentialV4DDL = `CREATE TABLE connector_credentials (
		credential_id TEXT NOT NULL PRIMARY KEY REFERENCES credentials(id),
		project_id TEXT NOT NULL CHECK(project_id<>''),
		worker_id TEXT NOT NULL CHECK(worker_id<>''),
		FOREIGN KEY (credential_id,project_id) REFERENCES grants(credential_id,project_id),
		FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
	);
		CREATE TRIGGER connector_binding_update BEFORE UPDATE ON connector_credentials
	BEGIN SELECT RAISE(ABORT, 'immutable connector binding'); END;
		CREATE TRIGGER connector_binding_delete BEFORE DELETE ON connector_credentials
	BEGIN SELECT RAISE(ABORT, 'immutable connector binding'); END;
		CREATE TRIGGER connector_binding_insert BEFORE INSERT ON connector_credentials
	WHEN EXISTS (SELECT 1 FROM connector_credentials WHERE credential_id=NEW.credential_id)
	OR NOT EXISTS (SELECT 1 FROM credentials WHERE id=NEW.credential_id AND is_admin=0 AND revoked=0)
	BEGIN SELECT RAISE(ABORT, 'invalid connector binding'); END;`

func multiConnectorV4Fixture(t *testing.T) (*Store, string) {
	t.Helper()
	s, dir := multiConnectorFixture(t, 2)
	for _, statement := range []string{
		"DROP TRIGGER connector_binding_update", "DROP TRIGGER connector_binding_delete", "DROP TRIGGER connector_binding_insert", "DROP TABLE connector_credentials",
	} {
		multiConnectorExec(t, s, statement)
	}
	multiConnectorExec(t, s, frozenConnectorCredentialV4DDL)
	multiConnectorBind(t, s, 0)
	if _, err := s.DB().Exec(`INSERT INTO connector_credentials VALUES('connector','project-01','worker')`); err == nil {
		t.Fatal("v4 fixture did not enforce one project per credential")
	}
	multiConnectorExec(t, s, `INSERT INTO credentials VALUES('revoked','revoked-principal',?,0,0)`, tokenHash("synthetic-revoked-connector-token"))
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('revoked','project-01',1,1)`)
	multiConnectorExec(t, s, `INSERT INTO connector_credentials VALUES('revoked','project-01','worker')`)
	multiConnectorExec(t, s, `UPDATE credentials SET revoked=1 WHERE id='revoked'`)
	multiConnectorPredecessorWorkers(t, s)
	multiConnectorExec(t, s, `PRAGMA user_version=4`)
	return s, dir
}

func TestMultiProjectConnectorV4MigrationPreservesHistoryAndCanonicalSchema(t *testing.T) {
	old, dir := multiConnectorV4Fixture(t)
	scope, err := old.Scope(multiConnectorRequest(old, "project-00", "worker"), "write")
	if err != nil {
		t.Fatal(err)
	}
	mutation := Mutation{Operation: "fixture.save", Target: "v4-history", Key: "v4-history"}
	original, err := old.Mutate(t.Context(), scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return struct{}{}, AppendEvent(ctx, tx, scope, "fixture.saved", "v4-history", 1, struct{}{})
	})
	if err != nil {
		t.Fatal(err)
	}
	var eventCount, receiptCount int
	if err := old.DB().QueryRow(`SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM receipts)`).Scan(&eventCount, &receiptCount); err != nil || eventCount != 1 || receiptCount != 1 {
		t.Fatalf("v4 history fixture: events=%d receipts=%d err=%v", eventCount, receiptCount, err)
	}
	queries := []string{
		`SELECT * FROM connector_credentials ORDER BY credential_id,project_id`,
		`SELECT * FROM credentials ORDER BY id`, `SELECT * FROM grants ORDER BY credential_id,project_id`,
		`SELECT * FROM projects ORDER BY id`, `SELECT * FROM workers ORDER BY project_id,id`,
		`SELECT * FROM metadata WHERE key<>'schema:worker_display_order' ORDER BY key`, `SELECT * FROM events ORDER BY sequence`, `SELECT * FROM receipts`,
		`SELECT type,name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' AND name NOT LIKE 'connector_%' AND name NOT IN ('workers','workers_project_name','workers_project_display_name') ORDER BY type,name`,
	}
	before := make([][][]string, len(queries))
	for i, query := range queries {
		before[i] = receiptRows(t, old.DB(), query)
	}
	instance := old.InstanceID()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.InstanceID() != instance {
		t.Fatal("migration changed instance identity")
	}
	for i, query := range queries {
		if !reflect.DeepEqual(receiptRows(t, s.DB(), query), before[i]) {
			t.Fatalf("migration changed retained history or unrelated schema: %s", query)
		}
	}
	scope, err = s.Scope(multiConnectorRequest(s, "project-00", "worker"), "write")
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := s.Mutate(t.Context(), scope, mutation, func(context.Context, *sql.Tx) (any, error) {
		t.Fatal("receipt replay executed the mutation again")
		return nil, nil
	})
	if err != nil || !bytes.Equal(replayed, original) {
		t.Fatalf("retained receipt replay returned %s, want %s: %v", replayed, original, err)
	}
	if got := receiptRows(t, s.DB(), `PRAGMA user_version`); !reflect.DeepEqual(got, [][]string{{"6"}}) {
		t.Fatal("v4 migration did not advance to the current base version", got)
	}
	for i, name := range []string{"connector_credentials", "connector_binding_update", "connector_binding_delete", "connector_binding_insert"} {
		var actual string
		if err := s.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name=?`, name).Scan(&actual); err != nil || actual != ConnectorCredentialSchemaSQL()[i] {
			t.Fatalf("migrated object is not canonical v5: %s: %v", name, err)
		}
	}
	if got := receiptRows(t, s.DB(), `SELECT name FROM sqlite_schema WHERE name='connector_credentials_v4'`); len(got) != 0 {
		t.Fatal("migration retained a predecessor table", got)
	}
	if access := multiConnectorAccess(t, s); access.MultiProject || len(access.Bindings) != 1 {
		t.Fatal("migrated single binding was not legacy mode")
	}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer synthetic-revoked-connector-token")
	_, _, err = s.AuthenticateConnector(r)
	receiptCode(t, err, "unauthorized")
	multiConnectorExec(t, s, `INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('revoked','project-00',1,1)`)
	if _, err := s.DB().Exec(`INSERT INTO connector_credentials VALUES('revoked','project-00','worker')`); err == nil {
		t.Fatal("new insert guard permitted a revoked credential")
	}
	multiConnectorBind(t, s, 1)
	if access := multiConnectorAccess(t, s); !access.MultiProject || len(access.Bindings) != 2 {
		t.Fatal("migrated schema did not permit a second project")
	}
	if got := receiptRows(t, s.DB(), `PRAGMA foreign_key_check`); len(got) != 0 {
		t.Fatal("migration broke connector foreign keys", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), dir)
	if err != nil {
		t.Fatal("v5 reopen failed", err)
	}
	defer s.Close()
	if access := multiConnectorAccess(t, s); !access.MultiProject || len(access.Bindings) != 2 {
		t.Fatal("v5 reopen changed multi-project mode")
	}
}

func TestMultiProjectConnectorV4MigrationFailureIsAtomic(t *testing.T) {
	for _, change := range []string{
		`CREATE TABLE connector_credentials_v4(conflict TEXT)`,
		`ALTER TABLE connector_credentials RENAME COLUMN worker_id TO broken_worker`,
		`CREATE TABLE workers_v6(conflict TEXT)`,
	} {
		t.Run(change, func(t *testing.T) {
			old, dir := multiConnectorV4Fixture(t)
			scope, err := old.Scope(multiConnectorRequest(old, "project-00", "worker"), "write")
			if err != nil {
				t.Fatal(err)
			}
			mutation := Mutation{Operation: "fixture.save", Target: "v4-rollback", Key: "v4-rollback"}
			original, err := old.Mutate(t.Context(), scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
				return struct{}{}, AppendEvent(ctx, tx, scope, "fixture.saved", "v4-rollback", 1, struct{}{})
			})
			if err != nil {
				t.Fatal(err)
			}
			multiConnectorExec(t, old, change)
			queries := []string{
				`SELECT type,name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name`,
				`SELECT * FROM connector_credentials ORDER BY credential_id`,
				`SELECT * FROM credentials ORDER BY id`, `SELECT * FROM grants ORDER BY credential_id,project_id`,
				`SELECT * FROM workers ORDER BY project_id,id`,
				`SELECT * FROM metadata ORDER BY key`, `PRAGMA user_version`,
				`SELECT * FROM events ORDER BY sequence`, `SELECT * FROM receipts`,
			}
			before := make([][][]string, len(queries))
			for i, query := range queries {
				before[i] = receiptRows(t, old.DB(), query)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(t.Context(), dir)
			if s != nil {
				s.Close()
				t.Fatal("failed migration returned a usable store")
			}
			wantCode := "storage_unavailable"
			if change == `ALTER TABLE connector_credentials RENAME COLUMN worker_id TO broken_worker` {
				wantCode = "schema_invalid" // The v4 preflight rejects this layout before any migration write.
			}
			receiptCode(t, err, wantCode)
			u := databaseURL(filepath.Join(dir, "firecontroller.sqlite"))
			u.RawQuery = "mode=ro"
			db, err := sql.Open("sqlite", u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for i, query := range queries {
				if got := receiptRows(t, db, query); !reflect.DeepEqual(got, before[i]) {
					t.Fatalf("failed migration leaked partial changes: %s", query)
				}
			}
			if change == `CREATE TABLE workers_v6(conflict TEXT)` {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				u.RawQuery = "mode=rw"
				writable, err := sql.Open("sqlite", u.String())
				if err != nil {
					t.Fatal(err)
				}
				_, dropErr := writable.Exec(`DROP TABLE workers_v6`)
				if err := writable.Close(); dropErr != nil || err != nil {
					t.Fatalf("remove migration obstacle: drop=%v close=%v", dropErr, err)
				}
				reopened, err := Open(t.Context(), dir)
				if err != nil {
					t.Fatalf("retry after worker rebuild conflict: %v", err)
				}
				defer reopened.Close()
				if got := receiptRows(t, reopened.DB(), `PRAGMA user_version`); !reflect.DeepEqual(got, [][]string{{"6"}}) {
					t.Fatalf("retry did not complete both migrations: %v", got)
				}
				if access := multiConnectorAccess(t, reopened); access.MultiProject || len(access.Bindings) != 1 {
					t.Fatalf("retry changed the original binding: %+v", access)
				}
				scope, err := reopened.Scope(multiConnectorRequest(reopened, "project-00", "worker"), "write")
				if err != nil {
					t.Fatal(err)
				}
				replayed, err := reopened.Mutate(t.Context(), scope, mutation, func(context.Context, *sql.Tx) (any, error) {
					t.Fatal("successful migration lost the original keyed receipt")
					return nil, nil
				})
				if err != nil || !bytes.Equal(replayed, original) {
					t.Fatalf("retained mutation replay: got %s, want %s: %v", replayed, original, err)
				}
			}
		})
	}
}

func TestMultiProjectConnectorV3UpgradesDirectlyToCompositeBindings(t *testing.T) {
	old, dir := multiConnectorFixture(t, 2)
	// Rebuild the predecessor receipts via the original v2 DDL and the
	// shipped timestamp-column DDL rather than inheriting the fresh v6 table.
	multiConnectorExec(t, old, `DROP TABLE receipts`)
	multiConnectorExec(t, old, `CREATE TABLE "receipts"(instance_id TEXT NOT NULL,principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(instance_id,principal_id,project_id,operation,target,key))`)
	multiConnectorExec(t, old, `ALTER TABLE receipts ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`)
	// Write a receipt into the authentic predecessor layout before migrating.
	multiConnectorBind(t, old, 0)
	oldScope, err := old.Scope(multiConnectorRequest(old, "project-00", "worker"), "write")
	if err != nil {
		t.Fatal(err)
	}
	const retainedKey = "v3-retained-receipt"
	retained := Mutation{Operation: "fixture.save", Target: retainedKey, Key: retainedKey}
	saved, err := old.Mutate(t.Context(), oldScope, retained, func(context.Context, *sql.Tx) (any, error) {
		return struct {
			Value string `json:"value"`
		}{Value: "before upgrade"}, nil
	})
	if err != nil {
		t.Fatal("write predecessor receipt", err)
	}
	const originalTimestamp = "2026-10-01T02:03:04Z"
	// Pin the old timestamp so accidental replacement cannot look identical.
	multiConnectorExec(t, old, `UPDATE receipts SET created_at=? WHERE key=?`, originalTimestamp, retainedKey)
	multiConnectorPredecessorWorkers(t, old)
	multiConnectorExec(t, old, `DROP TABLE connector_credentials; PRAGMA user_version=3`)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err := s.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded schema version = %d, want %d: %v", version, schemaVersion, err)
	}
	multiConnectorBind(t, s, 1, 0)
	if access := multiConnectorAccess(t, s); !access.MultiProject || len(access.Bindings) != 2 {
		t.Fatal("pre-v4 schema did not upgrade directly to current")
	}
	scope, err := s.Scope(multiConnectorRequest(s, "project-00", "worker"), "write")
	if err != nil {
		t.Fatal(err)
	}
	if replay, found, err := s.Replay(t.Context(), scope, retained); err != nil || !found || !bytes.Equal(replay, saved) {
		t.Fatalf("migration changed the predecessor receipt: found=%t, response=%s, err=%v", found, replay, err)
	}
	var retainedTimestamp string
	if err := s.DB().QueryRowContext(t.Context(), `SELECT created_at FROM receipts WHERE key=?`, retainedKey).Scan(&retainedTimestamp); err != nil || retainedTimestamp != originalTimestamp {
		t.Fatalf("migration changed the predecessor timestamp: %q, %v", retainedTimestamp, err)
	}
	const key = "v3-upgrade-receipt"
	if _, err := s.Mutate(t.Context(), scope, Mutation{Operation: "fixture.save", Target: key, Key: key}, func(context.Context, *sql.Tx) (any, error) {
		return struct{}{}, nil
	}); err != nil {
		t.Fatal("authentic v3 receipt layout cannot write after upgrade", err)
	}
	var created string
	if err := s.DB().QueryRow("SELECT created_at FROM receipts WHERE key=?", key).Scan(&created); err != nil || created == "" {
		t.Fatal("missing post-upgrade receipt timestamp", err)
	}
}

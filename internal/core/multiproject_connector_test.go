package core

import (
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
	// rebinding the same worker before the overall project cap is reached.
	if _, err := s.DB().Exec(`INSERT OR REPLACE INTO connector_credentials VALUES('connector','project-15','worker')`); err == nil {
		t.Fatal("replacement bypassed the binding guard")
	}
	// Reverse insertion order must not affect deterministic discovery order.
	for i := 14; i >= 0; i-- {
		multiConnectorBind(t, s, i)
	}
	access := multiConnectorAccess(t, s)
	if !access.MultiProject || len(access.Bindings) != 16 {
		t.Fatalf("bounded multi-project access: %+v", access)
	}
	for i, binding := range access.Bindings {
		if !reflect.DeepEqual(binding, ConnectorBinding{ProjectID: multiConnectorProject(i), WorkerID: "worker", Workers: []string{"worker"}, write: true, manage: true}) {
			t.Fatalf("discovery order or permission snapshot changed: %+v", access)
		}
	}
	for _, statement := range []string{
		`UPDATE connector_credentials SET worker_id='other-worker' WHERE project_id='project-00'`,
		`UPDATE connector_credentials SET project_id='project-16' WHERE project_id='project-00'`,
		`INSERT INTO connector_credentials VALUES('connector','project-00','worker')`,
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
		`INSERT INTO connector_credentials VALUES('ordinary','','worker')`,
		`INSERT INTO connector_credentials VALUES('ordinary','project-17','')`,
	} {
		if _, err := s.DB().Exec(statement); err == nil {
			t.Fatalf("binding checks or foreign keys bypassed: %s", statement)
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
		{ProjectID: "project-02", WorkerID: "worker", Workers: []string{"worker"}, write: true, manage: true},
		{ProjectID: "project-03", WorkerID: "worker", Workers: []string{"worker"}},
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
			forged.connector = false // Cached attribution must not grant authority.
			called := false
			err = s.Read(t.Context(), forged, func(context.Context, *sql.Tx) error { called = true; return nil })
			receiptCode(t, err, "forbidden")
			if called {
				t.Fatal("forged scope invoked read callback")
			}
			forged = scope
			forged.ProjectID = "project-03"
			err = s.Read(t.Context(), forged, func(context.Context, *sql.Tx) error { t.Fatal("unbound project invoked read callback"); return nil })
			receiptCode(t, err, "forbidden")
		})
	}
	for i := range 4 {
		worker := "worker"
		if i == 1 {
			worker = "other-worker"
		}
		r := multiConnectorRequest(s, multiConnectorProject(i), worker)
		_, cookie, err := s.CreateBrowserSession(r, "0123456789abcdef0123456789abcdef")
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
	// The other project remains readable. Downgrading it must not affect
	// this already authorized project's legitimate native write.
	multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE credential_id='connector' AND project_id='project-00'`)
	called := false
	_, err = s.Mutate(t.Context(), scope, Mutation{
		Operation: "test.native-connector-write",
		Target:    "project-01",
		Key:       "unaffected-native-write",
		Request:   struct{}{},
	}, func(context.Context, *sql.Tx) (any, error) {
		called = true
		return struct{}{}, nil
	})
	if err != nil || !called {
		t.Fatalf("the unaffected project's native write did not commit: callback=%v, error=%v", called, err)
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
			if !current.MultiProject || len(current.Bindings) == 0 {
				t.Fatal("remaining project lost its multi-project identity")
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
	_, _, err = s.Replay(t.Context(), scopes[0], mutation)
	receiptCode(t, err, "forbidden")
	_, err = s.Mutate(t.Context(), scopes[0], mutation, func(context.Context, *sql.Tx) (any, error) {
		t.Fatal("downgraded replay invoked mutation")
		return nil, nil
	})
	receiptCode(t, err, "forbidden")
	replayed, found, err := s.Replay(t.Context(), scopes[1], mutation)
	if err != nil || !found {
		t.Fatal("another project's downgrade invalidated management replay", err)
	}
	checkReceiptProject(replayed, "project-01")
	multiConnectorExec(t, s, `INSERT INTO worker_retirements VALUES('project-01','worker','2026-11-01T00:00:00Z','synthetic-actor')`)
	checkRetained("project-01", "worker", "forbidden")
	err = s.Read(t.Context(), scopes[1], func(context.Context, *sql.Tx) error { t.Fatal("retired manager invoked callback"); return nil })
	receiptCode(t, err, "unauthorized")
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
	for _, scheme := range []string{"Bearer", "bearer", "bEaReR"} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", scheme+" "+multiConnectorToken)
		access, token, err := s.AuthenticateConnector(r)
		if err != nil || token != multiConnectorToken || len(access.Bindings) != 1 || access.Bindings[0].ProjectID != "project-00" {
			t.Fatalf("%s did not retain ordinary connector authentication: %v", scheme, err)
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

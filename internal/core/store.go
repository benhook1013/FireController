package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Version five fences older binaries that assume one connector project binding.
const schemaVersion = 6

// OpenOption configures a store before it opens or creates any files.
type OpenOption func(*storeOptions) error

type storeOptions struct {
	schemaMigrationTimeout time.Duration
}

// WithSchemaMigrationTimeout sets the budget for each exclusive startup domain
// migration, including its backfill. It does not change live write deadlines.
func WithSchemaMigrationTimeout(timeout time.Duration) OpenOption {
	return func(options *storeOptions) error {
		if err := ValidateSchemaMigrationTimeout(timeout); err != nil {
			return err
		}
		options.schemaMigrationTimeout = timeout
		return nil
	}
}

type Store struct {
	db                *sql.DB
	writer            *sql.DB
	admission         chan struct{}
	instanceID        string
	signingKey        []byte
	eventMu           sync.Mutex
	eventGroups       map[messageTopic]map[*messageWaiter]struct{}
	eventCount        int
	principalWaiters  map[string]int
	workerContact     workerContactState
	readerPool        readerPoolReport
	assignmentProofs  assignmentExpiryProofCache
	inboxSuffixProofs inboxSuffixExpiryProofCache

	schemaMigrationTimeout time.Duration
}

func (s *Store) InstanceID() string { return s.instanceID }
func (s *Store) DB() *sql.DB        { return s.db }
func (s *Store) Close() error {
	s.closeWorkerContact()
	return errors.Join(s.db.Close(), s.writer.Close())
}

func Open(ctx context.Context, dataDir string, options ...OpenOption) (*Store, error) {
	configuration := storeOptions{schemaMigrationTimeout: DefaultSchemaMigrationTimeout}
	for _, option := range options {
		if option == nil {
			return nil, Fail("configuration_invalid", "A store open option is invalid.", 500)
		}
		if err := option(&configuration); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(dataDir) == "" {
		return nil, Fail("configuration_invalid", "A private data directory is required.", 500)
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, Fail("storage_unavailable", "The private data directory could not be created.", 500)
	}
	info, err := os.Lstat(dataDir)
	if err != nil || !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, Fail("configuration_invalid", "Use a private directory with access restricted to its owner.", 500)
	}
	path := filepath.Join(dataDir, "firecontroller.sqlite")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		err = f.Close()
	} else if errors.Is(err, os.ErrExist) {
		info, err = os.Lstat(path)
		if err == nil && (!info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0)) {
			err = errors.New("unsafe database file")
		}
	}
	if err != nil {
		return nil, Fail("storage_unavailable", "The private database file is unavailable or unsafe.", 500)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, Fail("storage_unavailable", "The database location is invalid.", 500)
	}
	u := databaseURL(absolute)
	q := url.Values{"_pragma": {"foreign_keys(1)", "synchronous(FULL)", "busy_timeout(0)"}, "_txlock": {"immediate"}}
	u.RawQuery = q.Encode()
	writer, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, Fail("storage_unavailable", "The database could not be opened.", 500)
	}
	writer.SetMaxOpenConns(1)
	s := &Store{writer: writer, admission: make(chan struct{}, 1), workerContact: newWorkerContactState(time.Now()), schemaMigrationTimeout: configuration.schemaMigrationTimeout}
	if err = s.initialize(ctx, dataDir); err != nil {
		_ = writer.Close()
		return nil, err
	}
	q.Del("_txlock")
	u.RawQuery = q.Encode()
	s.db, err = sql.Open("sqlite", u.String())
	if err != nil {
		_ = writer.Close()
		return nil, Fail("storage_unavailable", "The database could not be opened.", 500)
	}
	s.db.SetMaxOpenConns(ReaderPoolSize)
	// Keep warm connections: the default of two idle would reopen the rest.
	s.db.SetMaxIdleConns(ReaderPoolSize)
	if err = s.db.PingContext(ctx); err != nil {
		_ = s.Close()
		return nil, storageError(err)
	}
	s.readerPool.observe(s.db, time.Now)
	if err = s.ensureProjectHandles(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err = s.ensureProjectManagement(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err = s.ensureWorkerRetirements(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err = s.ensureWorkerDisplayOrder(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err = s.ensureEventAssignmentIndex(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err = s.ensureEventMessageSendIndex(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err = s.ensureEventReviewObservedIndex(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// A Windows drive path needs a leading slash in a file URI. Without it,
// net/url serializes C:/... as the authority in file://C:/..., which SQLite
// rejects. Keep filename punctuation escaped as path data on every platform.
func databaseURL(absolute string) url.URL {
	path := filepath.ToSlash(absolute)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return url.URL{Scheme: "file", Path: path}
}

func (s *Store) initialize(ctx context.Context, dir string) (resultErr error) {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return storageError(err)
	}
	defer conn.Close()
	var openedVersion int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&openedVersion); err != nil {
		return storageError(err)
	}
	rebuildWorkers := openedVersion > 0 && openedVersion < 6
	if rebuildWorkers {
		// SQLite's table-rebuild procedure keeps the original parent name
		// for referencing foreign keys. Disable enforcement on this startup
		// connection before the transaction and check every FK before commit.
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
			return storageError(err)
		}
		defer func() {
			pragmaCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := conn.ExecContext(pragmaCtx, "PRAGMA foreign_keys=ON"); err != nil && resultErr == nil {
				resultErr = storageError(err)
			}
		}()
	}
	if _, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		return storageError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	var version int
	if err = conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return storageError(err)
	}
	if version < 0 {
		return Fail("schema_unsupported", "The database schema has an invalid version.", 500)
	}
	if version > schemaVersion {
		return Fail("schema_unsupported", "The database schema is newer than this service; use a compatible binary.", 500)
	}
	if openedVersion != version {
		return Fail("schema_unsupported", "The database schema changed while the service was opening it.", 500)
	}
	if version > 0 {
		// Refuse incompatible retained administration layouts before committing
		// any base upgrade. Observe the version and physical layout together
		// under the same exclusive transaction as the migration.
		if err = checkAdministrationVersions(ctx, conn, version); err != nil {
			return err
		}
		handleVersion, err := readDomainSchemaVersion(ctx, conn, "schema:project_handles", len(projectHandleSchema))
		if err != nil {
			return err
		}
		if version < schemaVersion {
			if err = validateProjectHandleLayout(ctx, conn, handleVersion); err != nil {
				return err
			}
		}
		if version == schemaVersion || handleVersion > 0 {
			if err = validateRetainedPublicationNamespace(ctx, conn); err != nil {
				return err
			}
		}
	}
	if version == 0 {
		// A fresh schema must not adopt an unrelated unversioned database.
		var tables int
		if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil {
			return storageError(err)
		}
		if tables != 0 {
			return Fail("schema_unsupported", "The unversioned database is not a fresh FireController database.", 500)
		}
		// Bootstrap only initializes a new database. An existing credential is
		// never rotated or replaced from the token file during startup.
		token, err := bootstrapToken(dir)
		if err != nil {
			return err
		}
		key := make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return Fail("bootstrap_failed", "Secure randomness is unavailable.", 500)
		}
		for _, statement := range schema {
			if _, err = conn.ExecContext(ctx, statement); err != nil {
				return storageError(err)
			}
		}
		if _, err = conn.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('instance_id',?),('signing_key',?)", NewID("instance"), hex.EncodeToString(key)); err != nil {
			return storageError(err)
		}
		if _, err = conn.ExecContext(ctx, "INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES(?,?,?,1,0)", NewID("credential"), NewID("principal"), tokenHash(token)); err != nil {
			return storageError(err)
		}
	}
	var key string
	if err = conn.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='instance_id'").Scan(&s.instanceID); err != nil {
		return Fail("schema_invalid", "Required instance metadata is unavailable.", 500)
	}
	if err = conn.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='signing_key'").Scan(&key); err != nil {
		return Fail("schema_invalid", "Required signing metadata is unavailable.", 500)
	}
	s.signingKey, err = hex.DecodeString(key)
	if err != nil || len(s.signingKey) != 32 || s.instanceID == "" {
		return Fail("schema_invalid", "Required instance metadata is invalid.", 500)
	}
	if version == 1 {
		if err = migrateReceiptOrigins(ctx, conn, s.instanceID); err != nil {
			return err
		}
	}
	if version == 1 || version == 2 {
		if err = migrateReceiptTimestamps(ctx, conn, time.Now()); err != nil {
			return err
		}
	}
	if err = ValidateRetainedReceiptSchema(ctx, conn, schemaVersion); err != nil {
		return err
	}
	if version < 4 {
		for _, statement := range ConnectorCredentialSchemaSQL() {
			if _, err = conn.ExecContext(ctx, statement); err != nil {
				return storageError(err)
			}
		}
	} else if version == 4 {
		if err = migrateConnectorCredentials(ctx, conn); err != nil {
			return err
		}
	}
	if rebuildWorkers {
		if err = migrateWorkerNames(ctx, conn); err != nil {
			return err
		}
	}
	if err = validateConnectorCredentialSchema(ctx, conn, schemaVersion); err != nil {
		return err
	}
	if err = ValidateWorkerSchemaV6(ctx, conn); err != nil {
		return err
	}
	if version < schemaVersion {
		if _, err = conn.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(schemaVersion)); err != nil {
			return storageError(err)
		}
	}
	if err = commitBaseSchema(ctx, conn); err != nil {
		return err
	}
	committed = true
	return enableDurableWALAfterBaseCommit(ctx, conn)
}

func enableDurableWALAfterBaseCommit(ctx context.Context, conn *sql.Conn) error {
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return interruptedAfterBaseSchemaCommit(err)
	}
	var journal string
	err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return interruptedAfterBaseSchemaCommit(err)
	}
	if err != nil || journal != "wal" {
		return Fail("storage_unavailable", "The database cannot enable durable WAL storage.", 500)
	}
	return nil
}

func interruptedAfterBaseSchemaCommit(err error) error {
	return &classifiedStorageOverload{
		Fail("overloaded", "The base database schema was committed, but startup was interrupted before durable WAL storage was confirmed. Retry startup.", 503),
		classifyStorageOverload(err),
	}
}

// schemaCommitRefusal preserves the authoritative budget result. A native
// SQLite hook veto rolls back the transaction as part of rejecting COMMIT;
// a refusal before SQLite starts leaves the exclusive transaction open.
type schemaCommitRefusal struct {
	error
	cause      error
	rolledBack bool
}

func (e *schemaCommitRefusal) Unwrap() error { return e.error }

// Commit with the caller's absolute budget checked at SQLite's commit
// decision. Once allowed, never turn a successful commit into a late
// cancellation, even if the driver returns after the budget expires.
func commitBaseSchema(ctx context.Context, conn *sql.Conn) error {
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return &schemaCommitRefusal{error: storageError(err), cause: err}
	}
	guard := mutationCommitGuard{ctx: ctx}
	if err := setMutationCommitHook(conn, guard.authorize); err != nil {
		return NormalizeStorageError(err)
	}
	defer setMutationCommitHook(conn, nil)
	if _, err := conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		if guard.veto != nil {
			return &schemaCommitRefusal{error: storageError(guard.veto), cause: guard.veto, rolledBack: true}
		}
		return storageError(err)
	}
	return nil
}

// migrateConnectorCredentials shares initialize's exclusive transaction. Copy
// historical bindings, including revoked credentials, before installing the
// insert guard that rejects new bindings for revoked credentials.
func migrateConnectorCredentials(ctx context.Context, conn *sql.Conn) error {
	if err := validateConnectorCredentialSchema(ctx, conn, 4); err != nil {
		return err
	}
	objects := ConnectorCredentialSchemaSQL()
	statements := []string{
		"DROP TRIGGER connector_binding_update",
		"DROP TRIGGER connector_binding_delete",
		"DROP TRIGGER connector_binding_insert",
		"ALTER TABLE connector_credentials RENAME TO connector_credentials_v4",
		objects[0],
		"INSERT INTO connector_credentials(credential_id,project_id,worker_id) SELECT credential_id,project_id,worker_id FROM connector_credentials_v4",
		"DROP TABLE connector_credentials_v4",
	}
	statements = append(statements, objects[1:]...)
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return storageError(err)
		}
	}
	return nil
}

// migrateReceiptOrigins runs inside initialize's exclusive transaction. Inactive
// restores retain predecessor receipt origins; this never activates a restore.
func migrateReceiptOrigins(ctx context.Context, conn *sql.Conn, instance string) error {
	origin := instance
	rows, err := conn.QueryContext(ctx, "SELECT key,value FROM metadata WHERE key GLOB 'restore:*' LIMIT 7")
	if err != nil {
		return storageError(err)
	}
	metadata := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err = rows.Scan(&key, &value); err != nil {
			rows.Close()
			return storageError(err)
		}
		metadata[key] = value
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return storageError(err)
	}
	if len(metadata) != 0 {
		start, startErr := time.Parse(time.RFC3339Nano, metadata["restore:snapshot_started_at"])
		finish, finishErr := time.Parse(time.RFC3339Nano, metadata["restore:snapshot_finished_at"])
		sequence, sequenceErr := strconv.ParseInt(metadata["restore:event_sequence"], 10, 64)
		origin = metadata["restore:source_instance_id"]
		// Six required fields also exclude any unknown restore metadata. Current
		// supported restore output has exactly this inactive provenance shape.
		if len(metadata) != 6 || metadata["restore:state"] != "inactive" || !receiptOriginID(origin, "instance_") || origin == instance || !receiptOriginID(metadata["restore:bundle_id"], "backup_") ||
			startErr != nil || finishErr != nil || start.IsZero() || finish.IsZero() || finish.Before(start) || metadata["restore:snapshot_started_at"] != start.UTC().Format(time.RFC3339Nano) || metadata["restore:snapshot_finished_at"] != finish.UTC().Format(time.RFC3339Nano) ||
			sequenceErr != nil || sequence < 0 || strconv.FormatInt(sequence, 10) != metadata["restore:event_sequence"] {
			return Fail("schema_invalid", "Restored receipt origin metadata is unavailable or invalid.", 500)
		}
	}
	if _, err = conn.ExecContext(ctx, "CREATE TABLE receipts_v2"+receiptV2Columns); err != nil {
		return storageError(err)
	}
	if _, err = conn.ExecContext(ctx, `INSERT INTO receipts_v2(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json) SELECT ?,principal_id,project_id,operation,target,key,fingerprint,response_json FROM receipts`, origin); err != nil {
		return storageError(err)
	}
	for _, statement := range []string{"DROP TABLE receipts", "ALTER TABLE receipts_v2 RENAME TO receipts", "PRAGMA user_version=2"} {
		if _, err = conn.ExecContext(ctx, statement); err != nil {
			return storageError(err)
		}
	}
	return nil
}

// migrateReceiptTimestamps shares initialize's exclusive transaction with the
// origin migration. Existing receipts all receive the same migration timestamp.
func migrateReceiptTimestamps(ctx context.Context, conn *sql.Conn, migratedAt time.Time) error {
	// The backfill writes every retained v2 row. Refuse unsupported schema
	// objects before any backfill statement can invoke a retained trigger.
	if err := ValidateRetainedReceiptSchema(ctx, conn, 2); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE receipts ADD COLUMN "+receiptTimestampDefinition); err != nil {
		return storageError(err)
	}
	if _, err := conn.ExecContext(ctx, "UPDATE receipts SET created_at=?", ReceiptTimestamp(migratedAt)); err != nil {
		return storageError(err)
	}
	return nil
}

func receiptOriginID(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+32 {
		return false
	}
	for _, r := range value[len(prefix):] {
		if r < '0' || r > '9' {
			if r < 'a' || r > 'f' {
				return false
			}
		}
	}
	return true
}

func bootstrapToken(dir string) (string, error) {
	path := filepath.Join(dir, "bootstrap-admin.token")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		info, e := os.Lstat(path)
		if e != nil || !info.Mode().IsRegular() || info.Size() > 256 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			return "", Fail("bootstrap_failed", "The existing bootstrap credential file is unsafe.", 500)
		}
		data, e := os.ReadFile(path)
		token := strings.TrimSpace(string(data))
		// HTTP rejects controls other than HTAB in header values, and
		// validBearerToken already excludes tabs and framing whitespace.
		if e != nil || len(token) < 32 || !validBearerToken(token) || strings.IndexFunc(token, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return "", Fail("bootstrap_failed", "The existing bootstrap credential file is invalid.", 500)
		}
		return token, nil
	}
	if err != nil {
		return "", Fail("bootstrap_failed", "The bootstrap credential file could not be created.", 500)
	}
	defer f.Close()
	token := NewID("fc_admin")
	if _, err = f.WriteString(token + "\n"); err != nil {
		return "", Fail("bootstrap_failed", "The bootstrap credential could not be saved.", 500)
	}
	if err = f.Sync(); err != nil {
		return "", Fail("bootstrap_failed", "The bootstrap credential could not be saved durably.", 500)
	}
	return token, nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NormalizeStorageError classifies an operational storage failure without
// replacing an already classified domain error or exposing driver diagnostics.
func NormalizeStorageError(err error) error {
	if err == nil {
		return nil
	}
	var failure *Error
	if errors.As(err, &failure) {
		return err
	}
	return storageError(err)
}

func storageError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &classifiedStorageOverload{Fail("overloaded", "The operation deadline or cancellation prevented completion.", 503), classifyStorageOverload(err)}
	}
	// Driver codes are inspected without returning SQL or private values.
	var coded interface{ Code() int }
	if errors.As(err, &coded) && (coded.Code()&255 == 5 || coded.Code()&255 == 6) {
		return &classifiedStorageOverload{Fail("overloaded", "Storage is busy; retry the same mutation key later.", 503), "sqlite_busy"}
	}
	return Fail("storage_unavailable", "The storage operation could not be completed.", 500)
}

const writeTimeout = 2 * time.Second

var schema = []string{
	`CREATE TABLE metadata(key TEXT PRIMARY KEY,value TEXT NOT NULL)`,
	`CREATE TABLE projects(id TEXT PRIMARY KEY,name TEXT NOT NULL,github_repository_id INTEGER NOT NULL UNIQUE CHECK(github_repository_id>0),repository TEXT NOT NULL)`,
	workersV6Table,
	workersV6NameIndex,
	`CREATE TABLE credentials(id TEXT PRIMARY KEY,principal_id TEXT NOT NULL UNIQUE,token_sha256 TEXT NOT NULL UNIQUE,is_admin INTEGER NOT NULL CHECK(is_admin IN(0,1)),revoked INTEGER NOT NULL CHECK(revoked IN(0,1)))`,
	projectLegacyGrantsTable,
	receiptCurrentTable,
	`CREATE TABLE events(sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),event_type TEXT NOT NULL,resource_id TEXT NOT NULL,revision INTEGER NOT NULL,actor_id TEXT NOT NULL,payload_json TEXT NOT NULL,created_at TEXT NOT NULL)`,
	`CREATE INDEX events_project_sequence ON events(project_id,sequence)`,
}

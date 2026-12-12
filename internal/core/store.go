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
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion is the SQLite user_version of the baseline schema.
const SchemaVersion = 7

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
	db               *sql.DB
	writer           *sql.DB
	admission        chan struct{}
	instanceID       string
	signingKey       []byte
	eventMu          sync.Mutex
	eventGroups      map[messageTopic]map[*messageWaiter]struct{}
	eventCount       int
	principalWaiters map[string]int
	workerContact    workerContactState
	readerPool       readerPoolReport
	dataDir          string
	hostWakeStream   atomic.Pointer[HostWakeStreamFunc]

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
	s.readerPool.observe(s.db, time.Now())
	for _, domain := range []string{"project_handles", "project_management", "worker_retirements", "project_archives", "credential_labels", "project_watched_branches"} {
		if err = s.EnsureSchema(ctx, domain); err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	s.dataDir = filepath.Dir(absolute)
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

func (s *Store) initialize(ctx context.Context, dir string) error {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return storageError(err)
	}
	defer conn.Close()
	// Incremental auto-vacuum must be chosen before the first table exists,
	// outside a transaction. Leave an existing database file untouched.
	var tables int
	if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil {
		return storageError(err)
	}
	if tables == 0 {
		if _, err = conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return storageError(err)
		}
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
	switch {
	case version == 0:
		if err = createDatabase(ctx, conn, dir); err != nil {
			return err
		}
	case version > SchemaVersion:
		return Fail("schema_unsupported", "The database schema is newer than this service; use a compatible binary.", 500)
	case version != SchemaVersion:
		return Fail("schema_unsupported", "The database schema is older than this service supports.", 500)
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
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return storageError(err)
	}
	committed = true
	var journal string
	if err = conn.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil || journal != "wal" {
		return Fail("storage_unavailable", "The database cannot enable durable WAL storage.", 500)
	}
	return nil
}

// createDatabase installs the whole baseline schema, its domain versions and
// the first admin credential in initialize's exclusive transaction.
func createDatabase(ctx context.Context, conn *sql.Conn, dir string) error {
	// A fresh schema must not adopt an unrelated unversioned database.
	var tables int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil {
		return storageError(err)
	}
	if tables != 0 {
		return Fail("schema_unsupported", "The unversioned database is not a fresh FireController database.", 500)
	}
	token, err := bootstrapToken(dir)
	if err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return Fail("bootstrap_failed", "Secure randomness is unavailable.", 500)
	}
	for _, statement := range baselineSchema {
		if _, err = conn.ExecContext(ctx, statement); err != nil {
			return storageError(err)
		}
	}
	for domain, version := range baselineDomainVersions {
		if _, err = conn.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES(?,?)", "schema:"+domain, strconv.Itoa(version)); err != nil {
			return storageError(err)
		}
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('instance_id',?),('signing_key',?)", NewID("instance"), hex.EncodeToString(key)); err != nil {
		return storageError(err)
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES(?,?,?,1,0)", NewID("credential"), NewID("principal"), tokenHash(token)); err != nil {
		return storageError(err)
	}
	if _, err = conn.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(SchemaVersion)); err != nil {
		return storageError(err)
	}
	return nil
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
		if e != nil || len(token) < 32 {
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

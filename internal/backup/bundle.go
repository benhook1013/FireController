package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unsafe"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// SQLite's default VFS bounds full database names independently of the host
// filesystem. Read the compiled VFS so Unix and Windows retain their actual
// limits; SQLite's pager also reserves the eight bytes in "-journal".
func backupSQLitePathLimit() int {
	tls := libc.NewTLS()
	defer tls.Close()
	vfs := sqlite3.Xsqlite3_vfs_find(tls, 0)
	if vfs == 0 {
		return 0
	}
	field := vfs + unsafe.Offsetof(sqlite3.Tsqlite3_vfs{}.FmxPathname)
	maximum := int32(binary.NativeEndian.Uint32(libc.GoBytes(field, 4)))
	return int(maximum) - len("-journal")
}

// All backup IDs have this fixed width. Budget the longer hidden staging name
// before creating directories, including resolved higher directory aliases.
func validateBundleDestination(destination string) error {
	limit := backupSQLitePathLimit()
	resolved, err := resolveBackupPath(destination)
	if err != nil || limit <= 0 {
		return invalid()
	}
	const id = "backup_00000000000000000000000000000000"
	for _, root := range []string{destination, resolved} {
		if len(filepath.Join(root, "."+id+".pending", "firecontroller.sqlite")) > limit {
			return core.Fail("configuration_invalid", "The backup destination leaves insufficient SQLite pathname space for its staged database and journal.", 400)
		}
	}
	return nil
}

// privateDirectory requires a real private selected directory and real newly
// created directories. Existing higher ancestors may resolve through directory
// symlinks (including platform paths such as /var). No hostile same-user
// filesystem-race protection is claimed.
func privateDirectory(path string, create bool) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return invalid()
	}
	var chain []string
	for p := absolute; ; p = filepath.Dir(p) {
		chain = append(chain, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		p := chain[i]
		info, err := os.Lstat(p)
		created := false
		if errors.Is(err, os.ErrNotExist) && create {
			err = os.Mkdir(p, 0700)
			if err != nil {
				return unavailable()
			}
			if err := syncDirectory(filepath.Dir(p)); err != nil {
				return err
			}
			created = true
			info, err = os.Lstat(p)
		}
		if err == nil && i > 0 && !created {
			info, err = os.Stat(p)
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return invalid()
		}
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return invalid()
	}
	return nil
}
func privateFile(path string) (os.FileInfo, error) {
	if err := privateDirectory(filepath.Dir(path), false); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, invalid()
	}
	return info, nil
}
func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return unavailable()
	}
	defer f.Close()
	if err = f.Sync(); err != nil && runtime.GOOS != "windows" {
		return unavailable()
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := checkContext(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
func hashPrivate(ctx context.Context, path string, limit int64) (Artifact, error) {
	return hashPrivateBuffer(ctx, path, limit, make([]byte, 64<<10))
}

// A buffer belongs to one sequential inspection; it is never shared by workers.
func hashPrivateBuffer(ctx context.Context, path string, limit int64, buffer []byte) (Artifact, error) {
	if checkContext(ctx) != nil || limit < 1 {
		return Artifact{}, unavailable()
	}
	before, err := privateFile(path)
	if err != nil || before.Size() < 0 || before.Size() > limit {
		return Artifact{}, invalid()
	}
	f, err := os.Open(path)
	if err != nil {
		return Artifact{}, unavailable()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return Artifact{}, invalid()
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, contextReader{ctx, io.LimitReader(f, before.Size())}, buffer)
	if err != nil {
		return Artifact{}, unavailable()
	}
	after, err := privateFile(path)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || n != before.Size() || checkContext(ctx) != nil {
		return Artifact{}, invalid()
	}
	return Artifact{Path: filepath.Base(path), SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: n}, nil
}

// copyPrivate creates a new 0600 file, never replacing a destination. Path in
// the result is its basename; inventory callers set the manifest-relative path.
func copyPrivate(ctx context.Context, source, destination string, limit int64) (Artifact, error) {
	if checkContext(ctx) != nil {
		return Artifact{}, unavailable()
	}
	if limit < 1 {
		return Artifact{}, invalid()
	}
	before, err := privateFile(source)
	if err != nil || before.Size() < 0 || before.Size() > limit {
		return Artifact{}, invalid()
	}
	if privateDirectory(filepath.Dir(destination), false) != nil {
		return Artifact{}, invalid()
	}
	in, err := os.Open(source)
	if err != nil {
		return Artifact{}, unavailable()
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return Artifact{}, invalid()
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return Artifact{}, exists()
	}
	if err != nil {
		return Artifact{}, unavailable()
	}
	complete := false
	defer func() {
		out.Close()
		if !complete {
			os.Remove(destination)
		}
	}()
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(out, h), contextReader{ctx, io.LimitReader(in, before.Size())}, make([]byte, 64<<10))
	if err != nil || n != before.Size() {
		return Artifact{}, unavailable()
	}
	after, err := privateFile(source)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || checkContext(ctx) != nil {
		return Artifact{}, invalid()
	}
	if out.Sync() != nil || out.Close() != nil {
		return Artifact{}, unavailable()
	}
	complete = true
	return Artifact{Path: filepath.Base(destination), SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: n}, nil
}
func writePrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return exists()
	}
	if err != nil {
		return unavailable()
	}
	_, werr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if werr != nil || syncErr != nil || closeErr != nil {
		return unavailable()
	}
	return nil
}
func openDatabase(ctx context.Context, path string, immutable bool) (*sql.DB, error) {
	if checkContext(ctx) != nil {
		return nil, unavailable()
	}
	info, err := privateFile(path)
	if err != nil || info.Size() <= 0 {
		return nil, invalid()
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, invalid()
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	q := url.Values{"mode": {"ro"}, "_pragma": {"foreign_keys(1)", "busy_timeout(0)"}}
	if immutable {
		q.Set("immutable", "1")
	}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, unavailable()
	}
	db.SetMaxOpenConns(1)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, invalid()
	}
	return db, nil
}
func openSnapshot(ctx context.Context, path string) (*sql.DB, error) {
	return openDatabase(ctx, path, true)
}
func canonicalManifest(m Manifest) ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil || len(b)+1 > maxManifestBytes {
		return nil, invalid()
	}
	return append(b, '\n'), nil
}
func validManifest(m Manifest) bool {
	start, ok := canonicalTime(m.SnapshotStartedAt)
	end, eok := canonicalTime(m.SnapshotFinishedAt)
	if m.Version != 1 || !backupID.MatchString(m.ID) || !instanceID.MatchString(m.SourceInstanceID) || !ok || !eok || end.Before(start) || m.EventSequence < 0 || m.Database.Path != "firecontroller.sqlite" || !digest.MatchString(m.Database.SHA256) || m.Database.Bytes <= 0 || m.Artifacts == nil || len(m.Artifacts) > maxArtifacts {
		return false
	}
	previous := ""
	var total int64
	for _, a := range m.Artifacts {
		_, limit, ok := artifactPath(a.Path)
		if !ok || a.Path <= previous || !digest.MatchString(a.SHA256) || a.Bytes < 0 || a.Bytes > limit || total > math.MaxInt64-a.Bytes {
			return false
		}
		if strings.HasPrefix(a.Path, "hosted-review-captures/") && !strings.HasSuffix(a.Path, "-"+a.SHA256+".json") {
			return false
		}
		previous = a.Path
		total += a.Bytes
	}
	return true
}
func readBounded(ctx context.Context, path string, limit int64) ([]byte, error) {
	info, err := privateFile(path)
	if err != nil || info.Size() < 0 || info.Size() > limit {
		return nil, invalid()
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, unavailable()
	}
	defer f.Close()
	data, err := io.ReadAll(contextReader{ctx, io.LimitReader(f, limit+1)})
	if err != nil {
		return nil, unavailable()
	}
	after, err := privateFile(path)
	if err != nil || !os.SameFile(info, after) || int64(len(data)) != info.Size() || int64(len(data)) > limit {
		return nil, invalid()
	}
	return data, nil
}

// inspectManifest verifies both the exact bundle bytes and their current
// supported database/domain semantics for operator inspection and restore.
func inspectManifest(ctx context.Context, bundleDir string) (Manifest, error) {
	m, err := inspectBundleIntegrity(ctx, bundleDir)
	if err != nil {
		return m, err
	}
	absolute, _ := filepath.Abs(bundleDir)
	if err = validateSnapshot(ctx, absolute, m); err != nil {
		return m, err
	}
	return m, nil
}

// inspectBundleIntegrity verifies completed immutable bytes, not database
// semantics. Managed retention additionally requires the manifest hash recorded
// only after full validation at creation. The checksum remains the commit marker.
func inspectBundleIntegrity(ctx context.Context, bundleDir string) (Manifest, error) {
	var m Manifest
	if checkContext(ctx) != nil {
		return m, unavailable()
	}
	absolute, err := filepath.Abs(bundleDir)
	if strings.TrimSpace(bundleDir) == "" || err != nil || !backupID.MatchString(filepath.Base(absolute)) || privateDirectory(absolute, false) != nil {
		return m, invalid()
	}
	sidecar, err := readBounded(ctx, filepath.Join(absolute, "manifest.sha256"), 65)
	if err != nil {
		return m, err
	}
	if len(sidecar) != 65 || sidecar[64] != '\n' || !digest.Match(sidecar[:64]) {
		return m, invalid()
	}
	body, err := readBounded(ctx, filepath.Join(absolute, "manifest.json"), maxManifestBytes)
	if err != nil {
		return m, err
	}
	hash := sha256.Sum256(body)
	if hex.EncodeToString(hash[:]) != string(sidecar[:64]) || strictjson.Decode(body, &m) != nil || !validManifest(m) || m.ID != filepath.Base(absolute) {
		return m, invalid()
	}
	canonical, err := canonicalManifest(m)
	if err != nil || !bytes.Equal(canonical, body) {
		return m, invalid()
	}
	expected := map[string]bool{"manifest.json": true, "manifest.sha256": true, "firecontroller.sqlite": true}
	for _, a := range m.Artifacts {
		expected[a.Path] = true
	}
	if err = checkBundleFiles(ctx, absolute, expected); err != nil {
		return m, err
	}
	buffer := make([]byte, 64<<10)
	db, err := hashPrivateBuffer(ctx, filepath.Join(absolute, m.Database.Path), maxDatabaseBytes, buffer)
	if err != nil || db.SHA256 != m.Database.SHA256 || db.Bytes != m.Database.Bytes {
		return m, invalid()
	}
	for _, a := range m.Artifacts {
		_, limit, _ := artifactPath(a.Path)
		actual, err := hashPrivateBuffer(ctx, filepath.Join(absolute, filepath.FromSlash(a.Path)), limit, buffer)
		if err != nil || actual.SHA256 != a.SHA256 || actual.Bytes != a.Bytes {
			return m, invalid()
		}
	}
	return m, nil
}
func Inspect(ctx context.Context, bundleDir string) (Summary, error) {
	m, err := inspectManifest(ctx, bundleDir)
	if err != nil {
		return Summary{}, err
	}
	absolute, _ := filepath.Abs(bundleDir)
	return summary(m, absolute, "verified")
}
func within(path, parent string) bool {
	// These callers use containment only to refuse overlapping source/output
	// paths. Resolve stable aliases before comparison; unresolved paths fail
	// closed without creating any missing component.
	path, err := resolveBackupPath(path)
	if err != nil {
		return true
	}
	parent, err = resolveBackupPath(parent)
	if err != nil {
		return true
	}
	if !strings.EqualFold(filepath.VolumeName(path), filepath.VolumeName(parent)) {
		return false
	}
	relative, err := filepath.Rel(parent, path)
	return err != nil || relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func resolveBackupPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var missing []string
	for {
		_, err := os.Lstat(absolute)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(absolute)
			if err != nil {
				return "", err
			}
			if len(missing) > 0 {
				info, err := os.Stat(resolved)
				if err != nil || !info.IsDir() {
					return "", invalid()
				}
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(absolute) == absolute {
			return "", err
		}
		missing = append(missing, filepath.Base(absolute))
		absolute = filepath.Dir(absolute)
	}
}

// Create snapshots the supplied Store and inventories recognized immutable raw
// capture files. An exclusive hidden sibling reservation is validated and
// sealed before its directory is atomically published under the final name.
func Create(ctx context.Context, store *core.Store, dataDir, destinationRoot string) (Summary, error) {
	if checkContext(ctx) != nil || store == nil {
		return Summary{}, unavailable()
	}
	return create(ctx, store.DB(), store.InstanceID(), dataDir, destinationRoot)
}

// createdBundle keeps the creator's verified evidence and original reservation
// identity private; it does not establish managed ledger ownership.
type createdBundle struct {
	Summary
	manifest Manifest
	hash     string
	owned    os.FileInfo
}

type managedDestinationWitnessKey struct{}

func createManaged(ctx context.Context, store *core.Store, dataDir, destinationRoot string) (createdBundle, error) {
	if checkContext(ctx) != nil || store == nil {
		return createdBundle{}, unavailable()
	}
	return createBundleWithClock(ctx, store.DB(), store.InstanceID(), dataDir, destinationRoot, time.Now, time.Since)
}

// CreateFromDirectory opens an existing installation read-only, without Store
// initialization, migration or writer admission. SQLite reads the committed WAL
// prefix while a concurrent writer may retain an uncommitted transaction.
func CreateFromDirectory(ctx context.Context, dataDir, destinationRoot string) (Summary, error) {
	if err := ValidateSource(ctx, dataDir); err != nil {
		return Summary{}, err
	}
	db, err := openDatabase(ctx, filepath.Join(dataDir, "firecontroller.sqlite"), false)
	if err != nil {
		return Summary{}, err
	}
	defer db.Close()
	var identity string
	if db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='instance_id'`).Scan(&identity) != nil || !instanceID.MatchString(identity) {
		return Summary{}, invalid()
	}
	return create(ctx, db, identity, dataDir, destinationRoot)
}

func create(ctx context.Context, sourceDB *sql.DB, identity, dataDir, destinationRoot string) (Summary, error) {
	return createWithClock(ctx, sourceDB, identity, dataDir, destinationRoot, time.Now, time.Since)
}

func createWithClock(ctx context.Context, sourceDB *sql.DB, identity, dataDir, destinationRoot string, now func() time.Time, since func(time.Time) time.Duration) (out Summary, err error) {
	created, err := createBundleWithClock(ctx, sourceDB, identity, dataDir, destinationRoot, now, since)
	return created.Summary, err
}

func createBundleWithClock(ctx context.Context, sourceDB *sql.DB, identity, dataDir, destinationRoot string, now func() time.Time, since func(time.Time) time.Duration) (out createdBundle, err error) {
	diagnostics := beginCreateDiagnostics(ctx, "preflight")
	defer func() { diagnostics.finish(err) }()
	if checkContext(ctx) != nil || sourceDB == nil {
		return out, unavailable()
	}
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(destinationRoot) == "" {
		return out, invalid()
	}
	source, err := filepath.Abs(dataDir)
	if err != nil || privateDirectory(source, false) != nil {
		return out, invalid()
	}
	destination, err := filepath.Abs(destinationRoot)
	if err != nil || within(destination, source) || within(source, destination) {
		return out, invalid()
	}
	if err = validateBundleDestination(destination); err != nil {
		return out, err
	}
	witness, _ := ctx.Value(managedDestinationWitnessKey{}).(os.FileInfo)
	if err = privateDirectory(destination, witness == nil); err != nil {
		return out, err
	}
	var livePath string
	rows, err := sourceDB.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return out, unavailable()
	}
	for rows.Next() {
		var sequence int
		var name, path string
		if err = rows.Scan(&sequence, &name, &path); err != nil {
			rows.Close()
			return out, unavailable()
		}
		if name == "main" {
			livePath = path
		}
	}
	rowErr := rows.Err()
	rows.Close()
	if rowErr != nil {
		return out, unavailable()
	}
	selected, err := privateFile(filepath.Join(source, "firecontroller.sqlite"))
	if err != nil {
		return out, err
	}
	actual, err := privateFile(livePath)
	if err != nil || !os.SameFile(selected, actual) {
		return out, invalid()
	}
	diagnostics.next("source_validation")
	if err = ValidateSource(ctx, source); err != nil {
		return out, err
	}
	diagnostics.next("staging")
	id := core.NewID("backup")
	final := filepath.Join(destination, id)
	stage := filepath.Join(destination, "."+id+".pending")
	if _, statErr := os.Lstat(final); statErr == nil {
		return out, exists()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return out, unavailable()
	}
	mkdirStage := func() error { return os.Mkdir(stage, 0700) }
	if witness != nil {
		// Bind staging to the directory verified by managed admission, not
		// merely to its path. Recheck the named stage before using path-based
		// snapshot operations; a replaced mount is unavailable, not empty.
		root, rootErr := os.OpenRoot(destination)
		if rootErr != nil {
			return out, unavailable()
		}
		defer root.Close()
		rootInfo, rootErr := root.Stat(".")
		named, namedErr := os.Lstat(destination)
		if rootErr != nil || namedErr != nil || !os.SameFile(witness, rootInfo) || !os.SameFile(witness, named) {
			return out, unavailable()
		}
		mkdirStage = func() error {
			child := filepath.Base(stage)
			if err := root.Mkdir(child, 0700); err != nil {
				return err
			}
			anchored, anchorErr := root.Lstat(child)
			current, currentErr := os.Lstat(stage)
			if anchorErr != nil || currentErr != nil || !os.SameFile(anchored, current) {
				_ = root.Remove(child) // The new staging directory is still empty.
				return unavailable()
			}
			return nil
		}
	}
	if err = mkdirStage(); errors.Is(err, os.ErrExist) {
		return out, exists()
	} else if err != nil {
		return out, unavailable()
	}
	owned, err := os.Lstat(stage)
	if err != nil {
		return out, unavailable()
	}
	committed := false
	cleanupPath := stage
	defer func() {
		if !committed {
			current, e := os.Lstat(cleanupPath)
			if e == nil && os.SameFile(owned, current) {
				os.RemoveAll(cleanupPath)
			}
		}
	}()
	// Retain the monotonic anchor before converting to public UTC timestamps.
	// A wall-clock adjustment cannot reverse or inflate the snapshot window.
	started := now()
	m := Manifest{Version: 1, ID: id, SourceInstanceID: identity, SnapshotStartedAt: started.UTC().Format(time.RFC3339Nano), Artifacts: []Artifact{}}
	diagnostics.next("snapshot_vacuum")
	if err = core.SnapshotDatabase(ctx, sourceDB, filepath.Join(stage, "firecontroller.sqlite")); err != nil {
		return out, unavailable()
	}
	m.SnapshotFinishedAt = started.Add(since(started)).UTC().Format(time.RFC3339Nano)
	diagnostics.next("database_hash")
	m.Database, err = hashPrivate(ctx, filepath.Join(stage, "firecontroller.sqlite"), maxDatabaseBytes)
	if err != nil {
		return out, err
	}
	diagnostics.databaseBytes = m.Database.Bytes
	diagnostics.next("capture_copy")
	m.Artifacts, err = copyInventory(ctx, source, stage)
	if err != nil {
		return out, err
	}
	diagnostics.captures = len(m.Artifacts)
	for _, artifact := range m.Artifacts {
		diagnostics.captureBytes += artifact.Bytes
	}
	diagnostics.next("snapshot_metadata")
	sort.Slice(m.Artifacts, func(i, j int) bool { return m.Artifacts[i].Path < m.Artifacts[j].Path })
	db, err := openSnapshot(ctx, filepath.Join(stage, "firecontroller.sqlite"))
	if err != nil {
		return out, err
	}
	err = db.QueryRowContext(ctx, `SELECT coalesce(max(sequence),0) FROM events`).Scan(&m.EventSequence)
	db.Close()
	if err != nil {
		return out, invalid()
	}
	if !validManifest(m) {
		return out, invalid()
	}
	diagnostics.next("full_validation")
	if err = validateSnapshot(ctx, stage, m); err != nil {
		return out, err
	}
	diagnostics.next("seal")
	body, err := canonicalManifest(m)
	if err != nil {
		return out, err
	}
	if err = writePrivate(filepath.Join(stage, "manifest.json"), body); err != nil {
		return out, err
	}
	if err = syncDirectory(stage); err != nil {
		return out, err
	}
	checksum := sha256.Sum256(body)
	pendingChecksum := filepath.Join(stage, ".manifest.sha256.pending")
	if err = writePrivate(pendingChecksum, []byte(hex.EncodeToString(checksum[:])+"\n")); err != nil {
		return out, err
	}
	if err = os.Link(pendingChecksum, filepath.Join(stage, "manifest.sha256")); err != nil {
		if errors.Is(err, os.ErrExist) {
			return out, exists()
		}
		return out, unavailable()
	}
	if err = os.Remove(pendingChecksum); err != nil {
		return out, unavailable()
	}
	if err = syncDirectory(stage); err != nil {
		return out, err
	}
	if checkContext(ctx) != nil {
		return out, unavailable()
	}
	completed, err := summary(m, final, "complete")
	if err != nil {
		return out, err
	}
	// All cooperating publishers of this ID reserve the same hidden directory.
	// The private root is trusted; hostile same-user rename races are out of
	// scope. Never overlay an existing final path, even an empty directory or
	// a dangling symlink.
	if _, statErr := os.Lstat(final); statErr == nil {
		return out, exists()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return out, unavailable()
	}
	if current, statErr := os.Lstat(stage); statErr != nil || !os.SameFile(owned, current) {
		return out, unavailable()
	}
	diagnostics.next("publication")
	if err = os.Rename(stage, final); err != nil {
		if errors.Is(err, os.ErrExist) {
			return out, exists()
		}
		return out, unavailable()
	}
	cleanupPath = final
	if err = syncDirectory(destination); err != nil {
		return out, err
	}
	committed = true
	out = createdBundle{Summary: completed, manifest: m, hash: hex.EncodeToString(checksum[:]), owned: owned}
	return out, nil
}

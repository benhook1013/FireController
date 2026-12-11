package reviewprocess

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// Login state the CLI keeps under HOME. Each run gets private copies, and a
// changed copy (a refreshed login) is written back atomically under a shared lease.
var sharedHomeFiles = []string{".coderabbit/auth.json", ".coderabbit/machine-id"}

const maxHomeFile = 1 << 20

// WithIsolatedHomes gives every CLI run its own HOME and XDG directories under
// root, so parallel runs never share caches, logs or statistics. Only the login
// files are copied from the configured HOME. Linked login inputs are read-only:
// a refresh in a private run is not carried to the next run through that link.
// Use managed regular login files for unattended refresh writeback, or refresh
// linked input explicitly through its owner. Managed snapshots and writeback
// require space and exclusive-rename support to publish the private lease
// file. Snapshots with only linked inputs do not need that lease. First-time
// writeback of a new login file also requires
// hard-link support within the configured HOME to publish without replacing a
// concurrently created file. Use a compatible HOME for managed writeback.
// A runner releases its own home
// only if no child started or owned-process cleanup succeeded. Startup does
// not sweep leftover names: neither a name nor an absent creator proves its
// provider group has stopped. An authorized operator may inspect and remove
// crash leftovers offline after verifying no process can still use them.
func WithIsolatedHomes(root string) Option {
	return func(r *Runner) error {
		if !supportsIsolatedHomes || !filepath.IsAbs(root) || r.home == "" {
			return processError("configuration_invalid", false)
		}
		// Reject parent traversal before lexical cleaning: a symlinked
		// component could give the configured path different OS semantics.
		for _, path := range []string{root, r.home} {
			for _, part := range strings.Split(path, string(filepath.Separator)) {
				if part == ".." {
					return processError("configuration_invalid", false)
				}
			}
		}
		// Lstat must inspect the directory entry, including when the
		// configured spelling has a trailing separator.
		cleanRoot := filepath.Clean(root)
		info, err := os.Lstat(cleanRoot)
		if errors.Is(err, fs.ErrNotExist) {
			if err = ensurePrivateHomePath(cleanRoot); err == nil {
				info, err = os.Lstat(cleanRoot)
			}
		}
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || !ownedRunHomeRoot(info) {
			return processError("configuration_invalid", false)
		}

		r.homeRoot, r.homeRootIdentity = cleanRoot, info
		return nil
	}
}

type runHome struct {
	dir    string
	shared string
	copied map[string]homeLoginSnapshot
	absent map[string]bool
	linked map[string]bool
}

// Keep the copied regular file open until release. Each cooperating refresh
// atomically replaces the directory entry with a new file; keeping the old
// object live prevents inode reuse, even after an identical-content refresh.
type homeLoginSnapshot struct {
	data []byte
	file *os.File
}

// prepareHome returns the child environment for one run and its release.
// Release keeps a changed login only after a clean exit.
func (r *Runner) prepareHome(ctx context.Context) ([]string, func(clean, removable bool), error) {
	env := append([]string(nil), r.env...)
	if r.homeRoot == "" {
		return env, func(bool, bool) {}, nil
	}
	currentRoot, err := os.Lstat(r.homeRoot)
	if err != nil || !currentRoot.IsDir() || currentRoot.Mode().Perm() != 0o700 ||
		r.homeRootIdentity == nil || !os.SameFile(r.homeRootIdentity, currentRoot) {
		return nil, nil, processError("configuration_invalid", false)
	}
	suffix := make([]byte, 12)
	if _, err := rand.Read(suffix); err != nil {
		return nil, nil, err
	}
	h := runHome{dir: filepath.Join(r.homeRoot, "run-"+hex.EncodeToString(suffix)), shared: r.home, copied: map[string]homeLoginSnapshot{}, absent: map[string]bool{}, linked: map[string]bool{}}
	if err := makePrivateRunDirectory(h.dir); err != nil {
		return nil, nil, err
	}
	runIdentity, err := os.Lstat(h.dir)
	if err != nil {
		return nil, nil, err
	}
	closeSnapshots := func() {
		for _, snapshot := range h.copied {
			if snapshot.file != nil {
				_ = snapshot.file.Close()
			}
		}
	}
	cleanup := func() {
		if err := removePrivateRunHome(h.dir, runIdentity); err != nil {
			slog.Warn("Isolated review home cleanup failed", "reason", "run_cleanup_failed")
		}
	}
	if err := h.snapshotSharedLogin(ctx); err != nil {
		closeSnapshots()
		cleanup()
		return nil, nil, err
	}
	if len(h.copied) != 0 {
		if err := makePrivateRunDirectory(filepath.Join(h.dir, ".coderabbit")); err != nil {
			closeSnapshots()
			cleanup()
			return nil, nil, err
		}
	}
	for _, name := range sharedHomeFiles {
		if snapshot, ok := h.copied[name]; ok {
			if err := writeAtomic(filepath.Join(h.dir, name), snapshot.data); err != nil {
				closeSnapshots()
				cleanup()
				return nil, nil, err
			}
		}
	}
	overrides := map[string]string{"HOME": h.dir, "XDG_CACHE_HOME": filepath.Join(h.dir, ".cache"), "XDG_CONFIG_HOME": filepath.Join(h.dir, ".config"), "XDG_DATA_HOME": filepath.Join(h.dir, ".local", "share")}
	out := env[:0]
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if _, ok := overrides[key]; !ok {
			out = append(out, entry)
		}
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out, func(clean, removable bool) {
		defer closeSnapshots()
		if !removable {
			slog.Warn("Isolated review home retained after uncertain process exit", "reason", "run_cleanup_unproven")
			return
		}
		defer cleanup()
		if !clean {
			return
		}
		// Keep a login the CLI refreshed during this run, but only when no
		// other run changed the shared copy meanwhile. Never delete one.
		// Report once after releasing the lock. Raw filesystem errors may
		// include private paths, so only record a bounded fixed classification.
		persistenceFailed, linkedRefresh := false, false
		defer func() {
			if persistenceFailed {
				slog.Warn("Isolated review home login writeback failed", "reason", "login_writeback_failed")
			}
			if linkedRefresh {
				slog.Warn("Isolated review home login refresh cannot update a read-only link", "reason", "login_writeback_link_read_only")
			}
		}()
		var releaseLease func()
		var leaseFailed bool
		defer func() {
			if releaseLease != nil {
				releaseLease()
			}
		}()
		for _, name := range sharedHomeFiles {
			data, err := readSmall(filepath.Join(h.dir, name))
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					persistenceFailed = true
				}
				continue
			}
			copied, hasCopy := h.copied[name]
			if len(data) == 0 || bytes.Equal(data, copied.data) {
				continue
			}
			if strings.HasSuffix(name, ".json") && !json.Valid(data) {
				persistenceFailed = true
				continue
			}
			target := filepath.Join(h.shared, name)
			if h.linked[name] {
				linkedRefresh = true
				continue
			}
			// An unresolved initial observation is neither a copied file
			// (including an empty one) nor permission to publish on absence.
			if !hasCopy && !h.absent[name] {
				continue
			}
			linked, err := sharedLoginLink(target)
			if err != nil {
				persistenceFailed = true
				continue
			}
			if linked {
				linkedRefresh = true
				continue
			}
			// Protect the check-and-publish together across cooperating
			// processes, including runners using separate isolated roots.
			if leaseFailed {
				continue
			}
			if releaseLease == nil {
				// Cleanup owns a separate short lease wait after a clean
				// exit. A command deadline after completion must not
				// discard its only refreshed login copy.
				releaseLease, err = acquireSharedLoginLease(context.WithoutCancel(ctx), h.shared)
				if err != nil {
					persistenceFailed, leaseFailed = true, true
					continue
				}
			}
			linked, err = sharedLoginLink(target)
			if err != nil {
				persistenceFailed = true
				continue
			}
			if linked {
				linkedRefresh = true
				continue
			}
			if h.absent[name] {
				// Publish a newly created login only if the shared directory
				// entry is still absent. A concurrent writer or symlink wins.
				if err := writeHomeFile(target, data, false); err != nil && !errors.Is(err, fs.ErrExist) {
					persistenceFailed = true
				}
				continue
			}
			current, err := openHomeSnapshot(target, os.Lstat, false)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					persistenceFailed = true
				}
				continue
			}
			sameRevision, checkErr := sameHomeLoginRevision(copied.file, current.file)
			_ = current.file.Close()
			if checkErr != nil {
				persistenceFailed = true
				continue
			}
			if !sameRevision || !bytes.Equal(current.data, copied.data) {
				continue
			}
			if err := writeAtomic(target, data); err != nil {
				persistenceFailed = true
			}
		}
	}, nil
}

// Sample managed inputs under the same bounded-admission lease used by
// cooperating publishers. When no regular input was observed and at least one
// was linked, read only those linked inputs without requiring a writable HOME.
// External editing and partial updates after failed publication are not covered.
func (h *runHome) snapshotSharedLogin(ctx context.Context) error {
	type entry struct{ linked, present bool }
	initial := make(map[string]entry, len(sharedHomeFiles))
	hasManaged, hasLinked := false, false
	for _, name := range sharedHomeFiles {
		linked, present, err := observeSharedLoginEntry(filepath.Join(h.shared, name))
		if err != nil {
			return err
		}
		initial[name] = entry{linked, present}
		hasLinked = hasLinked || linked
		hasManaged = hasManaged || present && !linked
	}
	leased := hasManaged || !hasLinked
	if leased {
		release, err := acquireSharedLoginLease(ctx, h.shared)
		if err != nil {
			return err
		}
		defer release()
	}
	for _, name := range sharedHomeFiles {
		target := filepath.Join(h.shared, name)
		first := initial[name]
		current := first
		if leased {
			linked, present, err := observeSharedLoginEntry(target)
			if err != nil {
				return err
			}
			current = entry{linked, present}
		}
		linked := first.linked || current.linked
		h.linked[name] = linked
		if !current.present {
			// A disappearance after the first observation cannot be
			// reinterpreted as permission to create a managed file.
			h.absent[name] = !first.present
			continue
		}
		snapshot, err := readSharedSnapshot(target, os.Stat)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if linked {
			// An observed link is never a writable destination for this run.
			_ = snapshot.file.Close()
			snapshot.file = nil
		}
		h.copied[name] = snapshot
	}
	return nil
}

// Treat the login name and its immediate application directory as read-only
// when linked. HOME itself remains the trusted operator-selected location.
// These checks detect observed links; they are not an atomic pathname fence
// against concurrent external renames between a check and an ordinary write.
func sharedLoginLink(path string) (bool, error) {
	linked, _, err := observeSharedLoginEntry(path)
	return linked, err
}

func observeSharedLoginEntry(path string) (linked, present bool, err error) {
	for _, name := range []string{filepath.Dir(path), path} {
		info, err := os.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true, true, nil
		}
	}
	return false, true, nil
}

func readShared(path string) ([]byte, error) {
	return readHomeFile(path, os.Stat, true)
}

func readSmall(path string) ([]byte, error) {
	return readHomeFile(path, os.Lstat, false)
}

func readHomeFile(path string, stat func(string) (fs.FileInfo, error), followLinks bool) ([]byte, error) {
	snapshot, err := openHomeSnapshot(path, stat, followLinks)
	if err != nil {
		return nil, err
	}
	_ = snapshot.file.Close()
	return snapshot.data, nil
}

func sameHomeLoginRevision(original, current *os.File) (bool, error) {
	before, err := original.Stat()
	if err != nil {
		return false, err
	}
	after, err := current.Stat()
	return err == nil && os.SameFile(before, after), err
}

var errInvalidHomeFile = errors.New("home file is not a stable small regular file")
var errHomeFileReplaced = errors.New("home file was replaced while reading")

// A cooperating publisher can replace an input atomically while we copy it.
// Retry only when a regular file was observed and then replaced. A recheck
// of such a name must not turn its disappearance into initial absence.
func readSharedSnapshot(path string, stat func(string) (fs.FileInfo, error)) (homeLoginSnapshot, error) {
	for attempt := 0; attempt < 3; attempt++ {
		snapshot, err := openHomeSnapshot(path, stat, true)
		if attempt > 0 && errors.Is(err, fs.ErrNotExist) {
			return homeLoginSnapshot{}, errHomeFileReplaced
		}
		if !errors.Is(err, errHomeFileReplaced) {
			return snapshot, err
		}
	}
	return homeLoginSnapshot{}, errHomeFileReplaced
}

func openHomeSnapshot(path string, stat func(string) (fs.FileInfo, error), followLinks bool) (snapshot homeLoginSnapshot, err error) {
	before, err := stat(path)
	if err != nil {
		return homeLoginSnapshot{}, err
	}
	valid := func(info fs.FileInfo) bool {
		return info.Mode().IsRegular() && info.Size() <= maxHomeFile
	}
	if !valid(before) {
		return homeLoginSnapshot{}, errInvalidHomeFile
	}
	f, err := openHomeFile(path, followLinks)
	if err != nil {
		// The initial observation was not absence; never reinterpret a
		// disappearing entry as permission to publish a new shared file.
		if errors.Is(err, fs.ErrNotExist) {
			return homeLoginSnapshot{}, errHomeFileReplaced
		}
		// openHomeFile returns a path-free OS cause. Keep access failures
		// distinct from file validation failures.
		return homeLoginSnapshot{}, err
	}
	defer func() {
		if snapshot.file == nil {
			_ = f.Close()
		}
	}()
	opened, err := f.Stat()
	if err != nil || !valid(opened) {
		return homeLoginSnapshot{}, errInvalidHomeFile
	}
	if !os.SameFile(before, opened) {
		return homeLoginSnapshot{}, errHomeFileReplaced
	}
	data, err := io.ReadAll(io.LimitReader(f, maxHomeFile+1))
	if err != nil {
		return homeLoginSnapshot{}, err
	}
	after, err := stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return homeLoginSnapshot{}, errHomeFileReplaced
	}
	if err != nil || !valid(after) || len(data) > maxHomeFile {
		return homeLoginSnapshot{}, errInvalidHomeFile
	}
	if !os.SameFile(opened, after) {
		return homeLoginSnapshot{}, errHomeFileReplaced
	}
	return homeLoginSnapshot{data: data, file: f}, nil
}

// Retry only inside the original run directory, and only for the known
// private login subtree. Use the opened directory handle to change its mode;
// a replaced or symlinked entry is never chmod'ed.
func removePrivateRunHome(path string, identity fs.FileInfo) error {
	current, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !current.IsDir() || !os.SameFile(identity, current) {
		return fs.ErrInvalid
	}
	err = os.RemoveAll(path)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	root, openErr := os.OpenRoot(path)
	if errors.Is(openErr, fs.ErrPermission) {
		parent, parentErr := os.OpenRoot(filepath.Dir(path))
		if parentErr != nil {
			return err
		}
		repairErr := repairUnreadableRunDirectory(parent, filepath.Base(path), identity)
		_ = parent.Close()
		if repairErr != nil {
			return err
		}
		root, openErr = os.OpenRoot(path)
	}
	if openErr != nil {
		return err
	}
	defer root.Close()
	runDir, openErr := root.Open(".")
	if openErr != nil {
		return err
	}
	defer runDir.Close()
	opened, statErr := runDir.Stat()
	if statErr != nil || !os.SameFile(identity, opened) {
		return err
	}
	if opened.Mode().Perm() != 0o700 && runDir.Chmod(0o700) != nil {
		return err
	}
	if repairPrivateRunChildren(root, 0) != nil {
		return err
	}
	// Windows may retain directory handles during removal.
	_ = runDir.Close()
	_ = root.Close()
	return os.RemoveAll(path)
}

// Walk only directories in the pinned run tree. Files and symlinks are
// removed by RemoveAll, without changing their mode or following their targets.
func repairPrivateRunChildren(parent *os.Root, depth int) error {
	if depth == 32 {
		return fs.ErrInvalid
	}
	entries, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer entries.Close()
	for {
		page, readErr := entries.ReadDir(32)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		for _, entry := range page {
			if !entry.IsDir() {
				continue
			}
			if err := repairPrivateRunChild(parent, entry.Name(), depth+1); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}

func repairPrivateRunChild(parent *os.Root, name string, depth int) error {
	before, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !before.IsDir() {
		return fs.ErrInvalid
	}
	dir, err := parent.Open(name)
	if errors.Is(err, fs.ErrPermission) {
		if err := repairUnreadableRunDirectory(parent, name, before); err != nil {
			return err
		}
		dir, err = parent.Open(name)
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return fs.ErrInvalid
	}
	if opened.Mode().Perm() != 0o700 {
		if err := dir.Chmod(0o700); err != nil {
			return err
		}
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer child.Close()
	pinned, err := child.Stat(".")
	if err != nil || !os.SameFile(before, pinned) {
		return fs.ErrInvalid
	}
	return repairPrivateRunChildren(child, depth)
}

// Apply an explicit private mode only to a directory this run just created.
func makePrivateRunDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o700); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// Like MkdirAll, but apply the required private mode only to directories
// created by this invocation. An existing operator directory keeps its mode.
func ensurePrivateHomePath(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return fs.ErrInvalid
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return err
	}
	if err := ensurePrivateHomePath(parent); err != nil {
		return err
	}
	if err := makePrivateRunDirectory(path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if existing, statErr := os.Stat(path); statErr == nil && existing.IsDir() {
				return nil
			}
		}
		return err
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	return writeHomeFile(path, data, true)
}

func writeHomeFile(path string, data []byte, replace bool) error {
	if err := ensurePrivateHomePath(filepath.Dir(path)); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".fc-home-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	_, writeErr := temp.Write(data)
	syncErr := temp.Sync()
	closeErr := temp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr, os.Chmod(name, 0o600)); err != nil {
		_ = os.Remove(name)
		return err
	}
	if !replace {
		defer os.Remove(name)
		return os.Link(name, path)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

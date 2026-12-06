package reviewprocess

import (
	"bytes"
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
// files are copied from the configured HOME. A runner releases its own home
// only if no child started or owned-process cleanup succeeded. Startup does
// not sweep leftover names: neither a name nor an absent creator proves its
// provider group has stopped. An authorized operator may inspect and remove
// crash leftovers offline after verifying no process can still use them.
func WithIsolatedHomes(root string) Option {
	return func(r *Runner) error {
		if !supportsIsolatedHomes || !filepath.IsAbs(root) || r.home == "" {
			return processError("configuration_invalid", false)
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return processError("configuration_invalid", false)
		}
		if err := os.Chmod(root, 0o700); err != nil {
			return processError("configuration_invalid", false)
		}

		r.homeRoot = root
		return nil
	}
}

type runHome struct {
	dir    string
	shared string
	copied map[string][]byte
	absent map[string]bool
	linked map[string]bool
}

// prepareHome returns the child environment for one run and its release.
// Release keeps a changed login only after a clean exit.
func (r *Runner) prepareHome() ([]string, func(clean, removable bool), error) {
	env := append([]string(nil), r.env...)
	if r.homeRoot == "" {
		return env, func(bool, bool) {}, nil
	}
	suffix := make([]byte, 12)
	if _, err := rand.Read(suffix); err != nil {
		return nil, nil, err
	}
	h := runHome{dir: filepath.Join(r.homeRoot, "run-"+hex.EncodeToString(suffix)), shared: r.home, copied: map[string][]byte{}, absent: map[string]bool{}, linked: map[string]bool{}}
	if err := os.Mkdir(h.dir, 0o700); err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		if err := os.RemoveAll(h.dir); err != nil {
			slog.Warn("Isolated review home cleanup failed", "reason", "run_cleanup_failed")
		}
	}
	for _, name := range sharedHomeFiles {
		// Operator-configured login links can supply input, but they do
		// not confer permission to replace the link or write its target.
		target := filepath.Join(h.shared, name)
		linked, err := sharedLoginLink(target)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		h.linked[name] = linked
		data, err := readShared(target)
		if errors.Is(err, fs.ErrNotExist) {
			// Distinguish absence from an existing, dangling operator link.
			_, entryErr := os.Lstat(target)
			h.absent[name] = errors.Is(entryErr, fs.ErrNotExist)
			continue
		}
		if err == nil {
			err = writeAtomic(filepath.Join(h.dir, name), data)
		}
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		h.copied[name] = data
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
		r.homeMu.Lock()
		defer r.homeMu.Unlock()
		var releaseLease func()
		defer func() {
			if releaseLease != nil {
				releaseLease()
			}
		}()
		for _, name := range sharedHomeFiles {
			data, err := readSmall(filepath.Join(h.dir, name))
			if err != nil || len(data) == 0 || bytes.Equal(data, h.copied[name]) || strings.HasSuffix(name, ".json") && !json.Valid(data) {
				continue
			}
			target := filepath.Join(h.shared, name)
			if h.linked[name] {
				linkedRefresh = true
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
			if releaseLease == nil {
				releaseLease, err = acquireSharedLoginLease(h.shared)
				if err != nil {
					persistenceFailed = true
					return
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
			current, err := readShared(target)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					persistenceFailed = true
				}
				continue
			}
			if !bytes.Equal(current, h.copied[name]) {
				continue
			}
			if err := writeAtomic(target, data); err != nil {
				persistenceFailed = true
			}
		}
	}, nil
}

// Treat the login name and its immediate application directory as read-only
// when linked. HOME itself remains the trusted operator-selected location.
// These checks detect observed links; they are not an atomic pathname fence
// against concurrent external renames between a check and an ordinary write.
func sharedLoginLink(path string) (bool, error) {
	for _, name := range []string{filepath.Dir(path), path} {
		info, err := os.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

func readShared(path string) ([]byte, error) {
	// Preserve operator-configured login links as snapshot inputs.
	return readHomeFile(path, os.Stat, true)
}

func readSmall(path string) ([]byte, error) {
	return readHomeFile(path, os.Lstat, false)
}

var errInvalidHomeFile = errors.New("home file is not a stable small regular file")

func readHomeFile(path string, stat func(string) (fs.FileInfo, error), followLinks bool) ([]byte, error) {
	before, err := stat(path)
	if err != nil {
		return nil, err
	}
	valid := func(info fs.FileInfo) bool {
		return info.Mode().IsRegular() && info.Size() <= maxHomeFile
	}
	if !valid(before) {
		return nil, errInvalidHomeFile
	}
	f, err := openHomeFile(path, followLinks)
	if err != nil {
		// The initial observation was not absence; never reinterpret a
		// disappearing entry as permission to publish a new shared file.
		return nil, errInvalidHomeFile
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !valid(opened) || !os.SameFile(before, opened) {
		return nil, errInvalidHomeFile
	}
	data, err := io.ReadAll(io.LimitReader(f, maxHomeFile+1))
	if err != nil {
		return nil, err
	}
	after, err := stat(path)
	if err != nil || !valid(after) || !os.SameFile(opened, after) || len(data) > maxHomeFile {
		return nil, errInvalidHomeFile
	}
	return data, nil
}

func writeAtomic(path string, data []byte) error {
	return writeHomeFile(path, data, true)
}

func writeHomeFile(path string, data []byte, replace bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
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

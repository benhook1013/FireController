package backuphealth

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

var ErrInvalid = errors.New("backup health report is unavailable or invalid")

func safePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\x00\r\n")
}

func ValidateFiles(paths []string) error {
	if len(paths) > MaxFiles {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, path := range paths {
		if !safePath(path) || seen[path] {
			return ErrInvalid
		}
		seen[path] = true
	}
	return nil
}

func privateRegular(info os.FileInfo) bool {
	return info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0)
}

// readPrivate reads exactly one bounded private regular file, never a
// directory inventory.
func readPrivate(path string) ([]byte, error) {
	if !safePath(path) {
		return nil, ErrInvalid
	}
	info, err := os.Lstat(path)
	if err != nil || !privateRegular(info) || info.Size() > MaxMirrorBytes {
		return nil, ErrInvalid
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ErrInvalid
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, ErrInvalid
	}
	body, err := io.ReadAll(io.LimitReader(file, MaxMirrorBytes+1))
	if err != nil || len(body) > MaxMirrorBytes {
		return nil, ErrInvalid
	}
	return body, nil
}

// ReadMirror reads exactly one bounded projection, never a directory inventory.
func ReadMirror(path string) (Mirror, error) {
	var result Mirror
	body, err := readPrivate(path)
	if err != nil || strictjson.Decode(body, &result) != nil || !result.Valid() {
		return Mirror{}, ErrInvalid
	}
	return result, nil
}

// WriteMirror atomically replaces only a private regular output in an existing
// private real directory. Symlinks and arbitrary existing output types refuse.
func WriteMirror(path string, value Mirror) error {
	if !safePath(path) || !value.Valid() {
		return ErrInvalid
	}
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return ErrInvalid
	}
	if current, err := os.Lstat(path); err == nil {
		if !privateRegular(current) {
			return ErrInvalid
		}
		if _, err := ReadMirror(path); err != nil {
			return ErrInvalid
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrInvalid
	}
	body, err := json.Marshal(value)
	if err != nil || len(body)+1 > MaxMirrorBytes {
		return ErrInvalid
	}
	file, err := os.CreateTemp(dir, ".backup-health-*")
	if err != nil {
		return ErrInvalid
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err = file.Write(append(body, '\n')); err != nil {
		return ErrInvalid
	}
	if file.Sync() != nil || file.Close() != nil {
		return ErrInvalid
	}
	// Recheck before rename; rename never follows a replaced final symlink.
	if current, err := os.Lstat(path); err == nil {
		if !privateRegular(current) {
			return ErrInvalid
		}
		if _, err := ReadMirror(path); err != nil {
			return ErrInvalid
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrInvalid
	}
	if os.Rename(file.Name(), path) != nil {
		return ErrInvalid
	}
	parent, err := os.Open(dir)
	if err != nil {
		return ErrInvalid
	}
	defer parent.Close()
	// Windows does not support syncing a directory handle. The replacement's
	// file data was synced above; other platforms still require directory sync.
	if err := parent.Sync(); err != nil && runtime.GOOS != "windows" {
		return ErrInvalid
	}
	return nil
}

// RestoreProof is the host restore-proof unit's redacted result mirror.
type RestoreProof struct {
	Version       int    `json:"version"`
	InstanceID    string `json:"instance_id"`
	ObservedAt    string `json:"observed_at"`
	State         string `json:"state"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	Reason        string `json:"reason,omitempty"`
	BundleBytes   int64  `json:"bundle_bytes,omitempty"`
}

func (p RestoreProof) Valid() bool {
	observed, ok := timestamp(p.ObservedAt)
	if p.Version != 1 || !instancePattern.MatchString(p.InstanceID) || !ok || p.BundleBytes < 0 || p.Reason != "" && !reasonPattern.MatchString(p.Reason) {
		return false
	}
	for _, value := range []string{p.LastSuccessAt, p.LastAttemptAt} {
		if value != "" {
			t, valid := timestamp(value)
			if !valid || t.After(observed) {
				return false
			}
		}
	}
	switch p.State {
	case "running", "failed":
		return p.LastAttemptAt != ""
	case "succeeded":
		return p.LastSuccessAt != "" && p.LastAttemptAt != ""
	}
	return false
}

// ReadRestoreProof reads one bounded private restore-proof mirror.
func ReadRestoreProof(path string) (RestoreProof, error) {
	var result RestoreProof
	body, err := readPrivate(path)
	if err != nil || strictjson.Decode(body, &result) != nil || !result.Valid() {
		return RestoreProof{}, ErrInvalid
	}
	return result, nil
}

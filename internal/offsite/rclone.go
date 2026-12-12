package offsite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/strictjson"
)

// A narrow transport makes failure/uncertain-result behavior independently
// testable. Production always uses the explicit rclone executable/configuration.
type transport interface {
	read(context.Context, string) ([]byte, error)
	put(context.Context, string, string) error
	get(context.Context, string, string, ...int64) error
	remove(context.Context, string) error
}

// archiveAbsenceProbe is stronger than a missing transport response. Only a
// successful exact-key metadata read with no match can prove this absence.
type archiveAbsenceProbe interface {
	archiveAbsent(context.Context, string) (bool, error)
}

// receiptAbsenceProbe proves the exact receipt is absent, not a directory
// or a missing/failed listing.
type receiptAbsenceProbe interface {
	receiptAbsent(context.Context, string) (bool, error)
}

var notFound = errors.New("offsite object absent")

type rclone struct {
	c    Config
	work string
}
type boundedOutput struct {
	buffer   bytes.Buffer
	limit    int
	stop     context.CancelFunc
	exceeded bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buffer.Len() {
		b.exceeded = true
		if b.stop != nil {
			b.stop()
		}
		return 0, io.ErrShortBuffer
	}
	return b.buffer.Write(p)
}

func newTransport(c Config, work string) (transport, error) {
	if _, err := privateRead(c.RcloneConfig, 1<<20); err != nil {
		return nil, err
	}
	s, err := os.Stat(c.RcloneBinary)
	if err != nil || !s.Mode().IsRegular() {
		return nil, failure("offsite_configuration_invalid")
	}
	return &rclone{c: c, work: work}, nil
}

type rcloneTransferMode int

const (
	rcloneReceiptStream rcloneTransferMode = iota
	rcloneOtherCommand
	rcloneDownload
	rcloneUpload
)

func (r *rclone) run(ctx context.Context, args ...string) ([]byte, error) {
	return r.runCommand(ctx, rcloneOtherCommand, args...)
}

func (r *rclone) command(ctx context.Context, mode rcloneTransferMode, args ...string) *exec.Cmd {
	base := []string{"--config", r.c.RcloneConfig, "--ask-password=false", "--retries", "1", "--low-level-retries", "2", "--contimeout", "10s", "--timeout", "30s", "--stats", "0", "--log-level", "ERROR"}
	switch mode {
	case rcloneOtherCommand, rcloneDownload:
		// rclone SizeSuffix interprets a bare number as KiB.
		base = append(base, "--max-transfer", strconv.FormatInt(r.c.MaxBundleBytes, 10)+"B", "--cutoff-mode", "HARD")
	case rcloneUpload:
		// CAUTIOUS checks the known source size against an exclusive threshold.
		// put bounds MaxBundleBytes before adding one so admitted files may equal it.
		base = append(base, "--max-transfer", strconv.FormatInt(r.c.MaxBundleBytes+1, 10)+"B", "--cutoff-mode", "CAUTIOUS")
	}
	cmd := exec.CommandContext(ctx, r.c.RcloneBinary, append(base, args...)...)
	cmd.Dir = r.work
	cmd.WaitDelay = 2 * time.Second
	processGroup(cmd)
	// Provider options, alternate remotes and interactive password commands are
	// not inherited from unrelated agent/session environment variables.
	for _, key := range []string{"PATH", "SystemRoot", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+r.work, "XDG_CACHE_HOME="+r.work, "TMPDIR="+r.work, "LANG=C.UTF-8", "NO_COLOR=1")
	cmd.Stderr = io.Discard
	return cmd
}

func (r *rclone) runCommand(ctx context.Context, mode rcloneTransferMode, args ...string) ([]byte, error) {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := r.command(child, mode, args...)
	out := &boundedOutput{limit: 32 << 10, stop: cancel}
	cmd.Stdout = out
	err := cmd.Run()
	if out.exceeded {
		return nil, failure("offsite_output_limit")
	}
	if err != nil {
		var e *exec.ExitError
		if errors.As(err, &e) && (e.ExitCode() == 3 || e.ExitCode() == 4) {
			return nil, notFound
		}
		if ctx.Err() != nil {
			return nil, failure("offsite_cancelled")
		}
		// Only downloads translate rclone's hard transfer-limit exit into
		// a size error. Uploads keep their existing transport failure contract.
		if mode == rcloneDownload && errors.As(err, &e) && e.ExitCode() == 8 {
			return nil, failure("offsite_size_limit")
		}
		return nil, failure("offsite_transport_failed")
	}
	return out.buffer.Bytes(), nil
}
func (r *rclone) exactFileSize(ctx context.Context, name string) (int64, error) {
	// S3 can report an absent key as a virtual directory to --stat, and cat
	// can succeed with no files. A filtered parent listing distinguishes that
	// absence from a corrupt zero-byte receipt without listing archive bodies.
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return 0, failure("offsite_configuration_invalid")
	}
	b, err := r.run(ctx, "lsjson", name[:i], "--files-only", "--max-depth", "1", "--include", name[i+1:])
	if err != nil {
		return 0, err
	}
	var matches []struct {
		Name  string
		Size  int64
		IsDir bool
	}
	if json.Unmarshal(b, &matches) != nil || matches == nil {
		return 0, failure("offsite_remote_conflict")
	}
	if len(matches) == 0 {
		return 0, notFound
	}
	if len(matches) != 1 || matches[0].Name != name[i+1:] || matches[0].IsDir || matches[0].Size < 0 {
		return 0, failure("offsite_remote_conflict")
	}
	return matches[0].Size, nil
}
func (r *rclone) archiveAbsent(ctx context.Context, name string) (bool, error) {
	return r.retainedObjectAbsent(ctx, name, "archive.tar.gz")
}

func (r *rclone) receiptAbsent(ctx context.Context, name string) (bool, error) {
	return r.retainedObjectAbsent(ctx, name, "receipt.json")
}

func (r *rclone) retainedObjectAbsent(ctx context.Context, name, leaf string) (bool, error) {
	i := strings.LastIndexByte(name, '/')
	if i <= 0 || name[i+1:] != leaf {
		return false, failure("offsite_configuration_invalid")
	}
	// Include case aliases in the scoped listing so a backend's case
	// semantics cannot turn an existing entry into false absence. Do not discard
	// directory-shaped responses: a matching directory is a conflict, not
	// affirmative evidence that no archive exists.
	directory := name[:i]
	body, err := r.run(ctx, "lsjson", directory, "--max-depth", "1", "--ignore-case", "--include", "/"+leaf, "--include", "/"+leaf+"/")
	if errors.Is(err, notFound) {
		// A missing directory cannot tell us whether the command read
		// the right scope. Establish its absence by a successful list
		// of the enclosing, instance-owned directory instead.
		return r.retainedDirectoryAbsent(ctx, directory)
	}
	if err != nil {
		return false, err
	}
	var entries []struct {
		Name  string
		Size  *int64
		IsDir *bool
	}
	// rclone emits additional metadata fields that are not identity. Enforce
	// well-formed unambiguous JSON without requiring a provider-specific set.
	if strictjson.Validate(body) != nil || json.Unmarshal(body, &entries) != nil || entries == nil {
		return false, failure("offsite_remote_conflict")
	}
	if len(entries) == 0 {
		return true, nil
	}
	if len(entries) != 1 || entries[0].Name != leaf || entries[0].IsDir == nil ||
		*entries[0].IsDir || entries[0].Size == nil || *entries[0].Size < 0 {
		return false, failure("offsite_remote_conflict")
	}
	return false, nil
}

func (r *rclone) retainedDirectoryAbsent(ctx context.Context, directory string) (bool, error) {
	i := strings.LastIndexByte(directory, '/')
	if i <= 0 || !bundleID.MatchString(directory[i+1:]) ||
		directory[:i] != r.c.Remote+"/"+r.c.InstanceID || !instanceID.MatchString(r.c.InstanceID) {
		return false, notFound
	}
	leaf := "/" + directory[i+1:]
	body, err := r.run(ctx, "lsjson", directory[:i], "--max-depth", "1", "--ignore-case", "--include", leaf, "--include", leaf+"/")
	if err != nil {
		return false, err
	}
	var entries []struct {
		Name  string
		IsDir *bool
	}
	if strictjson.Validate(body) != nil || json.Unmarshal(body, &entries) != nil || entries == nil {
		return false, failure("offsite_remote_conflict")
	}
	if len(entries) == 0 {
		return true, nil
	}
	if len(entries) != 1 || entries[0].Name != directory[i+1:] ||
		entries[0].IsDir == nil || !*entries[0].IsDir {
		return false, failure("offsite_remote_conflict")
	}
	return false, nil
}

func (r *rclone) read(ctx context.Context, name string) ([]byte, error) {
	size, err := r.exactFileSize(ctx, name)
	if err != nil {
		return nil, err
	}
	if size <= 0 || size > 4096 {
		return nil, failure("offsite_remote_conflict")
	}
	b, err := r.run(ctx, "cat", name)
	if err != nil {
		return nil, err
	}
	if int64(len(b)) != size {
		return nil, failure("offsite_remote_conflict")
	}
	return b, nil
}
func (r *rclone) put(ctx context.Context, source, name string) error {
	if r.c.MaxBundleBytes <= 0 || r.c.MaxBundleBytes > maxBundleBytes {
		return failure("offsite_configuration_invalid")
	}
	_, err := r.runCommand(ctx, rcloneUpload, "copyto", source, name, "--ignore-times")
	if errors.Is(err, notFound) {
		return failure("offsite_transport_failed")
	}
	return err
}
func (r *rclone) get(ctx context.Context, name, destination string, limits ...int64) error {
	if len(limits) > 1 {
		return failure("offsite_configuration_invalid")
	}
	if len(limits) == 1 {
		if limits[0] <= 0 || limits[0] > r.c.MaxBundleBytes {
			return failure("offsite_size_limit")
		}
	}
	if !filepath.IsAbs(destination) {
		return failure("offsite_configuration_invalid")
	}
	if len(limits) == 1 {
		return r.getReceiptBounded(ctx, name, destination, limits[0])
	}
	_, err := r.runCommand(ctx, rcloneDownload, "copyto", name, destination, "--ignore-times", "--local-no-preallocate")
	if err == nil {
		if chmodErr := os.Chmod(destination, 0600); chmodErr != nil {
			// S3 can resolve an absent key as a virtual directory: copyto
			// succeeds but creates no file. Probe that exact remote key before
			// blaming local storage; a present source still means local failure.
			if errors.Is(chmodErr, os.ErrNotExist) {
				if _, probeErr := r.exactFileSize(ctx, name); probeErr != nil {
					return probeErr
				}
			}
			return failure("offsite_storage_unavailable")
		}
	}
	return err
}

// archiveStreamCommand uses rclone's literal NewObject path, not a recursive cat of
// a path that may resolve to a directory between metadata and data operations.
func (r *rclone) archiveStreamCommand(ctx context.Context, name string) (*exec.Cmd, error) {
	directory, ok := strings.CutSuffix(name, "/archive.tar.gz")
	if !ok || directory == "" {
		return nil, failure("offsite_configuration_invalid")
	}
	cmd := r.command(ctx, rcloneReceiptStream, "cat", directory, "--no-traverse", "--files-from-raw", "-")
	cmd.Stdin = strings.NewReader("archive.tar.gz\n")
	return cmd, nil
}

// Receipt downloads own their local file and enforce the admission limit
// before a write, independently of rclone's transfer accounting. Its HARD
// cutoff can reject an exact-size valid stream at the buffer boundary.
func (r *rclone) getReceiptBounded(ctx context.Context, name, destination string, limit int64) error {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := r.archiveStreamCommand(child, name)
	if err != nil {
		return err
	}
	absent, err := r.archiveAbsent(ctx, name)
	if err != nil {
		return err
	}
	if absent {
		return notFound
	}

	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return failure("offsite_storage_unavailable")
	}
	complete := false
	defer func() {
		_ = file.Close()
		if !complete {
			_ = os.Remove(destination)
		}
	}()
	out := &receiptDownloadWriter{file: file, remaining: limit, cancel: cancel}
	cmd.Stdout = out
	err = cmd.Run()
	if out.exceeded {
		return failure("offsite_size_limit")
	}
	if out.failed {
		return failure("offsite_storage_unavailable")
	}
	if ctx.Err() != nil {
		return failure("offsite_cancelled")
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && (exit.ExitCode() == 3 || exit.ExitCode() == 4) {
			absent, probeErr := r.archiveAbsent(ctx, name)
			if probeErr != nil {
				return probeErr
			}
			if absent {
				return notFound
			}
			return failure("offsite_remote_conflict")
		}
		return failure("offsite_transport_failed")
	}
	if out.remaining == limit {
		// A literal selection with no matching object can succeed without bytes.
		// Only another exact observation can distinguish absence from conflict.
		absent, err := r.archiveAbsent(ctx, name)
		if err != nil {
			return err
		}
		if absent {
			return notFound
		}
	}
	if out.remaining != 0 {
		return failure("offsite_archive_invalid")
	}
	if err := file.Close(); err != nil {
		return failure("offsite_storage_unavailable")
	}
	complete = true
	return nil
}

type receiptDownloadWriter struct {
	file      io.Writer
	remaining int64
	cancel    context.CancelFunc
	exceeded  bool
	failed    bool
}

func (w *receiptDownloadWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		w.exceeded = true
		w.cancel()
		return 0, io.ErrShortBuffer
	}
	n, err := w.file.Write(p)
	w.remaining -= int64(n)
	if err != nil || n != len(p) {
		w.failed = true
		w.cancel()
		if err == nil {
			err = io.ErrShortWrite
		}
	}
	return n, err
}

func (r *rclone) remove(ctx context.Context, name string) error {
	_, err := r.run(ctx, "deletefile", name)
	if !errors.Is(err, notFound) {
		return err
	}
	// A provider's missing-file status alone cannot clear archive or receipt custody.
	var absent bool
	switch {
	case strings.HasSuffix(name, "/archive.tar.gz"):
		absent, err = r.archiveAbsent(ctx, name)
	case strings.HasSuffix(name, "/receipt.json"):
		absent, err = r.receiptAbsent(ctx, name)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if !absent {
		return failure("offsite_remote_conflict")
	}
	return nil
}

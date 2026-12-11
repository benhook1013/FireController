package reviewworkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// publishSealedPack promotes an exact, caller-verified pack/index pair into an
// owned object directory. The caller must serialize publishers, exclude other
// writers from packDir, and supply a bounded, read-only verifier which checks
// the closed private pair without consulting mutable inputs. Exact closure was
// already established on this pair before publication.
// Source writers never receive access to the copy or destination.
//
// A hard link is same-filesystem and no-replace. It links the exact already-sealed bytes;
// there is no secondary staging directory. Filesystems without this
// primitive are unsupported; there is deliberately no rename or copy fallback.
// Git discovers the pack via its index, which is always promoted last. If
// index promotion fails, only this invocation's still-unindexed link
// may be removed. Any leftover inert pack can be completed by an exact retry.
// Preexisting packs and reader alternates are never removed.
// This does not establish crash-durable directory metadata or subprocess
// cleanup; those are separate obligations of the owning fetch.
func publishSealedPack(ctx context.Context, packDir, packSource, indexSource string, maxBytes int64, verify func(context.Context, string, string) error) error {
	return publishSealedPackWithLink(ctx, packDir, packSource, indexSource, maxBytes, verify, os.Link)
}

func publishSealedPackWithLink(ctx context.Context, packDir, packSource, indexSource string, maxBytes int64, verify func(context.Context, string, string) error, link func(string, string) error) error {
	packName, indexName := filepath.Base(packSource), filepath.Base(indexSource)
	stem, hasSuffix := strings.CutSuffix(packName, ".pack")
	digest, hasPrefix := strings.CutPrefix(stem, "pack-")
	if ctx == nil || maxBytes <= 0 || verify == nil || link == nil || !hasSuffix || !hasPrefix ||
		(!lowerHex(digest, 40) && !lowerHex(digest, 64)) || indexName != stem+".idx" {
		return errInput
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(packDir)
	if err != nil || !info.IsDir() {
		return errConfiguration
	}
	var present [2]bool
	source := [2]string{packSource, indexSource}
	names := [2]string{packName, indexName}
	var destination [2]string
	var sizes [2]int64
	for i, name := range names {
		destination[i] = filepath.Join(packDir, name)
		f, size, err := openRegularPackFile(source[i])
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil || size > maxBytes {
			return errMaterialize
		}
		maxBytes -= size
		sizes[i] = size
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range destination {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := os.Lstat(destination[i])
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errVerification
		}
		same, err := sameSealedPackBytes(ctx, source[i], destination[i], sizes[i])
		if err != nil {
			return err
		}
		if !same {
			return errVerification
		}
		present[i] = true
	}
	if present[1] && !present[0] {
		return errVerification
	}
	// Only a new pack may create another undiscoverable name. A verified
	// existing pair or a matching retained pack can be reused at the limit.
	if !present[0] {
		if err := checkUndiscoverablePackBudget(ctx, packDir); err != nil {
			return err
		}
	}
	if err := verify(ctx, source[0], source[1]); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errVerification
	}
	createdPack, complete := false, present[1]
	defer func() {
		// The lease is still held. A fixed number of custody checks and
		// one owned unlink may run even after the request is canceled.
		if createdPack && !complete {
			removeUnindexedOwnPack(source[0], destination[0], destination[1])
		}
	}()
	for i := range destination {
		if err := ctx.Err(); err != nil {
			return err
		}
		if present[i] {
			continue
		}
		if err := link(source[i], destination[i]); err != nil {
			// Another link may already have completed; never silently select
			// same-name bytes unless they are identical to the validated copy.
			if !errors.Is(err, os.ErrExist) {
				if stop := ctx.Err(); stop != nil {
					return errors.Join(errMaterialize, stop)
				}
				if fetchDiskFull(err) {
					return errors.Join(errMaterialize, errFetchPublishDiskFull)
				}
				return errMaterialize
			}
			same, err := sameSealedPackBytes(ctx, source[i], destination[i], sizes[i])
			if err != nil {
				return err
			}
			if !same {
				return errMaterialize
			}
		} else if i == 0 {
			createdPack = true
		}
		if i == 1 {
			complete = true
		}
	}
	// A filesystem operation can finish after cancellation. Do not admit this
	// attempt on an expired context, and do not unlink a validated path a
	// reader may already have opened.
	return ctx.Err()
}

const undiscoverablePackLimit = 4

var errRetainedUnindexedPackLimit = errors.New("retained unindexed pack files")
var errFetchPublishDiskFull = errors.New("review fetch volume lacks space to publish the verified pack pair")

// The caller holds the capability's fetch lease. Inert names can result from
// an interrupted promotion or a filesystem refusing deletion. Never age-sweep
// them. Refuse new objects when their count in this repository is exhausted.
func checkUndiscoverablePackBudget(ctx context.Context, packDir string) error {
	d, err := os.Open(packDir)
	if err != nil {
		return errMaterialize
	}
	defer d.Close()
	inert := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := d.ReadDir(32)
		if err != nil && !errors.Is(err, io.EOF) {
			return errMaterialize
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			stem, pack := strings.CutSuffix(entry.Name(), ".pack")
			hash, prefix := strings.CutPrefix(stem, "pack-")
			if !pack || !prefix || (!lowerHex(hash, 40) && !lowerHex(hash, 64)) || !entry.Type().IsRegular() {
				continue
			}
			if _, err := os.Lstat(filepath.Join(packDir, stem+".idx")); errors.Is(err, os.ErrNotExist) {
				inert++
				if inert >= undiscoverablePackLimit {
					return fmt.Errorf("%w: repository has %d %w", errMaterialize, inert, errRetainedUnindexedPackLimit)
				}
			} else if err != nil {
				return errMaterialize
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// Only a successfully created link, under the outer fetch lease, can enter
// here. No index has ever been published by this call on the rollback path.
// Do not rely on this cleanup for correctness: deletion can fail or not run.
func removeUnindexedOwnPack(source, destination, index string) {
	if _, err := os.Lstat(index); !errors.Is(err, os.ErrNotExist) {
		return
	}
	sealed, sourceErr := os.Lstat(source)
	published, destErr := os.Lstat(destination)
	if sourceErr == nil && destErr == nil && sealed.Mode().IsRegular() && published.Mode().IsRegular() &&
		os.SameFile(sealed, published) {
		_ = os.Remove(destination)
	}
}

func openRegularPackFile(path string) (*os.File, int64, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 {
		return nil, 0, errVerification
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, errVerification
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) || before.Size() != opened.Size() {
		f.Close()
		return nil, 0, errVerification
	}
	return f, opened.Size(), nil
}

type sealedPackReader struct {
	ctx context.Context
	r   io.Reader
}

func (r sealedPackReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func sameSealedPackBytes(ctx context.Context, leftPath, rightPath string, size int64) (bool, error) {
	left, leftSize, err := openRegularPackFile(leftPath)
	if err != nil {
		return false, ctx.Err()
	}
	defer left.Close()
	right, rightSize, err := openRegularPackFile(rightPath)
	if err != nil {
		return false, ctx.Err()
	}
	defer right.Close()
	if size != leftSize || size != rightSize {
		return false, ctx.Err()
	}
	l, r := make([]byte, 32<<10), make([]byte, 32<<10)
	for remaining := size; remaining > 0; {
		length := int(min(remaining, int64(len(l))))
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		_, leftErr := io.ReadFull(left, l[:length])
		_, rightErr := io.ReadFull(right, r[:length])
		if leftErr != nil || rightErr != nil || !bytes.Equal(l[:length], r[:length]) {
			return false, ctx.Err()
		}
		remaining -= int64(length)
	}
	err = ctx.Err()
	return err == nil, err
}

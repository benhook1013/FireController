package reviewworkspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type scratchFetchRunner func(ctx context.Context, directory, token string, args ...string) (string, scratchFetchCompletion, error)

const maxSealedFetchPackEntries = 512

var errFetchSealDiskFull = errors.New("review fetch volume lacks space for the independent sealed pack copy")

func sealedFetchSetupError(ctx context.Context, err error) error {
	if stopped := ctx.Err(); stopped != nil {
		return stopped
	}
	if fetchDiskFull(err) {
		return errFetchSealDiskFull
	}
	return errMaterialize
}

// provisionVerifiedFetchScratch combines the production scratch sequencer
// with its verifier and publisher.
// The caller must own the fetch gate and a frozen, private stable destination.
// Only the trusted Git executable sees the sealed view, using read-only argv.
// Scratch paths are not reused, and writer exit is not a publication witness.
func provisionVerifiedFetchScratch(ctx context.Context, p scratchFetchPlan, token string, run scratchFetchRunner, pins func(context.Context, string, string) error) error {
	if ctx == nil || run == nil || pins == nil || !filepath.IsAbs(p.packDir) || p.packDir != filepath.Clean(p.packDir) {
		return errInput
	}
	if _, ok := ctx.Deadline(); !ok {
		return errInput
	}
	objects := filepath.Dir(p.packDir)
	stable := filepath.Dir(objects)
	if filepath.Base(p.packDir) != "pack" || filepath.Base(objects) != "objects" ||
		p.frozenObjects != "" && filepath.Clean(p.frozenObjects) != objects {
		return errConfiguration
	}
	if err := privateDirectory(stable, false); err != nil {
		return err
	}
	readOnly := func(ctx context.Context, directory, token string, args ...string) (string, error) {
		if token != "" {
			return "", errInput
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		value, completion, err := run(ctx, directory, "", args...)
		if ctx.Err() != nil || completion != scratchFetchCompleted || err != nil {
			return "", errors.Join(errMaterialize, ctx.Err())
		}
		return value, nil
	}
	check := func(ctx context.Context, directory, candidate, base string) error {
		return checkFetchObjectClosure(func(args ...string) (string, error) {
			return readOnly(ctx, directory, "", args...)
		}, directory, candidate, base)
	}
	verifyPair := func(ctx context.Context, pack, index string) error {
		return verifySealedSHA1PackWithOutput(ctx, pack, index, p.maxPackBytes, readOnly)
	}
	return provisionFetchScratch(ctx, p, token, scratchFetchSteps{
		run: run,
		seal: func(ctx context.Context, packRoot *os.Root, sealed string) ([]scratchPackPair, error) {
			pairs, view, err := sealScratchFetchView(ctx, packRoot, sealed, p.frozenObjects, p.maxPackBytes, verifyPair)
			if err != nil {
				return nil, err
			}
			// The closed copies plus the frozen stable alternate must cover
			// both requested commits and all reachable objects. The mutable
			// scratch repository and its loose objects are not an alternate.
			if err := check(ctx, view, p.candidateSHA, p.baseSHA); err != nil {
				return nil, err
			}
			return pairs, nil
		},
		publish:    publishSealedPack,
		verifyPair: verifyPair,
		verifyExact: func(ctx context.Context, candidate, base string) error {
			return check(ctx, stable, candidate, base)
		},
		updatePins: pins,
	})
}

func sealScratchFetchView(ctx context.Context, packRoot *os.Root, sealed, frozenObjects string, budget int64, verify func(context.Context, string, string) error) ([]scratchPackPair, string, error) {
	if packRoot == nil {
		return nil, "", errVerification
	}
	// Enumeration and every pack open use the directory pinned before Git ran.
	stems, err := scratchFetchPackStems(ctx, packRoot)
	if err != nil {
		return nil, "", err
	}
	view := filepath.Join(sealed, "sealed.git")
	viewPackDir := filepath.Join(view, "objects", "pack")
	for _, path := range []string{viewPackDir, filepath.Join(view, "objects", "info"), filepath.Join(view, "refs")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, "", sealedFetchSetupError(ctx, err)
		}
	}
	// Lay out a neutral bare view without starting any initializer with
	// access to the copied data. No scratch config, refs, or metadata crosses.
	for name, value := range map[string]string{"HEAD": "ref: refs/heads/sealed\n", "config": "[core]\n\tbare = true\n\trepositoryformatversion = 0\n"} {
		if err := os.WriteFile(filepath.Join(view, name), []byte(value), 0o600); err != nil {
			return nil, "", sealedFetchSetupError(ctx, err)
		}
	}
	if frozenObjects != "" {
		if err := writeFetchScratchAlternate(view, frozenObjects); err != nil {
			return nil, "", sealedFetchSetupError(ctx, err)
		}
	}
	var pairs []scratchPackPair
	buf := make([]byte, 32<<10)
	for _, stem := range stems {
		pair := scratchPackPair{filepath.Join(sealed, stem+".pack"), filepath.Join(sealed, stem+".idx")}
		for _, target := range []string{pair.pack, pair.index} {
			name := filepath.Base(target)
			n, err := copyScratchFetchPack(ctx, packRoot, name, target, budget, buf)
			if err != nil {
				return nil, "", err
			}
			budget -= n
		}
		if err := verify(ctx, pair.pack, pair.index); err != nil {
			return nil, "", err
		}
		// Both paths point to the same closed private bytes just verified.
		// There is no fallback that would expose a mutable source path.
		for _, target := range []string{pair.pack, pair.index} {
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
			if err := os.Link(target, filepath.Join(viewPackDir, filepath.Base(target))); err != nil {
				return nil, "", sealedFetchSetupError(ctx, err)
			}
		}
		pairs = append(pairs, pair)
	}
	return pairs, view, nil
}

func scratchFetchPackStems(ctx context.Context, root *os.Root) ([]string, error) {
	d, err := root.Open(".")
	if err != nil {
		return nil, errVerification
	}
	defer d.Close()
	kinds := make(map[string]uint8)
	for total := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := d.ReadDir(32)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, errVerification
		}
		total += len(entries)
		if total > maxSealedFetchPackEntries {
			return nil, errMaterialize
		}
		for _, entry := range entries {
			name := entry.Name()
			suffix := filepath.Ext(name)
			if suffix != ".pack" && suffix != ".idx" {
				continue
			}
			stem := strings.TrimSuffix(name, suffix)
			if !strings.HasPrefix(stem, "pack-") || !lowerHex(strings.TrimPrefix(stem, "pack-"), 40) || !entry.Type().IsRegular() {
				return nil, errVerification
			}
			bit := uint8(1)
			if suffix == ".idx" {
				bit = 2
			}
			kinds[stem] |= bit
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	stems := make([]string, 0, len(kinds))
	for stem, kind := range kinds {
		if kind != 3 {
			return nil, errVerification
		}
		stems = append(stems, stem)
	}
	sort.Strings(stems)
	return stems, nil
}

func copyScratchFetchPack(ctx context.Context, root *os.Root, path, target string, budget int64, buf []byte) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 {
		return 0, errVerification
	}
	if info.Size() > budget {
		return 0, errMaterialize
	}
	in, err := root.OpenFile(path, scratchPackReadFlags, 0)
	if err != nil {
		return 0, errVerification
	}
	defer in.Close()
	stat, err := in.Stat()
	if err != nil || !stat.Mode().IsRegular() || !os.SameFile(info, stat) || stat.Size() != info.Size() {
		return 0, errVerification
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, sealedFetchSetupError(ctx, err)
	}
	reader := sealedPackReader{ctx, in}
	writer := sealedPackDestination{Writer: out}
	n, copyErr := io.CopyBuffer(&writer, io.LimitReader(reader, stat.Size()), buf)
	var extra [1]byte
	var tailErr error
	if copyErr == nil && n == stat.Size() {
		_, tailErr = reader.Read(extra[:])
	}
	closeErr := out.Close()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if fetchDiskFull(writer.err) || fetchDiskFull(closeErr) {
		return 0, errFetchSealDiskFull
	}
	if writer.err != nil || closeErr != nil {
		return 0, errMaterialize
	}
	if copyErr != nil || !errors.Is(tailErr, io.EOF) || n != stat.Size() {
		return 0, errVerification
	}
	return n, nil
}

// Keep write errors distinct from source errors returned by io.CopyBuffer.
type sealedPackDestination struct {
	io.Writer
	err error
}

func (w *sealedPackDestination) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

package reviewworkspace

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// verifySealedSHA1Pack checks one immutable private pack/index pair within the
// caller's existing byte/time limits. It is not a combined pinned-tree closure
// witness. The owner must keep all paths out of writer reach and apply separate
// ownership, bounded subprocess disposal and platform qualification before use.
func (m *Manager) verifySealedSHA1Pack(ctx context.Context, pack, index string, maxBytes int64) error {
	if m == nil {
		return errInput
	}
	return verifySealedSHA1PackWithOutput(ctx, pack, index, maxBytes, m.fetchOutput)
}

func verifySealedSHA1PackWithOutput(ctx context.Context, pack, index string, maxBytes int64, output func(context.Context, string, string, ...string) (string, error)) error {
	if output == nil || ctx == nil || maxBytes <= 0 || !filepath.IsAbs(pack) || !filepath.IsAbs(index) ||
		filepath.Clean(pack) != pack || filepath.Clean(index) != index || filepath.Dir(pack) != filepath.Dir(index) {
		return errInput
	}
	if _, ok := ctx.Deadline(); !ok {
		return errInput
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	packName := filepath.Base(pack)
	stem, packSuffix := strings.CutSuffix(packName, ".pack")
	id, packPrefix := strings.CutPrefix(stem, "pack-")
	if !packSuffix || !packPrefix || !lowerHex(id, 2*sha1.Size) || filepath.Base(index) != stem+".idx" {
		return errInput
	}
	digest, err := hex.DecodeString(id)
	if err != nil {
		return errInput
	}
	if err := verifyPackEnvelope(ctx, pack, index, digest, maxBytes); err != nil {
		return err
	}

	// Explicitly suppress ambient repository discovery. index-pack can read
	// the explicit pack and its adjacent index without a repository or its
	// object database. An existing directory at this path is out of contract.
	noRepository := filepath.Join(filepath.Dir(pack), ".no-object-database")
	if _, err := os.Lstat(noRepository); !errors.Is(err, os.ErrNotExist) {
		return errVerification
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Invoke the verification builtin directly so the runner owns the process
	// doing the work. The verify-pack wrapper starts this as a child, and its
	// object-format option is not available in older Git. The absolute pack
	// path cannot be read as an option; index-pack derives the matched index.
	if _, err := output(ctx, filepath.Dir(pack), "", "--git-dir="+noRepository, "-c", "pack.writeReverseIndex=false", "index-pack", "--verify", "--object-format=sha1", pack); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errVerification
	}
	return ctx.Err()
}

func verifyPackEnvelope(ctx context.Context, pack, index string, digest []byte, maxBytes int64) error {
	p, packSize, err := openRegularPackFile(pack)
	if err != nil {
		return err
	}
	defer p.Close()
	i, indexSize, err := openRegularPackFile(index)
	if err != nil {
		return err
	}
	defer i.Close()

	const (
		packHeaderSize = 12
		indexFanoutEnd = 8 + 256*4
		indexTrailer   = 2 * sha1.Size
		indexRecord    = sha1.Size + 4 + 4
	)
	if packSize > maxBytes || indexSize > maxBytes-packSize || packSize < packHeaderSize+sha1.Size || indexSize < indexFanoutEnd+indexTrailer {
		return errVerification
	}
	var phead [packHeaderSize]byte
	var ihead [indexFanoutEnd]byte
	if _, err := p.ReadAt(phead[:], 0); err != nil {
		return errVerification
	}
	if _, err := i.ReadAt(ihead[:], 0); err != nil {
		return errVerification
	}
	packVersion := binary.BigEndian.Uint32(phead[4:])
	if string(phead[:4]) != "PACK" || (packVersion != 2 && packVersion != 3) ||
		!bytes.Equal(ihead[:4], []byte{0xff, 't', 'O', 'c'}) || binary.BigEndian.Uint32(ihead[4:]) != 2 {
		return errVerification
	}
	var previous uint32
	for n := 8; n < len(ihead); n += 4 {
		count := binary.BigEndian.Uint32(ihead[n:])
		if count < previous {
			return errVerification
		}
		previous = count
	}
	if previous != binary.BigEndian.Uint32(phead[8:]) {
		return errVerification
	}
	// Bound the v2 index size and large-offset table length. Git's structural
	// verification checks the offset entries and their references.
	extra := indexSize - indexFanoutEnd - indexTrailer - int64(previous)*indexRecord
	if extra < 0 || extra%8 != 0 || extra/8 > int64(previous) {
		return errVerification
	}
	var packEnd [sha1.Size]byte
	var idxEnd [indexTrailer]byte
	if _, err := p.ReadAt(packEnd[:], packSize-sha1.Size); err != nil || !bytes.Equal(packEnd[:], digest) {
		return errVerification
	}
	if _, err := i.ReadAt(idxEnd[:], indexSize-indexTrailer); err != nil || !bytes.Equal(idxEnd[:sha1.Size], digest) {
		return errVerification
	}
	buffer := make([]byte, 32<<10)
	if err := verifyPackFileDigest(ctx, p, packSize-sha1.Size, digest, buffer); err != nil {
		return err
	}
	return verifyPackFileDigest(ctx, i, indexSize-sha1.Size, idxEnd[sha1.Size:], buffer)
}

// Git's use of SHA-1 here binds the canonical object-format identity; a byte
// digest alone does not replace Git's parsing and structural verification.
func verifyPackFileDigest(ctx context.Context, f *os.File, size int64, want, buffer []byte) error {
	hash := sha1.New()
	n, err := io.CopyBuffer(hash, io.LimitReader(sealedPackReader{ctx, f}, size), buffer)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || n != size || !bytes.Equal(hash.Sum(nil), want) {
		return errVerification
	}
	return nil
}

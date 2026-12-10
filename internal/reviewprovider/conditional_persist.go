package reviewprovider

import (
	"bufio"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The conditional cache is derived provider data, so a restart must not cost a
// cold refill of every ETag (about 2.1k charged requests on 8 Dec 2026). The
// snapshot only restores what a matching 304 may later confirm; it is never an
// authority on its own and is not part of the backup inventory. Any doubt about
// the file (version, credential, size, checksum) starts the cache empty.
const conditionalSnapshotVersion = 1

// Bounded above the in-memory byte cap plus per-entry framing.
const conditionalSnapshotMaxBytes = conditionalMaxBytes + conditionalMaxEntries*4096

// The header and each entry are separate gob values, so neither side buffers
// the whole snapshot: transient memory is one entry, not the sixteen MiB.
type conditionalSnapshot struct {
	Version    int
	Credential string
}

type conditionalSnapshotEntry struct {
	Key              string
	ETag             string
	Body             []byte
	BodyCRC          uint32
	Headers          http.Header
	Used             uint64
	ExpandedSize     int
	Compressed       bool
	FullTerminalPage bool
}

// The cache is scoped to one authenticated adapter, so the file is bound to a
// digest of the base URL and credential. Another token never reuses it.
func (g *GitHub) conditionalCredential() string {
	digest := sha256.Sum256([]byte("github-conditional-cache:v1\x00" + g.baseURL + "\x00" + g.token))
	return hex.EncodeToString(digest[:])
}

// LoadConditional restores a snapshot written by SaveConditional and remembers
// path for later saves. A missing or unusable file is not an error.
func (g *GitHub) LoadConditional(path string) int {
	g.cacheMu.Lock()
	g.cachePath = path
	g.cacheMu.Unlock()
	if g.token == "" {
		return 0
	}
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	decoder := gob.NewDecoder(bufio.NewReader(io.LimitReader(file, conditionalSnapshotMaxBytes)))
	var snapshot conditionalSnapshot
	if decoder.Decode(&snapshot) != nil || snapshot.Version != conditionalSnapshotVersion || snapshot.Credential != g.conditionalCredential() {
		return 0
	}
	var entries []conditionalSnapshotEntry
	for len(entries) < conditionalMaxEntries {
		var entry conditionalSnapshotEntry
		if err = decoder.Decode(&entry); err == io.EOF {
			break
		}
		if err != nil {
			return 0
		}
		entries = append(entries, entry)
	}
	// Most recently used entries are admitted first so the same caps evict
	// the oldest, exactly as live insertion would.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Used > entries[j].Used })
	prefix := strings.TrimRight(g.baseURL, "/") + "/"
	cache := make(map[string]conditionalEntry, len(entries))
	bytes := 0
	for _, s := range entries {
		if len(cache) >= conditionalMaxEntries || !strings.HasPrefix(s.Key, prefix) || s.ETag == "" || len(s.ETag) > 1024 || strings.ContainsAny(s.ETag, "\r\n") || s.Body == nil || crc32.ChecksumIEEE(s.Body) != s.BodyCRC || s.ExpandedSize < 0 || s.ExpandedSize > githubMaxBody || (!s.Compressed && len(s.Body) != s.ExpandedSize) {
			continue
		}
		if _, dup := cache[s.Key]; dup {
			continue
		}
		entry := conditionalEntry{etag: s.ETag, body: s.Body, headers: s.Headers, used: s.Used, expandedSize: s.ExpandedSize, compressed: s.Compressed, fullTerminalPage: s.FullTerminalPage}
		if entry.headers == nil {
			entry.headers = http.Header{}
		}
		size := conditionalSize(entry) + len(s.Key)
		if bytes+size > conditionalMaxBytes {
			continue
		}
		cache[s.Key] = entry
		bytes += size
	}
	g.cacheMu.Lock()
	defer g.cacheMu.Unlock()
	// Loading happens before any provider read; a live cache is never replaced.
	if len(g.cache) > 0 {
		return 0
	}
	for _, entry := range cache {
		g.cacheClock = max(g.cacheClock, entry.used)
	}
	g.cache, g.cacheBytes = cache, bytes
	return len(g.cache)
}

// SaveConditional atomically replaces the snapshot at the loaded path. Entries
// are copied under the lock without copying bodies (stored bodies and header
// maps are never mutated in place), then streamed to disk outside it.
func (g *GitHub) SaveConditional() error {
	g.cacheMu.Lock()
	path := g.cachePath
	if path == "" || g.token == "" {
		g.cacheMu.Unlock()
		return nil
	}
	entries := make([]conditionalSnapshotEntry, 0, len(g.cache))
	for key, entry := range g.cache {
		if entry.body == nil {
			continue
		}
		entries = append(entries, conditionalSnapshotEntry{Key: key, ETag: entry.etag, Body: entry.body, Headers: entry.headers, Used: entry.used, ExpandedSize: entry.expandedSize, Compressed: entry.compressed, FullTerminalPage: entry.fullTerminalPage})
	}
	g.cacheMu.Unlock()
	for i := range entries {
		entries[i].BodyCRC = crc32.ChecksumIEEE(entries[i].Body)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".conditional-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	writer := bufio.NewWriter(temp)
	encoder := gob.NewEncoder(writer)
	err = encoder.Encode(conditionalSnapshot{Version: conditionalSnapshotVersion, Credential: g.conditionalCredential()})
	for i := 0; err == nil && i < len(entries); i++ {
		err = encoder.Encode(&entries[i])
	}
	if err == nil {
		err = writer.Flush()
	}
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.Join(errors.New("conditional cache snapshot write failed"), err)
	}
	return os.Rename(temp.Name(), path)
}

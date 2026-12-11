// Package store is the storage mirror's content-addressed blob store.
//
// Blobs live at blobs/sha256/<2 hex>/<hash> below the store directory; a
// per-source journal (index.go) maps keys to blobs. A download streams into a
// temp file under tmp/ (concurrent readers follow it through
// Writer.OpenReader), which is fsynced and renamed to its content address
// before the index record naming it is written, so no entry ever exists
// without a complete blob. Retention (retention.go) bounds the bytes held.
//
// All file I/O below the store directory goes through an *os.Root, and every
// path is built only from a validated hex hash or a validated source name.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Kind tells how a key behaves on a second commit.
type Kind uint8

const (
	// KindArtifact is immutable: the first commit of a key wins.
	KindArtifact Kind = iota
	// KindMeta is replaceable: a later commit replaces the entry. Meta
	// entries are never evicted.
	KindMeta
)

// Origin records why an entry was fetched; retention evicts prefill entries
// last.
type Origin uint8

const (
	OriginOnDemand Origin = iota
	OriginPrefill
	OriginSync
)

// Retention is the portal's retention setting for the mirror.
type Retention struct {
	Mode     string // "keep" | "lru"; anything else behaves as "keep"
	MaxBytes int64  // 0 = none
}

// Entry is one indexed key of a source.
type Entry struct {
	Source, Key, SHA256   string
	Size                  int64
	Kind                  Kind
	Origin                Origin
	FetchedAt, LastAccess time.Time
	Meta                  map[string]string // e.g. content-type, etag
	// Unverified: the content was not checked against a published hash; its
	// SHA256 is only what the store computed.
	Unverified bool
}

// Usage is the per-source disk usage, counting each entry's size.
type Usage struct {
	Entries             int
	Bytes, PrefillBytes int64
}

var (
	// ErrSpaceExhausted: the write does not fit the effective limit (under
	// lru: not even after evicting every evictable entry).
	ErrSpaceExhausted = errors.New("mirror store: space exhausted")
	// ErrIntegrity: the written bytes do not match the expected SHA-256.
	ErrIntegrity = errors.New("mirror store: integrity check failed")
	// ErrNotFound: no such entry.
	ErrNotFound = errors.New("mirror store: entry not found")

	errClosed      = errors.New("mirror store: closed")
	errInvalidName = errors.New("mirror store: invalid source, key or hash")
	errWriterDone  = errors.New("mirror store: writer already finished")
)

// Options configure a Store.
type Options struct {
	// Retention returns the current portal setting; it is read on every
	// reservation that crosses the limit, under the store lock, so it must
	// not call back into the store. Nil means keep without a limit.
	Retention func() Retention
	// LocalMax is the agent-local cap (mirror_max_bytes); 0 = none.
	LocalMax int64
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger receives the store's warnings; nil means slog.Default().
	Logger *slog.Logger
}

const (
	blobDir  = "blobs/sha256"
	tmpDir   = "tmp"
	indexDir = "index"
)

// Store is the content-addressed mirror store. It is safe for concurrent use.
type Store struct {
	root *os.Root
	opts Options

	mu        sync.Mutex
	closed    bool
	sources   map[string]*sourceIndex
	blobs     map[string]*blobRef // by hash
	blobBytes int64               // sum of the sizes of all blobs on disk
	reserved  int64               // bytes reserved by unfinished writers
	pins      map[string]int      // open Blobs per hash; a pinned blob's entries are never evicted
	skipped   int                 // corrupt journal records skipped by Open
	// exhausted latches a reservation refused for lack of space, under the
	// limit exhaustedAt; SpaceExhausted clears it.
	exhausted   bool
	exhaustedAt int64
}

// blobRef counts the entries (across all sources) naming one blob.
type blobRef struct {
	size int64
	refs int
}

// Open opens (creating it if needed) the store in dir and recovers it: tmp/
// is emptied, entries whose blob is missing are dropped and blobs without an
// entry are deleted.
func Open(dir string, o Options) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Store{
		root:    root,
		opts:    o,
		sources: map[string]*sourceIndex{},
		blobs:   map[string]*blobRef{},
		pins:    map[string]int{},
	}
	if err := s.recover(); err != nil {
		s.closeJournals()
		_ = root.Close()
		return nil, err
	}
	return s, nil
}

// recover brings the on-disk state in line with the invariants. The index is
// the authority: blobs are checked against it, never adopted into it.
func (s *Store) recover() error {
	if err := s.root.RemoveAll(tmpDir); err != nil {
		return err
	}
	for _, d := range []string{tmpDir, indexDir, blobDir} {
		if err := s.root.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := s.loadIndexes(); err != nil {
		return err
	}
	s.dropMissingBlobs()
	if err := s.removeOrphanBlobs(); err != nil {
		return err
	}
	for _, src := range s.sources {
		if err := s.compact(src); err != nil {
			return err
		}
	}
	return nil
}

// dropMissingBlobs drops every entry whose blob is not a regular file of the
// entry's size, and builds the blob reference counts from the rest.
func (s *Store) dropMissingBlobs() {
	present := map[string]int64{} // hash → size on disk, -1 = unusable
	for _, src := range s.sources {
		for key, e := range src.entries {
			size, seen := present[e.SHA256]
			if !seen {
				size = s.blobSizeOnDisk(e.SHA256)
				present[e.SHA256] = size
			}
			if size < 0 || size != e.Size {
				delete(src.entries, key)
				continue
			}
			s.refBlob(e.SHA256, size)
		}
	}
}

// blobSizeOnDisk is the size of the blob of hash when it is a regular file,
// -1 otherwise.
func (s *Store) blobSizeOnDisk(hash string) int64 {
	fi, err := s.root.Lstat(blobPath(hash))
	if err != nil || !fi.Mode().IsRegular() {
		return -1
	}
	return fi.Size()
}

// refBlob counts one more entry on the blob of hash, registering the blob
// (of size) on its first reference.
func (s *Store) refBlob(hash string, size int64) {
	if b := s.blobs[hash]; b != nil {
		b.refs++
		return
	}
	s.blobs[hash] = &blobRef{size: size, refs: 1}
	s.blobBytes += size
}

// removeOrphanBlobs deletes everything under blobs/sha256 that is not the
// blob of an entry.
func (s *Store) removeOrphanBlobs() error {
	subdirs, err := readDir(s.root, blobDir)
	if err != nil {
		return err
	}
	for _, d := range subdirs {
		sub := blobDir + "/" + d.Name()
		if !d.IsDir() || len(d.Name()) != 2 || !isLowerHex(d.Name()) {
			if err := s.root.RemoveAll(sub); err != nil {
				return err
			}
			continue
		}
		if err := s.removeOrphansIn(sub, d.Name()); err != nil {
			return err
		}
	}
	return nil
}

// removeOrphansIn deletes the files of the blob shard sub (named prefix)
// that are not the blob of an entry.
func (s *Store) removeOrphansIn(sub, prefix string) error {
	files, err := readDir(s.root, sub)
	if err != nil {
		return err
	}
	for _, f := range files {
		name := f.Name()
		if f.Type().IsRegular() && validHash(name) && name[:2] == prefix && s.blobs[name] != nil {
			continue
		}
		if err := s.root.RemoveAll(sub + "/" + name); err != nil {
			return err
		}
	}
	return nil
}

// Lookup returns the entry for key in source.
func (s *Store) Lookup(source, key string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[source]
	if src == nil {
		return Entry{}, false
	}
	e := src.entries[key]
	if e == nil {
		return Entry{}, false
	}
	return e.clone(), true
}

// ValidKeyText reports whether s is valid UTF-8 without a control character
// (unicode.IsControl): the gateway's rule for a cache key it lists or
// deletes. The adapters refuse a request path that breaks it, and List
// skips a stored key that does.
func ValidKeyText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// Limits of List: the page size (0 = defaultListLimit) and the longest key
// returned; longer keys, and keys that are not ValidKeyText, are skipped but
// counted in matched.
const (
	defaultListLimit = 100
	maxListLimit     = 200
	maxListKeyBytes  = 1024
)

// List returns the entries of source whose key starts with prefix and sorts
// after after (byte order), at most limit of them (1..200, 0 = 100), ordered
// by key. next is the last returned key when more entries match, else "".
// matched counts every entry matching prefix (whatever after is), including
// keys over 1024 bytes and keys that are not ValidKeyText, which are never
// returned. An unknown source lists nothing.
func (s *Store) List(source, prefix, after string, limit int) (entries []Entry, next string, matched int) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[source]
	if src == nil {
		return nil, "", 0
	}
	// Keep only the limit+1 smallest candidates (sorted insertion into a
	// bounded window), so a page costs O(matches * log limit), not a sort of
	// every match.
	hits := make([]*Entry, 0, limit+1)
	for key, e := range src.entries {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		matched++
		if key <= after || len(key) > maxListKeyBytes || !ValidKeyText(key) {
			continue
		}
		i, _ := slices.BinarySearchFunc(hits, key, func(h *Entry, k string) int { return strings.Compare(h.Key, k) })
		if i > limit {
			continue
		}
		hits = slices.Insert(hits, i, e)
		if len(hits) > limit+1 {
			hits = hits[:limit+1]
		}
	}
	more := len(hits) > limit
	if more {
		hits = hits[:limit]
	}
	entries = make([]Entry, len(hits))
	for i, e := range hits {
		entries[i] = e.clone()
	}
	if more {
		next = entries[len(entries)-1].Key
	}
	return entries, next, matched
}

// maxFindLimit bounds Find's result.
const maxFindLimit = 4096

// Find returns the entries of source whose key starts with prefix and ends
// with suffix, sorted by key, at most limit of them (clamped to 1..4096).
// Keys that are not ValidKeyText or over 1024 bytes are skipped, as List
// does. An unknown source finds nothing.
func (s *Store) Find(source, prefix, suffix string, limit int) []Entry {
	limit = max(1, min(limit, maxFindLimit))
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[source]
	if src == nil {
		return nil
	}
	var keys []string
	for key := range src.entries {
		if strings.HasPrefix(key, prefix) && strings.HasSuffix(key, suffix) && len(key) <= maxListKeyBytes && ValidKeyText(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	keys = keys[:min(len(keys), limit)]
	out := make([]Entry, len(keys))
	for i, k := range keys {
		out[i] = src.entries[k].clone()
	}
	return out
}

// Blob is an open blob. While it is open, retention never evicts the entries
// naming it; Close releases that pin.
type Blob struct {
	*os.File
	s    *Store
	sum  string
	once sync.Once
}

// Close closes the file and releases the eviction pin. Only the first call
// does anything; later calls return nil.
func (b *Blob) Close() error {
	var err error
	b.once.Do(func() {
		err = b.File.Close()
		b.s.unpin(b.sum)
	})
	return err
}

// OpenBlob opens the blob of e for reading and touches the entry's
// LastAccess. The entry must still name that blob. The caller must Close the
// returned Blob; until then retention never evicts the entry.
func (s *Store) OpenBlob(e Entry) (*Blob, error) {
	if !validSource(e.Source) || !validHash(e.SHA256) {
		return nil, errInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errClosed
	}
	src := s.sources[e.Source]
	if src == nil {
		return nil, ErrNotFound
	}
	cur := src.entries[e.Key]
	if cur == nil || cur.SHA256 != e.SHA256 {
		return nil, ErrNotFound
	}
	f, err := openRegular(s.root, blobPath(cur.SHA256))
	if err != nil {
		return nil, err
	}
	s.pins[cur.SHA256]++
	cur.LastAccess = s.opts.Now()
	src.dirty = true
	return &Blob{File: f, s: s, sum: cur.SHA256}, nil
}

// Begin starts writing the content for key in source into a temp file.
func (s *Store) Begin(source, key string, kind Kind) (*Writer, error) {
	if !validSource(source) || key == "" || kind > KindMeta {
		return nil, errInvalidName
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	name := tmpDir + "/" + hex.EncodeToString(rnd[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errClosed
	}
	f, err := s.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	return &Writer{
		s: s, source: source, key: key, kind: kind,
		name: name,
		f:    f, h: sha256.New(),
	}, nil
}

// Writer streams one download into the store. Commit or Abort finishes it;
// Abort after Commit is a no-op, so callers may defer it.
type Writer struct {
	s           *Store
	source, key string
	kind        Kind
	name        string // root-relative temp file path
	mu          sync.Mutex
	f           *os.File
	h           hash.Hash
	n, reserved int64
	done        bool
}

// Write appends p to the temp file, reserving space against the effective
// limit first. Under keep, or under lru when eviction cannot make room, it
// fails with ErrSpaceExhausted.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return 0, errWriterDone
	}
	// Content that turns out to be stored already (deduplicated at Commit)
	// still reserves its full size while it streams: the hash is known only
	// at the end.
	if err := w.reserveLocked(w.n + int64(len(p))); err != nil {
		return 0, err
	}
	n, err := w.f.Write(p)
	w.h.Write(p[:n])
	w.n += int64(n)
	return n, err
}

// Expect reserves room for a download of size bytes up front, so a write
// that cannot fit fails before any byte is fetched. Under lru it evicts what
// is needed, and nothing when even full eviction would not make room; the
// error is then ErrSpaceExhausted. Writes up to size need no further
// reservation.
func (w *Writer) Expect(size int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return errWriterDone
	}
	return w.reserveLocked(size)
}

// reserveLocked grows the writer's reservation to total bytes. Called with
// w.mu held.
func (w *Writer) reserveLocked(total int64) error {
	need := total - w.reserved
	if need <= 0 {
		return nil
	}
	if err := w.s.reserve(need); err != nil {
		return err
	}
	w.reserved += need
	return nil
}

// OpenReader opens the temp file for reading, so a concurrent reader can
// follow the download while it grows. Readers must use it rather than open
// the file by path: it opens through the store's os.Root, which on Windows
// shares delete access, so Commit can still rename the file and Abort remove
// it. The reader keeps its bytes after Commit or Abort.
func (w *Writer) OpenReader() (*os.File, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return nil, errWriterDone
	}
	return w.s.root.Open(w.name)
}

// Commit verifies the content against expectSHA256 (skipped when empty),
// moves it to its content address and indexes it. A mismatch gives
// ErrIntegrity and leaves neither an entry nor the temp file. A second commit
// of a KindArtifact key keeps and returns the first entry.
func (w *Writer) Commit(meta map[string]string, origin Origin, expectSHA256 string) (Entry, error) {
	return w.finish(meta, origin, expectSHA256, false)
}

// CommitUnverified indexes the content without any expected hash and marks
// the entry Unverified (see Store.MarkVerified).
func (w *Writer) CommitUnverified(meta map[string]string, origin Origin) (Entry, error) {
	return w.finish(meta, origin, "", true)
}

// CommitUnverifiedExpect is CommitUnverified that also verifies the content
// against expectSHA256 first (ErrIntegrity on a mismatch), for content whose
// hash only a peer stated.
func (w *Writer) CommitUnverifiedExpect(meta map[string]string, origin Origin, expectSHA256 string) (Entry, error) {
	return w.finish(meta, origin, expectSHA256, true)
}

func (w *Writer) finish(meta map[string]string, origin Origin, expectSHA256 string, unverified bool) (Entry, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return Entry{}, errWriterDone
	}
	w.done = true
	err := w.f.Sync()
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	if err == nil && origin > OriginSync {
		err = errInvalidName
	}
	sum := hex.EncodeToString(w.h.Sum(nil))
	if err == nil && expectSHA256 != "" && !strings.EqualFold(expectSHA256, sum) {
		err = ErrIntegrity
	}
	if err != nil {
		w.s.discard(w)
		return Entry{}, err
	}
	return w.s.commit(w, sum, meta, origin, unverified)
}

// Abort discards the temp file and releases the writer's reservation.
func (w *Writer) Abort() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return
	}
	w.done = true
	_ = w.f.Close()
	w.s.discard(w)
}

// discard removes w's temp file and releases its reservation.
func (s *Store) discard(w *Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved -= w.reserved
	w.reserved = 0
	_ = s.root.Remove(w.name)
}

func (s *Store) commit(w *Writer, sum string, meta map[string]string, origin Origin, unverified bool) (Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved -= w.reserved
	w.reserved = 0
	if s.closed {
		_ = s.root.Remove(w.name)
		return Entry{}, errClosed
	}
	src := s.source(w.source)
	old := src.entries[w.key]
	if old != nil && old.Kind == KindArtifact {
		_ = s.root.Remove(w.name)
		return old.clone(), nil
	}
	if b := s.blobs[sum]; b != nil {
		_ = s.root.Remove(w.name)
		b.refs++
	} else {
		dst := blobPath(sum)
		shard := blobDir + "/" + sum[:2]
		_, statErr := s.root.Lstat(shard)
		if err := s.root.MkdirAll(shard, 0o700); err != nil {
			_ = s.root.Remove(w.name)
			return Entry{}, err
		}
		if errors.Is(statErr, fs.ErrNotExist) {
			syncDir(s.root, blobDir) // make the new shard directory durable
		}
		if err := s.root.Rename(w.name, dst); err != nil {
			_ = s.root.Remove(w.name)
			return Entry{}, err
		}
		syncDir(s.root, shard)
		s.blobs[sum] = &blobRef{size: w.n, refs: 1}
		s.blobBytes += w.n
	}
	now := s.opts.Now()
	e := &Entry{
		Source: w.source, Key: w.key, SHA256: sum, Size: w.n,
		Kind: w.kind, Origin: origin, FetchedAt: now, LastAccess: now,
		Meta: maps.Clone(meta), Unverified: unverified,
	}
	if err := s.appendRecords(src, putRecord(e)); err != nil {
		s.unref(sum)
		return Entry{}, err
	}
	if old != nil {
		s.unref(old.SHA256)
	}
	src.entries[w.key] = e
	return e.clone(), nil
}

// Delete removes every entry of source whose key starts with keyPrefix ("" =
// the whole source) and returns how many entries and bytes it removed.
func (s *Store) Delete(source, keyPrefix string) (entries int, bytes int64, err error) {
	if !validSource(source) {
		return 0, 0, errInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, 0, errClosed
	}
	src := s.sources[source]
	if src == nil {
		return 0, 0, nil
	}
	var victims []*Entry
	for key, e := range src.entries {
		if strings.HasPrefix(key, keyPrefix) {
			victims = append(victims, e)
		}
	}
	if err := s.removeEntries(src, victims); err != nil {
		return 0, 0, err
	}
	for _, e := range victims {
		bytes += e.Size
	}
	if bytes > 0 {
		s.exhausted = false
	}
	return len(victims), bytes, nil
}

// SpaceExhausted reports whether the store refused a write for lack of space
// (ErrSpaceExhausted) and no room was made since: a delete that freed bytes,
// or a larger or removed limit, clears it. A later write that still fits
// does not: the store stays full for anything larger.
func (s *Store) SpaceExhausted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exhausted {
		return false
	}
	if lim, _ := s.limit(); lim == 0 || lim > s.exhaustedAt {
		s.exhausted = false
	}
	return s.exhausted
}

// MarkPrefill upgrades an on-demand entry to prefill; an entry of another
// origin (prefill, sync) is left as it is. The check and the change are one
// step under the store's lock.
func (s *Store) MarkPrefill(source, key string) error {
	return s.markOrigin(source, key, OriginPrefill, func(cur Origin) bool { return cur == OriginOnDemand })
}

// markOrigin sets the origin of key to o when change accepts its current
// origin.
func (s *Store) markOrigin(source, key string, o Origin, change func(Origin) bool) error {
	if !validSource(source) || o > OriginSync {
		return errInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	src := s.sources[source]
	if src == nil || src.entries[key] == nil {
		return ErrNotFound
	}
	e := src.entries[key]
	if e.Origin == o || !change(e.Origin) {
		return nil
	}
	up := e.clone()
	up.Origin = o
	if err := s.appendRecords(src, putRecord(&up)); err != nil {
		return err
	}
	e.Origin = o
	return nil
}

// MarkVerified clears the Unverified flag of an existing entry, but only
// while the entry still has content expectSHA256 (the hash the caller
// compared); an absent key or a different content (the key was removed and
// committed anew meanwhile) is ErrNotFound and changes nothing.
func (s *Store) MarkVerified(source, key, expectSHA256 string) error {
	if !validSource(source) {
		return errInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	src := s.sources[source]
	if src == nil || src.entries[key] == nil || src.entries[key].SHA256 != expectSHA256 {
		return ErrNotFound
	}
	e := src.entries[key]
	if !e.Unverified {
		return nil
	}
	up := e.clone()
	up.Unverified = false
	if err := s.appendRecords(src, putRecord(&up)); err != nil {
		return err
	}
	e.Unverified = false
	return nil
}

// Remove deletes exactly one entry (no prefix match) and reports whether it
// existed and the size of the entry it removed.
func (s *Store) Remove(source, key string) (removed bool, size int64, err error) {
	if !validSource(source) {
		return false, 0, errInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, 0, errClosed
	}
	src := s.sources[source]
	if src == nil || src.entries[key] == nil {
		return false, 0, nil
	}
	e := src.entries[key]
	if err := s.removeEntries(src, []*Entry{e}); err != nil {
		return false, 0, err
	}
	if e.Size > 0 {
		s.exhausted = false
	}
	return true, e.Size, nil
}

// TotalBytes returns the bytes of the stored blobs: each blob once, however
// many entries of however many sources share it. The cap applies to it.
func (s *Store) TotalBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blobBytes
}

// Usage returns the disk usage per source.
func (s *Store) Usage() map[string]Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Usage, len(s.sources))
	for name, src := range s.sources {
		var u Usage
		for _, e := range src.entries {
			u.Entries++
			u.Bytes += e.Size
			if e.Origin == OriginPrefill {
				u.PrefillBytes += e.Size
			}
		}
		out[name] = u
	}
	return out
}

// Close flushes the batched LastAccess updates and closes the store.
// Unfinished writers keep their temp files; the next Open removes them.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	for _, src := range s.sources {
		if src.dirty || src.records != len(src.entries) {
			errs = append(errs, s.compact(src))
		}
	}
	s.closeJournals()
	errs = append(errs, s.root.Close())
	return errors.Join(errs...)
}

// unpin releases one Blob's pin on blob sum.
func (s *Store) unpin(sum string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pins[sum]--; s.pins[sum] <= 0 {
		delete(s.pins, sum)
	}
}

// unref drops one reference to a blob and deletes the blob with its last
// reference. Called with s.mu held.
func (s *Store) unref(sum string) {
	b := s.blobs[sum]
	if b == nil {
		return
	}
	if b.refs--; b.refs > 0 {
		return
	}
	delete(s.blobs, sum)
	s.blobBytes -= b.size
	_ = s.root.Remove(blobPath(sum))
}

// removeEntries journals the removal of victims from src, then drops them and
// their blob references. Called with s.mu held.
func (s *Store) removeEntries(src *sourceIndex, victims []*Entry) error {
	if len(victims) == 0 {
		return nil
	}
	recs := make([]record, len(victims))
	for i, e := range victims {
		recs[i] = record{Op: opDel, Key: e.Key}
	}
	if err := s.appendRecords(src, recs...); err != nil {
		return err
	}
	for _, e := range victims {
		delete(src.entries, e.Key)
		s.unref(e.SHA256)
	}
	return nil
}

func (e *Entry) clone() Entry {
	c := *e
	c.Meta = maps.Clone(e.Meta)
	return c
}

func blobPath(sum string) string { return blobDir + "/" + sum[:2] + "/" + sum }

func validHash(h string) bool { return len(h) == sha256.Size*2 && isLowerHex(h) }

func isLowerHex(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validSource matches ^[a-z0-9][a-z0-9-]{0,31}$, the wire rule for source
// names, which keeps them safe as index file names.
func validSource(name string) bool {
	if name == "" || len(name) > 32 || name[0] == '-' {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// openRegular opens name below root read-only, refusing symlinks and anything
// but a regular file, and checks that the opened descriptor is the file the
// Lstat saw.
func openRegular(root *os.Root, name string) (*os.File, error) {
	li, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	f, err := root.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		_ = f.Close()
		if err == nil {
			err = ErrNotFound
		}
		return nil, err
	}
	return f, nil
}

func readDir(root *os.Root, name string) ([]os.DirEntry, error) {
	d, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}

// syncDir makes a rename in name durable where the platform supports it
// (directory fsync fails on Windows, which is ignored).
func syncDir(root *os.Root, name string) {
	d, err := root.Open(name)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

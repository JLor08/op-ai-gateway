// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// MaxSnapshotEntries bounds the number of entries a snapshot may hold.
const MaxSnapshotEntries = 200000

// maxSnapshotEntries is the limit in force; a package var so a test can lower it.
var maxSnapshotEntries = MaxSnapshotEntries

// Snapshot entry types.
const (
	EntryFile    = "file"
	EntryDir     = "dir"
	EntrySymlink = "symlink"
)

// SnapshotEntry is one node of an installed tree. The package root itself is
// not an entry.
type SnapshotEntry struct {
	Path   string `json:"path"` // slash-separated, relative to the package root
	Type   string `json:"type"`
	Mode   uint32 `json:"mode"` // permission bits (fi.Mode().Perm()) after sealing
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Link   string `json:"link,omitempty"` // os.Readlink result, verbatim
}

// ErrSnapshotTooLarge: the tree holds more than MaxSnapshotEntries entries.
var ErrSnapshotTooLarge = errors.New("install: snapshot exceeds MaxSnapshotEntries")

// ErrInstalledLinkChanged: a recorded symlink is missing, is not a symlink any
// more, or points elsewhere. It joins the classes of ledger.go.
var ErrInstalledLinkChanged error = &verifyError{"an installed package link changed", "link changed"}

// hashFile hashes the regular file at path and returns the lowercase hex
// SHA-256 and the number of bytes read. A package var so a test can count calls.
var hashFile = func(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// hashCache remembers file hashes keyed by absolute path, valid while
// sameCachedFile (the same check the ledger's cache uses) holds. It has its
// own mutex, a leaf like the ledger's: no call is made while holding it.
type hashCache struct {
	mu sync.Mutex
	m  map[string]cacheEntry
}

func newHashCache() *hashCache { return &hashCache{m: map[string]cacheEntry{}} }

// lookup returns the cached hash for k when fi is still the file it was
// computed for.
func (c *hashCache) lookup(k string, fi os.FileInfo) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	e, ok := c.m[k]
	c.mu.Unlock()
	if !ok || !sameCachedFile(e.fi, fi) {
		return "", false
	}
	return e.sha, true
}

func (c *hashCache) store(k string, fi os.FileInfo, sum string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.m[k] = cacheEntry{fi: fi, sha: sum}
	c.mu.Unlock()
}

// cacheOrNone turns a nil fileHashCache into a nil *hashCache, whose
// methods are no-ops, so callers never test for nil.
func cacheOrNone(c fileHashCache) fileHashCache {
	if c == nil {
		return (*hashCache)(nil)
	}
	return c
}

// Seal clears every write bit of the tree, files first and then directories
// (post-order), so a directory is still traversable while its children are
// changed. Symlinks are untouched.
func Seal(root string) error {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink == 0 {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(paths) - 1; i >= 0; i-- {
		fi, err := os.Lstat(paths[i])
		if err != nil {
			return err
		}
		if err := os.Chmod(paths[i], fi.Mode().Perm()&^0o222); err != nil {
			return err
		}
	}
	return nil
}

// Unseal gives every directory full owner access (u+rwx) back, parents
// before children (pre-order: a directory is changed before it is read), so
// the tree can be removed or rewritten even when an install script left a
// directory at 0o000 or 0o300. Files keep their sealed mode.
func Unseal(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			return os.Chmod(p, fi.Mode().Perm()|0o700)
		}
		return nil
	})
}

func relSlash(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return filepath.ToSlash(p)
	}
	return filepath.ToSlash(rel)
}

// TakeSnapshot records the tree below root, sorted by Path. It never follows
// links. A special file (FIFO, socket, device) refuses with
// ErrInstalledUnexpectedFile; more than MaxSnapshotEntries entries with
// ErrSnapshotTooLarge.
func TakeSnapshot(root string) ([]SnapshotEntry, error) {
	return takeSnapshot(context.Background(), root, nil)
}

// takeSnapshot is TakeSnapshot with a hash cache (a file whose hash cache
// holds for the file now on disk is not read; a hashed one is stored; nil
// hashes every file) and a context checked at every node of the walk (its
// error is returned as is).
func takeSnapshot(ctx context.Context, root string, cache fileHashCache) ([]SnapshotEntry, error) {
	cache = cacheOrNone(cache)
	if fi, err := os.Lstat(root); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, ErrInstalledUnexpectedFile
	}
	var out []SnapshotEntry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if len(out) >= maxSnapshotEntries {
			return ErrSnapshotTooLarge
		}
		e, err := snapshotEntryAt(root, p, cache)
		if err != nil {
			return err
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// snapshotEntryAt records the node p below root for takeSnapshot, without
// following a link. A special file refuses with ErrInstalledUnexpectedFile.
func snapshotEntryAt(root, p string, cache fileHashCache) (SnapshotEntry, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return SnapshotEntry{}, err
	}
	e := SnapshotEntry{Path: relSlash(root, p), Mode: uint32(fi.Mode().Perm())}
	switch m := fi.Mode(); {
	case m.IsDir():
		e.Type = EntryDir
	case m&fs.ModeSymlink != 0:
		e.Type = EntrySymlink
		if e.Link, err = os.Readlink(p); err != nil {
			return SnapshotEntry{}, err
		}
	case m.IsRegular():
		e.Type = EntryFile
		if e.Size, e.SHA256, err = snapshotFileHash(p, e.Path, fi, cache); err != nil {
			return SnapshotEntry{}, err
		}
	default:
		return SnapshotEntry{}, ErrInstalledUnexpectedFile
	}
	return e, nil
}

// snapshotFileHash returns the size and SHA-256 of the regular file p (rel
// is its snapshot path, for the error): from cache when it holds for the
// file now on disk, otherwise hashed and stored. A file whose size changed
// while it was hashed is an error.
func snapshotFileHash(p, rel string, fi os.FileInfo, cache fileHashCache) (int64, string, error) {
	if sum, ok := cache.lookup(p, fi); ok {
		return fi.Size(), sum, nil
	}
	sum, n, err := hashFile(p)
	if err != nil {
		return 0, "", err
	}
	if n != fi.Size() {
		return 0, "", fmt.Errorf("install: %s changed while it was hashed", rel)
	}
	cache.store(p, fi, sum)
	return n, sum, nil
}

// SnapshotDigest is the lowercase hex SHA-256 over the entries sorted by
// Path, each framed by length so that no byte of a path or a link target
// (Linux names may hold LF and other control characters, and an entry
// decoded from a snapshot file or a helper answer may even hold NUL) can
// pass for a separator: per entry, in this order,
//
//   - the type, the path and the last field (a file's SHA-256, a link's
//     target, empty for a directory), each as its length in bytes (uint64,
//     big-endian) followed by the bytes;
//   - between path and last field: the permission bits (uint32,
//     big-endian) and the size (uint64, big-endian).
//
// The native agent and the install helper both call this function, so a
// WSL snapshot's digest is computed exactly as a native one.
func SnapshotDigest(entries []SnapshotEntry) string {
	s := append([]SnapshotEntry(nil), entries...)
	sort.Slice(s, func(i, j int) bool { return s[i].Path < s[j].Path })
	h := sha256.New()
	var buf []byte
	field := func(v string) {
		buf = binary.BigEndian.AppendUint64(buf, uint64(len(v)))
		buf = append(buf, v...)
	}
	for _, e := range s {
		last := e.SHA256
		if e.Type == EntrySymlink {
			last = e.Link
		}
		buf = buf[:0]
		field(e.Type)
		field(e.Path)
		buf = binary.BigEndian.AppendUint32(buf, e.Mode)
		buf = binary.BigEndian.AppendUint64(buf, uint64(e.Size)) //nolint:gosec // a snapshot size is never negative (ValidSnapshotEntries); the bits are hashed as they are either way
		field(last)
		_, _ = h.Write(buf)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// VerifySnapshot checks the tree below root against entries. Failure classes:
//
//   - a path not in entries, or a special file: ErrInstalledUnexpectedFile;
//   - a recorded file or directory that is gone: ErrInstalledFileMissing;
//   - a recorded symlink that is gone, is no longer a symlink, or points
//     elsewhere: ErrInstalledLinkChanged;
//   - a recorded file or directory that is now another type (including a file
//     that became a symlink), has other permission bits, or whose size or
//     SHA-256 differs: ErrInstalledFileChanged.
//
// Hashes come from cache while the file is unchanged (sameCachedFile); a nil
// cache hashes every file.
func VerifySnapshot(root string, entries []SnapshotEntry, cache *hashCache) error {
	return verifySnapshot(context.Background(), root, entries, cache, true)
}

// verifySnapshot is VerifySnapshot; without hash a file whose hash the cache
// does not hold for the file now on disk is ErrVerificationCold instead of
// being hashed (the ledger's CheckInstalledBinaryWarm). Every other check is
// the same. ctx is checked at every node of the walk; a cancelled walk
// returns ctx's error.
func verifySnapshot(ctx context.Context, root string, entries []SnapshotEntry, cache fileHashCache, hash bool) error {
	return verifyPrepared(ctx, root, prepareSnapshot(entries), cache, hash)
}

// preparedSnapshot is a snapshot as verification reads it: entries by path,
// and in Path order (the order missing entries are reported in). The ledger
// builds it once per record (preparedSnapshotFor).
type preparedSnapshot struct {
	byPath map[string]SnapshotEntry
	sorted []SnapshotEntry
}

func prepareSnapshot(entries []SnapshotEntry) *preparedSnapshot {
	p := &preparedSnapshot{byPath: make(map[string]SnapshotEntry, len(entries)), sorted: append([]SnapshotEntry(nil), entries...)}
	for _, e := range entries {
		p.byPath[e.Path] = e
	}
	sort.Slice(p.sorted, func(i, j int) bool { return p.sorted[i].Path < p.sorted[j].Path })
	return p
}

// verifyPrepared is verifySnapshot over a prepared snapshot.
func verifyPrepared(ctx context.Context, root string, snap *preparedSnapshot, cache fileHashCache, hash bool) error {
	v := &snapshotVerifier{
		root:  root,
		snap:  snap,
		cache: cacheOrNone(cache),
		hash:  hash,
		seen:  make(map[string]struct{}, len(snap.sorted)),
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return v.visit(p, d, err)
	})
	if err != nil {
		return err
	}
	return v.firstMissing()
}

// snapshotVerifier holds the state of one verifyPrepared walk: the paths
// seen so far, and how files are checked.
type snapshotVerifier struct {
	root  string
	snap  *preparedSnapshot
	cache fileHashCache
	hash  bool
	seen  map[string]struct{}
}

// visit checks one node of the walk (the WalkDir callback after the
// context check).
func (v *snapshotVerifier) visit(p string, d fs.DirEntry, err error) error {
	if err != nil {
		if p == v.root && errors.Is(err, fs.ErrNotExist) {
			return ErrInstalledFileMissing
		}
		return ErrInstalledFileChanged
	}
	if p == v.root {
		if !d.IsDir() {
			return ErrInstalledUnexpectedFile
		}
		return nil
	}
	rel := relSlash(v.root, p)
	e, ok := v.snap.byPath[rel]
	if !ok {
		return ErrInstalledUnexpectedFile
	}
	v.seen[rel] = struct{}{}
	fi, err := os.Lstat(p)
	if err != nil {
		return ErrInstalledFileChanged
	}
	return verifyEntry(p, e, fi, v.cache, v.hash)
}

// firstMissing reports the first recorded entry the walk did not see:
// anything recorded and not seen is gone. Entries are checked in Path
// order so the reported class is deterministic: a missing symlink is
// "link changed", any other missing entry "file missing".
func (v *snapshotVerifier) firstMissing() error {
	for _, e := range v.snap.sorted {
		if _, ok := v.seen[e.Path]; !ok {
			if e.Type == EntrySymlink {
				return ErrInstalledLinkChanged
			}
			return ErrInstalledFileMissing
		}
	}
	return nil
}

func verifyEntry(p string, e SnapshotEntry, fi os.FileInfo, cache fileHashCache, hash bool) error {
	m := fi.Mode()
	if !m.IsDir() && m&fs.ModeSymlink == 0 && !m.IsRegular() {
		return ErrInstalledUnexpectedFile
	}
	switch e.Type {
	case EntrySymlink:
		if m&fs.ModeSymlink == 0 {
			return ErrInstalledLinkChanged
		}
		if l, err := os.Readlink(p); err != nil || l != e.Link {
			return ErrInstalledLinkChanged
		}
		return nil
	case EntryDir:
		if !m.IsDir() || uint32(m.Perm()) != e.Mode {
			return ErrInstalledFileChanged
		}
		return nil
	case EntryFile:
		return verifyFileEntry(p, e, fi, cache, hash)
	}
	return ErrInstalledFileChanged
}

// verifyFileEntry is verifyEntry for a recorded regular file: the node must
// still be a regular file with the recorded permission bits, size and
// SHA-256. The hash comes from cache while it holds; otherwise, without
// hash, the result is ErrVerificationCold.
func verifyFileEntry(p string, e SnapshotEntry, fi os.FileInfo, cache fileHashCache, hash bool) error {
	m := fi.Mode()
	if !m.IsRegular() || uint32(m.Perm()) != e.Mode || fi.Size() != e.Size {
		return ErrInstalledFileChanged
	}
	if sum, ok := cache.lookup(p, fi); ok {
		if sum != e.SHA256 {
			return ErrInstalledFileChanged
		}
		return nil
	}
	if !hash {
		return ErrVerificationCold
	}
	sum, n, err := hashFile(p)
	if err != nil || n != e.Size {
		return ErrInstalledFileChanged
	}
	cache.store(p, fi, sum)
	if sum != e.SHA256 {
		return ErrInstalledFileChanged
	}
	return nil
}

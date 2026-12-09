// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"os"
	"path/filepath"
	"sort"
)

// fileHashCache is how snapshot and archive verification read and fill a hash
// cache: lookup answers the hash stored for k while it holds for the file now
// observed (fi), store records a hash computed for fi. Both accept a nil
// receiver (no cache). Implementations: hashCache (the ledger's snapshot
// cache), ledgerFileCache (the ledger's archive-record cache) and StatCache
// (a cache handed across a process boundary, the WSL helper's).
type fileHashCache interface {
	lookup(k string, fi os.FileInfo) (string, bool)
	store(k string, fi os.FileInfo, sum string)
}

// StatKey is one entry of a StatCache in its wire form: a file of a package
// (Path, slash-separated, relative to the package directory) with the
// SHA-256 it was hashed to, valid while the file keeps exactly this identity
// (device and inode), size, mtime and ctime -- the key sameCachedFile
// compares. It is what the WSL helper returns after a check and receives
// back with the next one, so the cache can live on the Windows side.
type StatKey struct {
	Path    string `json:"path"`
	Dev     uint64 `json:"dev"`
	Ino     uint64 `json:"ino"`
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	CtimeNs int64  `json:"ctime_ns"`
	SHA256  string `json:"sha256"`
}

// statKeyOf is fi's StatKey for rel with hash sum; ok=false where the
// platform does not expose a device, inode and change time (Windows), so
// such a file is never a cache hit.
func statKeyOf(rel string, fi os.FileInfo, sum string) (StatKey, bool) {
	dev, ino, ok1 := fileIdentity(fi)
	ctime, ok2 := changeTime(fi)
	if !ok1 || !ok2 {
		return StatKey{}, false
	}
	return StatKey{Path: rel, Dev: dev, Ino: ino, Size: fi.Size(), MtimeNs: fi.ModTime().UnixNano(), CtimeNs: ctime, SHA256: sum}, true
}

// StatCache is a hash cache seeded from StatKeys, for one package
// directory at a time (the root a verification or snapshot walks). A lookup
// hits when the file now observed has exactly the key's identity, size,
// mtime and ctime (sameCachedFile's rule); every file hashed is stored and
// counted. Stats returns what the cache knows after the check, for the
// caller to hand back next time. Not safe for concurrent use.
type StatCache struct {
	root     string
	keys     map[string]StatKey // by Path
	used     map[string]StatKey // hits and stores of this check, by Path
	rehashed int
}

// NewStatCache returns a cache seeded with keys (a later key for the same
// Path wins).
func NewStatCache(keys []StatKey) *StatCache {
	c := &StatCache{keys: make(map[string]StatKey, len(keys)), used: map[string]StatKey{}}
	for _, k := range keys {
		c.keys[k.Path] = k
	}
	return c
}

// Rehashed is the number of files hashed since the cache was created.
func (c *StatCache) Rehashed() int {
	if c == nil {
		return 0
	}
	return c.rehashed
}

// Stats returns the keys of the files the checks since creation read from
// the cache or hashed, sorted by Path: the cache to hand back next time. A
// file the checks did not reach is not included.
func (c *StatCache) Stats() []StatKey {
	if c == nil {
		return nil
	}
	out := make([]StatKey, 0, len(c.used))
	for _, k := range c.used {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// at anchors the cache on the package directory root (the absolute path the
// walk reports files below).
func (c *StatCache) at(root string) fileHashCache {
	if c == nil {
		return nil
	}
	c.root = root
	return c
}

func (c *StatCache) rel(k string) (string, bool) {
	r, err := filepath.Rel(c.root, k)
	if err != nil || !filepath.IsLocal(r) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

func (c *StatCache) lookup(k string, fi os.FileInfo) (string, bool) {
	if c == nil {
		return "", false
	}
	rel, ok := c.rel(k)
	if !ok {
		return "", false
	}
	want, have := c.keys[rel]
	if !have {
		return "", false
	}
	now, ok := statKeyOf(rel, fi, want.SHA256)
	if !ok || now != want {
		return "", false
	}
	c.used[rel] = want
	return want.SHA256, true
}

func (c *StatCache) store(k string, fi os.FileInfo, sum string) {
	if c == nil {
		return
	}
	c.rehashed++
	rel, ok := c.rel(k)
	if !ok {
		return
	}
	if key, ok := statKeyOf(rel, fi, sum); ok {
		c.keys[rel] = key
		c.used[rel] = key
	}
}

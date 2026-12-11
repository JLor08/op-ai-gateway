// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"bytes"
	"container/list"
	"context"
	"encoding/hex"
	"io"
	"op-ai-server-agent/internal/mirror"
	"strconv"
	"sync"
	"sync/atomic"
)

// poolFile is what a Packages stanza says about a package file: its
// SHA-256 (the Size the stanza must carry is implied by it and not kept).
type poolFile struct {
	sha [32]byte
}

// poolIndex is a parsed Packages file: its package files by Filename. A
// file that failed to parse is kept as an empty index, so it is not parsed
// again while its stored entry stays the same.
type poolIndex struct {
	files map[string]poolFile
}

// poolLookup finds the package file p in the Packages files the source
// holds: for each suite with a stored release (the fresher of InRelease and
// Release), for each listed Packages group, the first variant whose by-hash
// entry is stored. found reports a listing; anyHeld whether the source holds
// any Packages file at all.
//
// It reads the local store through localEntry, so it also works on a fill's
// refetch handler (a peer cache whose Held is always false): a fill takes
// the release and index keys before the pool paths, and a pool path the
// plain handler found unlisted is looked up again in what the store holds
// by then (a release not parsed yet is re-taken from the holder).
func (h *handler) poolLookup(ctx context.Context, p string) (f poolFile, found, anyHeld bool) {
	for _, suite := range h.st.lists.get(h.env) {
		rel := h.localRelease(ctx, suite)
		if rel == nil {
			continue
		}
		for _, g := range rel.groups {
			idx := h.groupIndex(ctx, rel, suite, g)
			if idx == nil {
				continue
			}
			anyHeld = true
			if f, ok := idx.files[p]; ok {
				return f, true, true
			}
		}
	}
	return poolFile{}, false, anyHeld
}

// groupIndex returns the parsed index of the group's first held variant,
// nil when none is held.
func (h *handler) groupIndex(ctx context.Context, rel *release, suite string, g pkgGroup) *poolIndex {
	for _, v := range g.variants {
		key := ByHashKey(suite, g.dir, v.hex)
		if idx := h.st.packagesIndex(ctx, h.env, key, v.name, h.listedURL(rel, suite, g.dir+"/"+v.name, key)); idx != nil {
			return idx
		}
	}
	return nil
}

// packagesIndex returns the parsed Packages file stored under key
// (localEntry; named name, which tells its compression): the cached index
// while the stored entry's SHA-256 is the one parsed, else the stored file
// parsed now. Nil when key is not stored. upstream is the file's URL,
// should the entry go away before it is opened.
func (s *state) packagesIndex(ctx context.Context, env mirror.Env, key, name, upstream string) *poolIndex {
	e, ok := localEntry(env, key)
	if !ok {
		return nil
	}
	if idx, ok := s.pools.get(env.Source.Name, key, e.SHA256); ok {
		return idx
	}
	s.parseMu.Lock()
	defer s.parseMu.Unlock()
	if idx, ok := s.pools.get(env.Source.Name, key, e.SHA256); ok {
		return idx // parsed by the lookup that held the lock
	}
	stream, err := env.Cache.ArtifactChecked(ctx, env.Source, key, upstream, mirror.Check{SHA256: e.SHA256}, env.Origin)
	if err != nil {
		s.log.Debug("mirror: apt Packages file not readable", "source", env.Source.Name, "key", key, "error", err)
		return nil
	}
	defer stream.Close()
	s.pools.parsed.Add(1)
	files, err := parsePackages(name, stream)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		s.log.Warn("mirror: apt Packages file not parsed; skipped", "source", env.Source.Name, "key", key, "error", err)
		files = map[string]poolFile{}
	}
	idx := &poolIndex{files: files}
	s.pools.put(env.Source.Name, key, e.SHA256, idx)
	return idx
}

// parsePackages reads the Filename, SHA256 and Size of every stanza of a
// Packages file named name (its extension tells the compression). A stanza
// without all three, or with an invalid one, is skipped; a line over 1 MiB
// or more than 512 MiB decompressed fails the file.
func parsePackages(name string, r io.Reader) (map[string]poolFile, error) {
	dr, err := decompress(name, r, maxDecompressed)
	if err != nil {
		return nil, err
	}
	files := map[string]poolFile{}
	var st stanza
	sc := newLineScanner(dr)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			st.addTo(files)
			st = stanza{}
			continue
		}
		st.field(line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	st.addTo(files)
	return files, nil
}

// stanza holds the fields of one Packages stanza the pool lookup needs.
type stanza struct {
	filename, sha, size string
}

var (
	fieldFilename = []byte("filename")
	fieldSHA256   = []byte("sha256")
	fieldSize     = []byte("size")
)

// field records line when it is one of the stanza's wanted fields;
// continuation lines and other fields are ignored.
func (s *stanza) field(line []byte) {
	if line[0] == ' ' || line[0] == '\t' {
		return
	}
	name, value, ok := bytes.Cut(line, []byte(":"))
	if !ok {
		return
	}
	name = bytes.TrimSpace(name)
	switch {
	case bytes.EqualFold(name, fieldFilename):
		s.filename = string(bytes.TrimSpace(value))
	case bytes.EqualFold(name, fieldSHA256):
		s.sha = string(bytes.TrimSpace(value))
	case bytes.EqualFold(name, fieldSize):
		s.size = string(bytes.TrimSpace(value))
	}
}

// addTo adds the stanza's file to files when its three fields are present
// and valid; the first stanza naming a file wins.
func (s *stanza) addTo(files map[string]poolFile) {
	if s.filename == "" || !validPath(s.filename) {
		return
	}
	if _, dup := files[s.filename]; dup {
		return
	}
	if size, err := strconv.ParseInt(s.size, 10, 64); err != nil || size < 0 {
		return
	}
	var f poolFile
	if n, err := hex.Decode(f.sha[:], []byte(s.sha)); err != nil || n != len(f.sha) || len(s.sha) != 2*len(f.sha) {
		return
	}
	files[s.filename] = f
}

// lru keeps parsed values by (source, key), each valid for the SHA-256 of
// the stored entry it was parsed from, least recently used first out, at
// most max in total cost.
type lru[V any] struct {
	mu    sync.Mutex
	max   int
	n     int
	cost  func(V) int
	order *list.List // of *lruItem[V], most recent first
	byKey map[cacheKey]*list.Element
	// parsed counts the values parsed from the store (tests).
	parsed atomic.Int64
}

type cacheKey struct{ source, key string }

type lruItem[V any] struct {
	k   cacheKey
	sha string
	v   V
}

func newLRU[V any](maxCost int, cost func(V) int) *lru[V] {
	return &lru[V]{max: maxCost, cost: cost, order: list.New(), byKey: map[cacheKey]*list.Element{}}
}

// get returns the value of key in source when it was parsed from content
// with SHA-256 sha, marking it most recently used.
func (c *lru[V]) get(source, key, sha string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	el := c.byKey[cacheKey{source, key}]
	if el == nil {
		return zero, false
	}
	it := el.Value.(*lruItem[V])
	if it.sha != sha {
		return zero, false
	}
	c.order.MoveToFront(el)
	return it.v, true
}

// put keeps v as the value of key in source parsed from content sha,
// replacing an older one, and drops the least recently used values beyond
// the bound. A value costing more than the bound is not kept.
func (c *lru[V]) put(source, key, sha string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := cacheKey{source, key}
	if el := c.byKey[k]; el != nil {
		c.removeLocked(el)
	}
	cost := c.cost(v)
	if cost > c.max {
		return
	}
	c.byKey[k] = c.order.PushFront(&lruItem[V]{k: k, sha: sha, v: v})
	c.n += cost
	for c.n > c.max {
		c.removeLocked(c.order.Back())
	}
}

func (c *lru[V]) removeLocked(el *list.Element) {
	it := el.Value.(*lruItem[V])
	c.order.Remove(el)
	delete(c.byKey, it.k)
	c.n -= c.cost(it.v)
}

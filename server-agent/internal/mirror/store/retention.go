package store

import (
	"os"
	"sort"
)

const (
	modeKeep = "keep"
	modeLRU  = "lru"

	// readerPruneAt is the number of tracked hashes past which OpenBlob drops
	// every closed reader, bounding the tracking map.
	readerPruneAt = 1024
)

// limit returns the effective byte limit, min(Retention().MaxBytes,
// LocalMax) ignoring zeros (0 = none), and the retention mode. Called with
// s.mu held.
func (s *Store) limit() (int64, string) {
	r := Retention{Mode: modeKeep}
	if s.opts.Retention != nil {
		r = s.opts.Retention()
	}
	lim := max(r.MaxBytes, 0)
	if l := s.opts.LocalMax; l > 0 && (lim == 0 || l < lim) {
		lim = l
	}
	return lim, r.Mode
}

// reserve reserves n more bytes for an unfinished writer. Under lru it evicts
// to make room; it fails with ErrSpaceExhausted when the bytes do not fit.
func (s *Store) reserve(n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	if lim, mode := s.limit(); lim > 0 && s.blobBytes+s.reserved+n > lim {
		if mode != modeLRU || !s.evictTo(lim-n) {
			return ErrSpaceExhausted
		}
	}
	s.reserved += n
	return nil
}

// evictTo evicts least-recently-used entries until blobBytes+reserved <=
// target and reports whether it got there. It evicts nothing when even
// evicting every candidate would not reach the target. Candidates are
// KindArtifact entries without an open reader: on-demand and sync entries
// first, prefill entries last, each by LastAccess. Called with s.mu held.
func (s *Store) evictTo(target int64) bool {
	used := s.blobBytes + s.reserved
	if target < 0 {
		return false
	}
	cands := s.evictionCandidates()
	// Simulate first: a blob is freed only with its last reference.
	refsLeft := map[string]int{}
	cut := -1
	for i, e := range cands {
		left, seen := refsLeft[e.SHA256]
		if !seen {
			left = s.blobs[e.SHA256].refs
		}
		left--
		refsLeft[e.SHA256] = left
		if left == 0 {
			used -= s.blobs[e.SHA256].size
		}
		if used <= target {
			cut = i + 1
			break
		}
	}
	if cut < 0 {
		return false
	}
	bySource := map[string][]*Entry{}
	for _, e := range cands[:cut] {
		bySource[e.Source] = append(bySource[e.Source], e)
	}
	for name, victims := range bySource {
		// A source whose journal cannot be written keeps its entries; the
		// final check below then reports the shortfall.
		_ = s.removeEntries(s.sources[name], victims)
	}
	return s.blobBytes+s.reserved <= target
}

func (s *Store) evictionCandidates() []*Entry {
	var cands []*Entry
	for _, src := range s.sources {
		for _, e := range src.entries {
			if e.Kind == KindArtifact && !s.hasOpenReader(e.SHA256) {
				cands = append(cands, e)
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if pa, pb := a.Origin == OriginPrefill, b.Origin == OriginPrefill; pa != pb {
			return pb
		}
		if !a.LastAccess.Equal(b.LastAccess) {
			return a.LastAccess.Before(b.LastAccess)
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Key < b.Key
	})
	return cands
}

// addReader tracks f as an open reader of blob sum. Called with s.mu held.
func (s *Store) addReader(sum string, f *os.File) {
	if len(s.readers) > readerPruneAt {
		for h := range s.readers {
			s.hasOpenReader(h)
		}
	}
	s.hasOpenReader(sum) // prune this hash's closed readers
	s.readers[sum] = append(s.readers[sum], f)
}

// hasOpenReader drops the closed readers of blob sum and reports whether one
// is still open. Called with s.mu held.
func (s *Store) hasOpenReader(sum string) bool {
	open := s.readers[sum][:0]
	for _, f := range s.readers[sum] {
		if fileOpen(f) {
			open = append(open, f)
		}
	}
	if len(open) == 0 {
		delete(s.readers, sum)
		return false
	}
	s.readers[sum] = open
	return true
}

// fileOpen reports whether f has not been closed yet. OpenBlob hands out a
// plain *os.File, which has no close hook, so the store asks the file:
// RawConn.Control takes the descriptor's reference count and fails once
// Close ran, without racing a concurrent Close.
func fileOpen(f *os.File) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	return rc.Control(func(uintptr) {}) == nil
}

package store

import (
	"fmt"
	"sort"
)

const (
	modeKeep = "keep"
	modeLRU  = "lru"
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
		if mode != modeLRU {
			s.exhausted, s.exhaustedAt = true, lim
			return ErrSpaceExhausted
		}
		if err := s.evictTo(lim - n); err != nil {
			s.exhausted, s.exhaustedAt = true, lim
			return err
		}
		// The eviction made room: the store is no longer exhausted.
		s.exhausted = false
	}
	s.reserved += n
	return nil
}

// evictTo evicts least-recently-used entries until blobBytes+reserved <=
// target. It evicts nothing when even evicting every candidate would not
// reach the target. A shortfall is ErrSpaceExhausted, wrapping the journal
// error that kept entries from being evicted, if any. Candidates are
// KindArtifact entries whose blob no open Blob pins: on-demand and sync entries
// first, prefill entries last, each by LastAccess. Called with s.mu held.
func (s *Store) evictTo(target int64) error {
	used := s.blobBytes + s.reserved
	if target < 0 {
		return ErrSpaceExhausted
	}
	cands := s.evictionCandidates()
	cut := s.evictionCut(cands, used, target)
	if cut < 0 {
		return ErrSpaceExhausted
	}
	bySource := map[string][]*Entry{}
	for _, e := range cands[:cut] {
		bySource[e.Source] = append(bySource[e.Source], e)
	}
	var ioErr error
	for name, victims := range bySource {
		// A source whose journal cannot be written keeps its entries; the
		// final check below then reports the shortfall.
		if err := s.removeEntries(s.sources[name], victims); err != nil && ioErr == nil {
			ioErr = err
		}
	}
	if s.blobBytes+s.reserved <= target {
		return nil
	}
	if ioErr != nil {
		return fmt.Errorf("%w: %w", ErrSpaceExhausted, ioErr)
	}
	return ErrSpaceExhausted
}

// evictionCut simulates evicting cands in order and returns how many of them
// bring used down to target, -1 when even all of them do not. A blob is freed
// only with its last reference.
func (s *Store) evictionCut(cands []*Entry, used, target int64) int {
	refsLeft := map[string]int{}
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
			return i + 1
		}
	}
	return -1
}

func (s *Store) evictionCandidates() []*Entry {
	var cands []*Entry
	for _, src := range s.sources {
		for _, e := range src.entries {
			if e.Kind == KindArtifact && s.pins[e.SHA256] == 0 {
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

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"op-ai-server-agent/internal/transfer"
)

// cacheDelete is one delete of either document array: below a prefix
// (cache_deletes) or of the one entry whose key is key (cache_entry_deletes).
type cacheDelete struct {
	id, source, key string
	exact           bool
}

// applyDeletesLocked starts the cache deletes and cache entry deletes not yet
// held. Both arrays share one result set keyed by id (their results travel
// in the report's cache_deletes): a delete runs once, the first occurrence
// of an id wins, and its outcome repeats in the report until the id leaves
// the document. Called with s.mu held.
func (s *Service) applyDeletesLocked(dels []transfer.MirrorCacheDelete, entries []transfer.MirrorCacheEntryDelete) {
	all := make([]cacheDelete, 0, len(dels)+len(entries))
	for _, d := range dels {
		all = append(all, cacheDelete{id: d.ID, source: d.Source, key: d.Prefix})
	}
	for _, d := range entries {
		all = append(all, cacheDelete{id: d.ID, source: d.Source, key: d.Key, exact: true})
	}
	ids := make([]string, len(all))
	byID := map[string]cacheDelete{}
	for i, d := range all {
		ids[i] = d.id
		if _, ok := byID[d.id]; !ok {
			byID[d.id] = d
		}
	}
	for _, id := range s.deletes.sync(ids) {
		d := byID[id]
		j := &job[transfer.MirrorCacheDeleteResult]{result: transfer.MirrorCacheDeleteResult{ID: id, State: stateRunning}}
		s.deletes.byID[id] = j
		s.goLocked(func() {
			res := s.runDelete(s.ctx, d)
			s.mu.Lock()
			s.deletes.set(id, j, res)
			s.mu.Unlock()
		})
	}
}

// removeFor removes what d names: the one entry with the key d.key when
// d.exact, else every entry below the prefix d.key.
func (s *Service) removeFor(d cacheDelete) (n int, bytes int64, err error) {
	if !d.exact {
		return s.st.Delete(d.source, d.key)
	}
	removed, size, err := s.st.Remove(d.source, d.key)
	if err != nil || !removed {
		return 0, 0, err
	}
	return 1, size, nil
}

// runDelete removes the source's entries below the prefix (or the one exact
// entry), whether or not the source is still served.
func (s *Service) runDelete(ctx context.Context, d cacheDelete) transfer.MirrorCacheDeleteResult {
	res := transfer.MirrorCacheDeleteResult{ID: d.id, State: stateFailed}
	if ctx.Err() != nil {
		return res
	}
	n, b, err := s.removeFor(d)
	if err != nil {
		s.log.Warn("mirror: cache delete failed", "id", d.id, "source", d.source, "error", err)
		return res
	}
	res.State, res.Entries, res.Bytes = stateDone, n, b
	return res
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"op-ai-server-agent/internal/transfer"
)

// applyDeletesLocked starts the cache deletes not yet held. A delete runs
// once; its outcome repeats in the report until it leaves the document.
// Called with s.mu held.
func (s *Service) applyDeletesLocked(dels []transfer.MirrorCacheDelete) {
	ids := make([]string, len(dels))
	byID := map[string]transfer.MirrorCacheDelete{}
	for i, d := range dels {
		ids[i] = d.ID
		if _, ok := byID[d.ID]; !ok {
			byID[d.ID] = d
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

// removeFor removes what d names: the one entry with the key d.Prefix when
// d.Exact, else every entry below the prefix.
func (s *Service) removeFor(d transfer.MirrorCacheDelete) (n int, bytes int64, err error) {
	if !d.Exact {
		return s.st.Delete(d.Source, d.Prefix)
	}
	e, ok := s.st.Lookup(d.Source, d.Prefix)
	removed, err := s.st.Remove(d.Source, d.Prefix)
	if err != nil || !removed {
		return 0, 0, err
	}
	// The size read before the removal: a concurrent re-commit of the key
	// cannot change an immutable artifact's size, a meta entry's may differ.
	if ok {
		return 1, e.Size, nil
	}
	return 1, 0, nil
}

// runDelete removes the source's entries below the prefix (or the one exact
// entry), whether or not the source is still served.
func (s *Service) runDelete(ctx context.Context, d transfer.MirrorCacheDelete) transfer.MirrorCacheDeleteResult {
	res := transfer.MirrorCacheDeleteResult{ID: d.ID, State: stateFailed}
	if ctx.Err() != nil {
		return res
	}
	n, b, err := s.removeFor(d)
	if err != nil {
		s.log.Warn("mirror: cache delete failed", "id", d.ID, "source", d.Source, "error", err)
		return res
	}
	res.State, res.Entries, res.Bytes = stateDone, n, b
	return res
}

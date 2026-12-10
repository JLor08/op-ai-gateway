// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"encoding/json"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
)

// maxListFieldBytes bounds a list's prefix and after.
const maxListFieldBytes = 1024

// applyListsLocked answers the cache lists not yet held. A list is answered
// once; its result repeats in the report until its id leaves the document.
// The answer is a quick read of the store's index, so it is made inline.
// Called with s.mu held.
func (s *Service) applyListsLocked(lists []transfer.MirrorCacheList) {
	ids := make([]string, len(lists))
	byID := map[string]transfer.MirrorCacheList{}
	for i, l := range lists {
		ids[i] = l.ID
		if _, ok := byID[l.ID]; !ok {
			byID[l.ID] = l
		}
	}
	for _, id := range s.lists.sync(ids) {
		s.lists.byID[id] = &job[transfer.MirrorCacheListResult]{result: s.runList(byID[id])}
	}
}

// runList lists the entries l asks for, whether or not the source is still
// served.
func (s *Service) runList(l transfer.MirrorCacheList) transfer.MirrorCacheListResult {
	res := transfer.MirrorCacheListResult{ID: l.ID, State: stateFailed, Code: codeConfigInvalid, Entries: []transfer.MirrorCacheEntry{}}
	if !sourceNameRe.MatchString(l.Source) || len(l.Prefix) > maxListFieldBytes || len(l.After) > maxListFieldBytes {
		return res
	}
	entries, next, matched := s.st.List(l.Source, l.Prefix, l.After, l.Limit)
	res.State, res.Code, res.Next, res.Matched = stateDone, "", next, matched
	for _, e := range entries {
		res.Entries = append(res.Entries, cacheEntry(e))
	}
	return boundListResult(res)
}

// boundListResult cuts r to the longest leading run of entries whose result
// encodes within transfer.MaxCacheListResultBytes, setting next to the last
// kept key when it cut.
func boundListResult(r transfer.MirrorCacheListResult) transfer.MirrorCacheListResult {
	if encodedSize(r) <= transfer.MaxCacheListResultBytes {
		return r
	}
	full, origNext := r.Entries, r.Next
	cut := func(n int) transfer.MirrorCacheListResult {
		c := r
		c.Entries, c.Next = full[:n], origNext
		if n > 0 {
			c.Next = full[n-1].Key
		}
		return c
	}
	lo, hi := 0, len(full)-1 // the largest count that fits lies in [lo, hi]
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if encodedSize(cut(mid)) <= transfer.MaxCacheListResultBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return cut(lo)
}

func cacheEntry(e store.Entry) transfer.MirrorCacheEntry {
	kind := "artifact"
	if e.Kind == store.KindMeta {
		kind = "meta"
	}
	origin := "on_demand"
	switch e.Origin {
	case store.OriginPrefill:
		origin = "prefill"
	case store.OriginSync:
		origin = "sync"
	}
	return transfer.MirrorCacheEntry{
		Key: e.Key, Size: e.Size, Kind: kind, Origin: origin,
		FetchedAt: e.FetchedAt, LastAccess: e.LastAccess, Unverified: e.Unverified,
	}
}

// encodedSize is v's JSON length.
func encodedSize(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(raw)
}

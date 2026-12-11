// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
)

// maxListFieldBytes bounds a list's prefix and after.
const maxListFieldBytes = 1024

// maxHeldLists is how many list results the service holds (and so reports) at
// once. The first prefill result always goes whole (up to
// MaxPrefillArtifactBytes), so the list results must fit in what the report
// budget leaves beside it; lists beyond that stay unanswered until a held one
// leaves the document.
const maxHeldLists = (transfer.MaxPrefillReportBytes - transfer.MaxPrefillArtifactBytes) / transfer.MaxCacheListResultBytes

// applyListsLocked answers the cache lists not yet held. A list is answered
// once; its result repeats in the report until its id leaves the document.
// At most maxHeldLists are held at a time. The answer is a quick read of the
// store's index, so it is made inline. Called with s.mu held.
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
		if len(s.lists.byID) >= maxHeldLists {
			break // left unheld: fresh again on the next Apply
		}
		s.lists.byID[id] = &job[transfer.MirrorCacheListResult]{result: s.runList(byID[id])}
	}
}

// runList lists the entries l asks for, whether or not the source is still
// served.
func (s *Service) runList(l transfer.MirrorCacheList) transfer.MirrorCacheListResult {
	res := transfer.MirrorCacheListResult{ID: l.ID, State: stateFailed, Code: codeConfigInvalid, Entries: []transfer.MirrorCacheEntry{}}
	if !clientcfg.ValidSourceName(l.Source) || len(l.Prefix) > maxListFieldBytes || len(l.After) > maxListFieldBytes {
		return res
	}
	entries, next, matched := s.st.List(l.Source, l.Prefix, l.After, l.Limit)
	res.State, res.Code, res.Next, res.Matched = stateDone, "", next, matched
	for _, e := range entries {
		res.Entries = append(res.Entries, cacheEntry(e))
	}
	return transfer.BoundCacheListResult(res, l.After)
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

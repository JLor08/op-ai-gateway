// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package huggingface

import (
	"container/list"
	"sync"
	"sync/atomic"
)

// maxCachedTreeEntries bounds the parsed tree pages kept in memory: each
// page costs its file entries plus one (its key, up to a few KiB with a long
// cursor, and its Link), so pages without files -- a directory-only or an
// empty last page -- are not free. About 200 bytes per file entry, so a few
// MiB: enough for the pages of the repositories a host resolves from at a
// time, so a resolve's HEAD and GET (and every file of a snapshot download)
// do not re-read and re-parse every page of the directory.
const maxCachedTreeEntries = 20000

// treePageInfo is a parsed tree page: the SHA-256 of the stored entry it was
// parsed from, its files by path and its stored Link header.
type treePageInfo struct {
	sha   string
	files map[string]treeEntry
	link  string
}

// treePageCache keeps parsed tree pages by (source, page key) -- the page
// key names kind, repo, commit, directory and query -- least recently used
// first out, at most max in total cost (pageCost). A page at a commit never
// changes, but its stored entry may be deleted or replaced: the caller
// checks the entry's SHA-256 before using a cached page.
type treePageCache struct {
	mu    sync.Mutex
	max   int
	n     int
	order *list.List // of *treePageItem, most recent first
	byKey map[treePageKey]*list.Element
	// parsed counts the pages parsed from the store (tests).
	parsed atomic.Int64
}

type treePageKey struct{ source, key string }

// pageCost is what a page counts against the bound: its files plus one.
func pageCost(pg *treePageInfo) int { return len(pg.files) + 1 }

type treePageItem struct {
	k  treePageKey
	pg *treePageInfo
}

func newTreePageCache(maxEntries int) *treePageCache {
	return &treePageCache{max: maxEntries, order: list.New(), byKey: map[treePageKey]*list.Element{}}
}

// get returns the cached page of key in source (nil when none), marking it
// most recently used.
func (c *treePageCache) get(source, key string) *treePageInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.byKey[treePageKey{source, key}]
	if el == nil {
		return nil
	}
	c.order.MoveToFront(el)
	return el.Value.(*treePageItem).pg
}

// put caches pg as the page of key in source, replacing an older one, and
// drops the least recently used pages beyond the bound. A page costing more
// than the bound is not kept.
func (c *treePageCache) put(source, key string, pg *treePageInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := treePageKey{source, key}
	if el := c.byKey[k]; el != nil {
		c.removeLocked(el)
	}
	if pageCost(pg) > c.max {
		return
	}
	c.byKey[k] = c.order.PushFront(&treePageItem{k: k, pg: pg})
	c.n += pageCost(pg)
	for c.n > c.max {
		c.removeLocked(c.order.Back())
	}
}

func (c *treePageCache) removeLocked(el *list.Element) {
	it := el.Value.(*treePageItem)
	c.order.Remove(el)
	delete(c.byKey, it.k)
	c.n -= pageCost(it.pg)
}

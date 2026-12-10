// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"encoding/json"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"strings"
	"testing"
)

func listOf(m *transfer.MirrorReport, id string) (transfer.MirrorCacheListResult, bool) {
	for _, l := range m.CacheLists {
		if l.ID == id {
			return l, true
		}
	}
	return transfer.MirrorCacheListResult{}, false
}

func listDone(id string) func(*transfer.MirrorReport) bool {
	return func(m *transfer.MirrorReport) bool {
		l, ok := listOf(m, id)
		return ok && l.State != "running"
	}
}

func putEntry(t *testing.T, st *store.Store, key string, kind store.Kind, origin store.Origin, data string, unverified bool) {
	t.Helper()
	w, err := st.Begin("pypi", key, kind)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(data))
	if unverified {
		_, err = w.CommitUnverified(nil, origin)
	} else {
		_, err = w.Commit(nil, origin, "")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestCacheListReported(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	putEntry(t, e.s.st, "files/a.whl", store.KindArtifact, store.OriginPrefill, "abc", true)
	putEntry(t, e.s.st, "simple/a/", store.KindMeta, store.OriginOnDemand, "x", false)
	putEntry(t, e.s.st, "files/b.whl", store.KindArtifact, store.OriginSync, "yy", false)
	m := section(true)
	m.CacheLists = []transfer.MirrorCacheList{{ID: "l1", Source: "pypi", Prefix: "files/", Limit: 1}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, listDone("l1"))
	l, _ := listOf(r, "l1")
	if l.State != "done" || len(l.Entries) != 1 || l.Next != "files/a.whl" || l.Matched != 2 {
		t.Fatalf("list = %+v", l)
	}
	if en := l.Entries[0]; en.Key != "files/a.whl" || en.Size != 3 || en.Kind != "artifact" || en.Origin != "prefill" || !en.Unverified || en.FetchedAt.IsZero() {
		t.Fatalf("entry = %+v", en)
	}
	m.CacheLists = []transfer.MirrorCacheList{{ID: "l2", Source: "pypi", Prefix: "simple/"}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, listDone("l2"))
	if _, ok := listOf(r, "l1"); ok {
		t.Fatal("a list that left the document is still reported")
	}
	if l, _ := listOf(r, "l2"); len(l.Entries) != 1 || l.Entries[0].Kind != "meta" || l.Entries[0].Origin != "on_demand" || l.Next != "" {
		t.Fatalf("l2 = %+v", l)
	}
	m.CacheLists = nil
	e.s.Apply(docOf(m))
	if r := e.s.Report(); r.Mirror != nil && len(r.Mirror.CacheLists) != 0 {
		t.Fatalf("result stays: %+v", r.Mirror.CacheLists)
	}
}

func TestCacheListBoundedBytes(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	var last string
	for i := range 200 {
		key := "files/" + strings.Repeat("k", 1000) + string(rune('a'+i/26)) + string(rune('a'+i%26))
		putEntry(t, e.s.st, key, store.KindArtifact, store.OriginOnDemand, "d", false)
		last = key
	}
	m := section(true)
	m.CacheLists = []transfer.MirrorCacheList{{ID: "big", Source: "pypi", Limit: 200}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, listDone("big"))
	l, _ := listOf(r, "big")
	raw, _ := json.Marshal(l)
	if len(raw) > transfer.MaxCacheListResultBytes {
		t.Fatalf("result encodes to %d bytes", len(raw))
	}
	if len(l.Entries) == 0 || len(l.Entries) >= 200 || l.Next != l.Entries[len(l.Entries)-1].Key || l.Next == last || l.Matched != 200 {
		t.Fatalf("entries %d next %q matched %d", len(l.Entries), l.Next, l.Matched)
	}
}

func TestCacheListInvalidSource(t *testing.T) {
	e := newSvc(t, nil)
	m := section(true)
	cases := [][]transfer.MirrorCacheList{
		{{ID: "bad", Source: "../x"}, {ID: "longprefix", Source: "pypi", Prefix: strings.Repeat("p", 1025)}},
		{{ID: "longafter", Source: "pypi", After: strings.Repeat("p", 1025)}},
	}
	for _, lists := range cases {
		m.CacheLists = lists
		e.s.Apply(docOf(m))
		for _, l := range lists {
			r := waitReport(t, e.s, listDone(l.ID))
			if got, _ := listOf(r, l.ID); got.State != "failed" || got.Code != "mirror.config_invalid" || got.Entries == nil {
				t.Fatalf("%s = %+v", l.ID, got)
			}
		}
	}
}

// TestReportPassesBudgetMinusLists: the prefill part of the report shrinks
// by the size of the cache list results.
func TestReportPassesBudgetMinusLists(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	big := func(id string) transfer.MirrorPrefillResult {
		paths := make([]string, 0, 2000)
		for i := range 2000 {
			paths = append(paths, strings.Repeat("p", 50)+string(rune('a'+i%26))+strings.Repeat("q", i/26%90))
		}
		return transfer.MirrorPrefillResult{RunID: id, State: "done", Entries: []transfer.MirrorPrefillEntryResult{}, Artifacts: []transfer.MirrorArtifacts{{Source: "pypi", Paths: paths}}}
	}
	e.s.mu.Lock()
	for _, id := range []string{"a", "b", "c"} {
		e.s.prefill.order = append(e.s.prefill.order, id)
		e.s.prefill.byID[id] = &job[transfer.MirrorPrefillResult]{result: big(id)}
	}
	e.s.mu.Unlock()
	one := func(r transfer.Report) int {
		n := 0
		for _, p := range r.Mirror.Prefill {
			if p.State == "done" {
				n++
			}
		}
		return n
	}
	before := one(e.s.Report())
	e.s.mu.Lock()
	e.s.lists.order = []string{"l"}
	e.s.lists.byID["l"] = &job[transfer.MirrorCacheListResult]{result: transfer.MirrorCacheListResult{
		ID: "l", State: "done", Entries: []transfer.MirrorCacheEntry{{Key: strings.Repeat("k", 500<<10)}},
	}}
	e.s.mu.Unlock()
	rep := e.s.Report()
	if after := one(rep); after >= before {
		t.Fatalf("whole prefill results: %d before, %d after the lists took budget", before, after)
	}
	if len(rep.Mirror.CacheLists) != 1 {
		t.Fatal("list result missing")
	}
}

// TestCacheListsHeldAtMost: only maxHeldLists lists are answered at a time;
// the rest are answered once a held one leaves the document.
func TestCacheListsHeldAtMost(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	putEntry(t, e.s.st, "files/a.whl", store.KindArtifact, store.OriginOnDemand, "a", false)
	m := section(true)
	m.CacheLists = []transfer.MirrorCacheList{{ID: "l1", Source: "pypi"}, {ID: "l2", Source: "pypi"}, {ID: "l3", Source: "pypi"}}
	e.s.Apply(docOf(m))
	r := e.s.Report().Mirror
	if len(r.CacheLists) != maxHeldLists || maxHeldLists != 2 {
		t.Fatalf("held %d lists, want %d (2)", len(r.CacheLists), maxHeldLists)
	}
	if _, ok := listOf(r, "l3"); ok {
		t.Fatal("the third list was answered")
	}
	m.CacheLists = m.CacheLists[1:] // l1 leaves
	e.s.Apply(docOf(m))
	r = e.s.Report().Mirror
	if _, ok := listOf(r, "l3"); !ok || len(r.CacheLists) != 2 {
		t.Fatalf("l3 not answered after l1 left: %+v", r.CacheLists)
	}
}

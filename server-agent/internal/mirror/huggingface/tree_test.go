// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package huggingface

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"testing"
)

const keySHA = "4b2c8f0e1d3a5b6c7d8e9f0a1b2c3d4e5f607182"

func TestKeysAreCanonical(t *testing.T) {
	if got, want := TreeKey("models", "org/m", keySHA, "", TreeQuery{Recursive: true}), "api/models/org/m/tree/"+keySHA+"?expand=false&recursive=true"; got != want {
		t.Errorf("TreeKey = %q, want %q", got, want)
	}
	if got, want := TreeKey("datasets", "org/d", keySHA, "data/sub", TreeQuery{Expand: true, Cursor: "a+b/c", Limit: 50}),
		"api/datasets/org/d/tree/"+keySHA+"/data/sub?cursor=a%2Bb%2Fc&expand=true&limit=50&recursive=false"; got != want {
		t.Errorf("TreeKey with every parameter = %q, want %q", got, want)
	}
	if got, want := ResolveKey("datasets", "org/d", keySHA, "a/b"), "datasets/org/d/resolve/"+keySHA+"/a/b"; got != want {
		t.Errorf("ResolveKey = %q, want %q", got, want)
	}
	if got, want := ResolveKey("models", "gpt2", keySHA, "config.json"), "gpt2/resolve/"+keySHA+"/config.json"; got != want {
		t.Errorf("ResolveKey = %q, want %q", got, want)
	}
	if got, want := RevisionKey("models", "org/m", "main"), "api/models/org/m/revision/main"; got != want {
		t.Errorf("RevisionKey = %q, want %q", got, want)
	}
}

func TestValidRepoAndRevision(t *testing.T) {
	for repo, ok := range map[string]bool{
		"gpt2": true, "org/m": true, "Org-1/m_2.v3": true,
		"": false, "/m": false, "org/": false, "a/b/c": false, ".org/m": false, "org/-m": false,
		strings.Repeat("a", 96) + "/m": true, strings.Repeat("a", 97) + "/m": false,
	} {
		if ValidRepo(repo) != ok {
			t.Errorf("ValidRepo(%q) = %v, want %v", repo, !ok, ok)
		}
	}
	for rev, ok := range map[string]bool{
		"main": true, "refs/pr/1": true, "v1.0": true, keySHA: true,
		"": false, "a..b": false, "../x": false, "a b": false, "a?b": false, strings.Repeat("a", 128): true, strings.Repeat("a", 129): false,
	} {
		if ValidRevision(rev) != ok {
			t.Errorf("ValidRevision(%q) = %v, want %v", rev, !ok, ok)
		}
	}
}

func TestTreeQueryParsing(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                    "expand=false&recursive=false",
		"recursive=True&expand=FALSE":         "expand=false&recursive=true",
		"recursive=1&expand=0&foo=bar":        "expand=false&recursive=true",
		"cursor=abc&limit=1000":               "cursor=abc&expand=false&limit=1000&recursive=false",
		"cursor=&expand=tRuE":                 "expand=true&recursive=false",
		"recursive=true&recursive=false":      "", // repeated
		"recursive=yes":                       "",
		"limit=0":                             "",
		"limit=1001":                          "",
		"limit=x":                             "",
		"cursor=" + strings.Repeat("c", 2048): "cursor=" + strings.Repeat("c", 2048) + "&expand=false&recursive=false",
		"cursor=" + strings.Repeat("c", 2049): "",
		"cursor=a%20b":                        "",
	} {
		v, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatal(err)
		}
		q, ok := ParseTreeQuery(v)
		got := ""
		if ok {
			got = q.Encode()
		}
		if got != want {
			t.Errorf("ParseTreeQuery(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNextLinkParsing(t *testing.T) {
	for link, want := range map[string]string{
		`<https://huggingface.co/api/models/org/m/tree/` + keySHA + `?recursive=True&expand=False&cursor=abc>; rel="next"`: "cursor=abc&expand=false&recursive=true",
		`<?cursor=abc&expand=false&recursive=false>; rel="next"`:                                                           "cursor=abc&expand=false&recursive=false",
		`<https://other.example/x?cursor=z&secret=1>; rel=next`:                                                            "cursor=z&expand=false&recursive=false",
		`<https://h/x?cursor=p>; rel="prev", <https://h/x?cursor=n>; rel="next"`:                                           "cursor=n&expand=false&recursive=false",
		`<https://h/x?cursor=p>; rel="prev"`:                                                                               "",
		`<https://h/x?limit=0&cursor=n>; rel="next"`:                                                                       "error",
		`<https://h/x?cursor=` + strings.Repeat("c", 2049) + `>; rel="next"`:                                               "error",
		`<%zz>; rel="next"`: "error",
		``:                  "",
	} {
		q, ok, err := nextTreeQuery(link)
		got := ""
		switch {
		case err != nil:
			got = "error"
		case ok:
			got = q.Encode()
		}
		if got != want {
			t.Errorf("nextTreeQuery(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestStripXetHash(t *testing.T) {
	out, _, err := stripXetHash([]byte(`[{"path":"a","xetHash":"x","lfs":{"oid":"o"}},{"path":"b"}]`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "xetHash") || !strings.Contains(string(out), `"lfs":{"oid":"o"}`) {
		t.Fatalf("out = %s", out)
	}
	if _, _, err := stripXetHash([]byte(`{"error":"x"}`), nil); err == nil {
		t.Fatal("a non-array page was accepted")
	}
}

// TestResolveEndlessListingIsUpstreamFailure: a listing that never ends -- a
// page naming itself, a longer cycle, or more than maxPages pages -- is an
// upstream failure (502), never EntryNotFound: huggingface_hub records an
// EntryNotFound as a missing file (.no_exist) and stops asking.
func TestResolveEndlessListingIsUpstreamFailure(t *testing.T) {
	// A short page bound keeps the chain case fast; no test of this
	// package runs in parallel, so the change is not seen elsewhere.
	saved := maxPages
	maxPages = 5
	t.Cleanup(func() { maxPages = saved })
	treeURL := hub + "/api/models/org/m/tree/" + shaA
	link := func(cursor string) string {
		return `<https://huggingface.co/api/models/org/m/tree/` + shaA + `?recursive=false&expand=false&cursor=` + cursor + `>; rel="next"`
	}
	page := func(cursor string) string {
		if cursor == "" {
			return treeURL + "?expand=false&recursive=false"
		}
		return treeURL + "?cursor=" + cursor + "&expand=false&recursive=false"
	}
	for name, setup := range map[string]func(e *hfEnv){
		"self": func(e *hfEnv) {
			e.up.set(page("abc"), ok([]byte(`[]`), "Link", link("abc")))
		},
		"cycle": func(e *hfEnv) {
			e.up.set(page("abc"), ok([]byte(`[]`), "Link", link("def")))
			e.up.set(page("def"), ok([]byte(`[]`), "Link", link("abc")))
		},
		"too many pages": func(e *hfEnv) {
			e.up.set(page("abc"), ok([]byte(`[]`), "Link", link("p0")))
			for i := range maxPages {
				e.up.set(page(fmt.Sprintf("p%d", i)), ok([]byte(`[]`), "Link", link(fmt.Sprintf("p%d", i+1))))
			}
		},
	} {
		e := newHFEnv(t)
		e.repoAt(t, shaA)
		setup(e)
		a := e.do(t, http.MethodHead, "org/m/resolve/main/absent.bin", nil)
		if a.status != 502 || a.header.Get("X-Error-Code") != "" {
			t.Errorf("%s: %d %v, want 502 without an error code", name, a.status, a.header)
		}
		if name != "too many pages" && e.up.countPrefix(treeURL) > 4 {
			t.Errorf("%s: %d tree requests, want the cycle stopped early", name, e.up.countPrefix(treeURL))
		}
	}
	// A listing whose last page has no next link ends: EntryNotFound.
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	if a := e.do(t, http.MethodHead, "org/m/resolve/main/absent.bin", nil); a.status != 404 || a.header.Get("X-Error-Code") != "EntryNotFound" {
		t.Errorf("ended listing: %d %v", a.status, a.header)
	}
}

// TestTreePagesParsedOnce: a resolve's HEAD and GET look the file up in the
// tree pages once; the second lookup takes the parsed pages from memory
// instead of re-reading and re-parsing the store. A cache delete of a page
// (or any change of the stored entry) makes the next lookup read it again.
func TestTreePagesParsedOnce(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	a := New().(adapter)
	h := a.Handler(mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginOnDemand})
	do := func(method string) int {
		req := httptest.NewRequest(method, "/org/m/resolve/main/tokenizer.json", http.NoBody)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := do(http.MethodHead); c != 200 {
		t.Fatalf("HEAD %d", c)
	}
	if got := a.pages.parsed.Load(); got != 2 {
		t.Fatalf("first lookup parsed %d pages, want 2", got)
	}
	if c := do(http.MethodGet); c != 200 {
		t.Fatalf("GET %d", c)
	}
	if got := a.pages.parsed.Load(); got != 2 {
		t.Fatalf("second lookup parsed %d pages, want none more (2)", got)
	}
	// Another handler of the adapter (the prefill one) shares the pages.
	h = a.Handler(mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginPrefill})
	if c := do(http.MethodHead); c != 200 || a.pages.parsed.Load() != 2 {
		t.Fatalf("prefill handler: %d, parsed %d", c, a.pages.parsed.Load())
	}
	if _, _, err := e.st.Remove("hf", TreeKey("models", "org/m", shaA, "", TreeQuery{Cursor: "abc"})); err != nil {
		t.Fatal(err)
	}
	if c := do(http.MethodHead); c != 200 {
		t.Fatalf("HEAD after the page delete %d", c)
	}
	if got := a.pages.parsed.Load(); got != 3 {
		t.Fatalf("after a page delete parsed %d pages, want 3 (the deleted one again)", got)
	}
}

// TestTreePageCacheBound: the cache holds at most its bound of entries in
// total -- each page costs its files plus one -- dropping the least recently
// used pages; a page larger than the bound is not kept.
func TestTreePageCacheBound(t *testing.T) {
	c := newTreePageCache(6)
	pg := func(n int) *treePageInfo {
		files := map[string]treeEntry{}
		for i := range n {
			files[fmt.Sprint(i)] = treeEntry{}
		}
		return &treePageInfo{files: files}
	}
	c.put("s", "a", pg(2))
	c.put("s", "b", pg(2))
	if c.get("s", "a") == nil { // a is now the most recent
		t.Fatal("a missing")
	}
	c.put("s", "c", pg(2))
	if c.get("s", "b") != nil || c.get("s", "a") == nil || c.get("s", "c") == nil {
		t.Fatal("the least recently used page was not the one dropped")
	}
	c.put("s", "big", pg(6))
	if c.get("s", "big") != nil || c.get("s", "a") == nil {
		t.Fatal("a page over the bound was kept or evicted the others")
	}
	if c.get("t", "a") != nil {
		t.Fatal("pages are not keyed by source")
	}
	// Pages without files (a directory-only or empty last page) are not
	// free: each costs one, so many of them stay within the bound.
	for i := range 100 {
		c.put("s", fmt.Sprintf("empty%d", i), pg(0))
	}
	if c.n > c.max || c.order.Len() > c.max {
		t.Fatalf("zero-file pages: cost %d, %d pages, bound %d", c.n, c.order.Len(), c.max)
	}
}

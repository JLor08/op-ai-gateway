// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/huggingface"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strings"
	"sync"
	"testing"
)

const hfSHA = "4b2c8f0e1d3a5b6c7d8e9f0a1b2c3d4e5f607182"

// answer is one canned answer of the fake routed endpoint.
type answer struct {
	status int
	holder string
	header map[string]string
	body   string
}

// routed is a fake internal endpoint answering exact routes below
// /r/<token>/: keyed by the escaped path and the sorted query
// ("<path>?<url.Values.Encode()>", or the path alone without a query).
type routed struct {
	srv *httptest.Server

	mu     sync.Mutex
	routes map[string]answer
	got    []string      // route keys of every request, in order
	hdrs   []http.Header // their headers
}

func newRouted(t *testing.T) *routed {
	t.Helper()
	e := &routed{routes: map[string]answer{}}
	e.srv = httptest.NewServer(e)
	t.Cleanup(e.srv.Close)
	return e
}

func (e *routed) base() string { return e.srv.URL + "/r/" + token + "/" }

func (e *routed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/r/"+token+"/")
	if !ok || r.Method != http.MethodGet {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if q := r.URL.Query(); len(q) > 0 {
		rest += "?" + q.Encode()
	}
	e.mu.Lock()
	e.got = append(e.got, rest)
	e.hdrs = append(e.hdrs, r.Header.Clone())
	a, found := e.routes[rest]
	e.mu.Unlock()
	if !found {
		w.Header().Set(mirror.HeaderHolder, "")
		http.NotFound(w, r)
		return
	}
	w.Header().Set(mirror.HeaderHolder, a.holder)
	for k, v := range a.header {
		w.Header().Set(k, v)
	}
	if a.status != 0 {
		w.WriteHeader(a.status)
	}
	_, _ = w.Write([]byte(a.body))
}

func (e *routed) set(route string, a answer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.routes[route] = a
}

func (e *routed) requests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.got)
}

// requestsWith returns the requests whose route key starts with prefix.
func (e *routed) requestsWith(prefix string) []string {
	var out []string
	for _, r := range e.requests() {
		if strings.HasPrefix(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

// header returns the headers of the first request of route.
func (e *routed) header(t *testing.T, route string) http.Header {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, r := range e.got {
		if r == route {
			return e.hdrs[i]
		}
	}
	t.Fatalf("no request of %q in %q", route, e.got)
	return nil
}

func treeJSON(t *testing.T, paths ...string) string {
	t.Helper()
	var out []map[string]any
	for _, p := range paths {
		typ := "file"
		if strings.HasSuffix(p, "/") {
			typ, p = "directory", strings.TrimSuffix(p, "/")
		}
		out = append(out, map[string]any{"type": typ, "oid": strings.Repeat("1", 40), "size": 1, "path": p})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// hfRepo serves revision main of org/m on source src at hfSHA with one
// tree page listing paths, and every file of the listing.
func hfRepo(t *testing.T, e *routed, src string, paths ...string) {
	t.Helper()
	e.set(src+"/api/models/org/m/revision/main", answer{body: `{"id":"org/m","sha":"` + hfSHA + `"}`})
	e.set(src+"/"+treeRoute(""), answer{body: treeJSON(t, paths...)})
	for _, p := range paths {
		if !strings.HasSuffix(p, "/") {
			e.set(src+"/"+huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, p), answer{holder: "srv-b"})
		}
	}
}

// treeRoute is the route key of the recursive tree page with cursor.
func treeRoute(cursor string) string {
	return huggingface.TreeKey(huggingface.KindModels, "org/m", hfSHA, "", huggingface.TreeQuery{Recursive: true, Cursor: cursor})
}

func hfSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Primary: true},
		{Name: "hf", Type: "huggingface", Primary: true},
	}
}

func hfRun(sources []transfer.MirrorRouteSource, specs ...string) transfer.MirrorPrefillRun {
	pr := transfer.MirrorPrefillRun{RunID: "run-1", Target: map[string]string{}, Sources: sources}
	for i, s := range specs {
		pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: i, Type: "huggingface", Spec: s})
	}
	return pr
}

func hfSpecJSON(include, exclude string) string {
	return `{"repo":"org/m","repo_type":"model","revision":"main","include":` + include + `,"exclude":` + exclude + `}`
}

func newHTTPRunner() *Runner { return New(Options{}) }

func wantCode(t *testing.T, res transfer.MirrorPrefillResult, index int, code string) {
	t.Helper()
	got := entryOf(t, res, index)
	if got.State != "failed" || got.Code != code || got.Message != messages[code] || got.Message == "" {
		t.Fatalf("entry %d = %+v, want failed %q with its message", index, got, code)
	}
}

func TestHFEntryFetchesMatchingFiles(t *testing.T) {
	e := newRouted(t)
	hfRepo(t, e, "hf", "config.json", "onnx/", "model.safetensors", "pytorch_model.bin", "onnx/model.onnx")
	e.set("hf/"+huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, "config.json"), answer{holder: ""})
	res, progress := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*.json","*.safetensors"]`, `["onnx/"]`)), e.base())
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v", res)
	}
	resolve := func(p string) string { return huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, p) }
	if got, want := e.requestsWith("hf/org/m/resolve/"), []string{"hf/" + resolve("config.json"), "hf/" + resolve("model.safetensors")}; !slices.Equal(got, want) {
		t.Fatalf("resolve requests %q, want %q", got, want)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "hf", Paths: []string{huggingface.RevisionKey(huggingface.KindModels, "org/m", "main"), treeRoute(""), resolve("config.json")}},
		{Source: "hf", HolderServerID: "srv-b", Paths: []string{resolve("model.safetensors")}},
	})
	// A report after each file, then the entry's.
	if len(progress) != 3 {
		t.Fatalf("progress reports = %d, want 3", len(progress))
	}
	first := progress[0]
	if first.State != "running" || len(first.Entries) != 0 || countPaths(first.Artifacts) != 3 {
		t.Fatalf("first file report %+v", first)
	}
	if countPaths(progress[1].Artifacts) != 4 || len(progress[2].Entries) != 1 {
		t.Fatalf("later reports %+v / %+v", progress[1], progress[2])
	}
}

func countPaths(groups []transfer.MirrorArtifacts) int {
	n := 0
	for _, g := range groups {
		n += len(g.Paths)
	}
	return n
}

// TestHFEntryDataset: a dataset is read from the datasets routes, a
// revision with "/" is sent as one escaped segment and not reported, and
// file paths are escaped per segment.
func TestHFEntryDataset(t *testing.T) {
	e := newRouted(t)
	e.set("hf/api/datasets/org/d/revision/refs%2Fpr%2F1", answer{body: `{"sha":"` + hfSHA + `"}`})
	tree := huggingface.TreeKey(huggingface.KindDatasets, "org/d", hfSHA, "", huggingface.TreeQuery{Recursive: true})
	e.set("hf/"+tree, answer{body: treeJSON(t, "data/train part.csv")})
	e.set("hf/datasets/org/d/resolve/"+hfSHA+"/data/train%20part.csv", answer{})
	spec := `{"repo":"org/d","repo_type":"dataset","revision":"refs/pr/1","include":["data/*"],"exclude":[]}`
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), spec), e.base())
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v, requests %q", res, e.requests())
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "hf", Paths: []string{tree, huggingface.ResolveKey(huggingface.KindDatasets, "org/d", hfSHA, "data/train part.csv")}},
	})
}

func TestHFEntryFollowsPagination(t *testing.T) {
	e := newRouted(t)
	hfRepo(t, e, "hf", "a.json")
	// Page 1 links absolutely below the base (a local handler's link),
	// page 2 relatively (a peer's link), page 3 ends the listing.
	next := e.base() + "hf/api/models/org/m/tree/" + hfSHA + "?recursive=true&expand=false&cursor=c2"
	e.set("hf/"+treeRoute(""), answer{body: treeJSON(t, "a.json"), header: map[string]string{"Link": "<" + next + `>; rel="next"`}})
	e.set("hf/"+treeRoute("c2"), answer{body: treeJSON(t, "b.json"), header: map[string]string{"Link": `<?cursor=c3&expand=false&recursive=true>; rel="next"`}})
	e.set("hf/"+treeRoute("c3"), answer{body: treeJSON(t, "c.json", "d.bin")})
	for _, p := range []string{"b.json", "c.json"} {
		e.set("hf/"+huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, p), answer{})
	}
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*.json"]`, `[]`)), e.base())
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v, requests %q", res, e.requests())
	}
	if got := e.requestsWith("hf/org/m/resolve/"); len(got) != 3 {
		t.Fatalf("resolve requests %q, want the three json files", got)
	}
	var paths []string
	for _, g := range res.Artifacts {
		paths = append(paths, g.Paths...)
	}
	for _, k := range []string{treeRoute(""), treeRoute("c2"), treeRoute("c3")} {
		if !slices.Contains(paths, k) {
			t.Errorf("tree page %q not reported in %q", k, paths)
		}
	}

	// A next link that leaves the base (another host, another token,
	// another repository) or whose tree query does not parse (a repeated
	// cursor) fails the entry before any file.
	for _, bad := range []string{
		"http://elsewhere.example/r/" + token + "/hf/api/models/org/m/tree/" + hfSHA + "?cursor=c2&expand=false&recursive=true",
		e.srv.URL + "/r/other-token/hf/api/models/org/m/tree/" + hfSHA + "?cursor=c2&expand=false&recursive=true",
		e.base() + "hf/api/models/org/other/tree/" + hfSHA + "?cursor=c2&expand=false&recursive=true",
		e.base() + "hf/api/models/org/m/tree/" + hfSHA + "?cursor=c2&cursor=c3",
	} {
		e2 := newRouted(t)
		hfRepo(t, e2, "hf", "a.json")
		bad = strings.Replace(bad, e.srv.URL, e2.srv.URL, 1)
		e2.set("hf/"+treeRoute(""), answer{body: treeJSON(t, "a.json"), header: map[string]string{"Link": "<" + bad + `>; rel="next"`}})
		res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*.json"]`, `[]`)), e2.base())
		wantCode(t, res, 0, "mirror.upstream_failed")
		if got := e2.requestsWith("hf/org/m/resolve/"); len(got) != 0 {
			t.Fatalf("next %q: files fetched %q", bad, got)
		}
	}
}

// TestHFEntryCyclicListingFails: a next link back to a page already read
// would loop; the listing is incomplete, so the entry fails before any file
// instead of prefilling the files seen so far.
func TestHFEntryCyclicListingFails(t *testing.T) {
	e := newRouted(t)
	hfRepo(t, e, "hf", "a.json")
	e.set("hf/"+treeRoute(""), answer{body: treeJSON(t, "a.json"), header: map[string]string{"Link": `<?cursor=c2&expand=false&recursive=true>; rel="next"`}})
	e.set("hf/"+treeRoute("c2"), answer{body: treeJSON(t, "b.json"), header: map[string]string{"Link": `<?expand=false&recursive=true>; rel="next"`}})
	e.set("hf/"+huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, "b.json"), answer{})
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*.json"]`, `[]`)), e.base())
	wantCode(t, res, 0, "mirror.upstream_failed")
	if got := e.requestsWith("hf/api/models/org/m/tree/"); len(got) != 2 {
		t.Fatalf("tree requests %q, want each page once", got)
	}
	if got := e.requestsWith("hf/org/m/resolve/"); len(got) != 0 {
		t.Fatalf("files fetched %q", got)
	}
}

// TestHFEntryNoPrimarySource: the type's primary source is used, else its
// first; a run without a huggingface source has none.
func TestHFEntryNoPrimarySource(t *testing.T) {
	e := newRouted(t)
	res, _ := run(t, newHTTPRunner(), hfRun([]transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}}, hfSpecJSON(`["*"]`, `[]`)), e.base())
	wantCode(t, res, 0, "mirror.prefill_no_source")
	if got := e.requests(); len(got) != 0 {
		t.Fatalf("requests %q", got)
	}

	for _, c := range []struct {
		sources []transfer.MirrorRouteSource
		want    string
	}{
		{[]transfer.MirrorRouteSource{{Name: "hub-a", Type: "huggingface"}, {Name: "hub-b", Type: "huggingface"}}, "hub-a"},
		{[]transfer.MirrorRouteSource{{Name: "hub-a", Type: "huggingface"}, {Name: "hub-b", Type: "huggingface", Primary: true}}, "hub-b"},
	} {
		e := newRouted(t)
		hfRepo(t, e, c.want, "config.json")
		res, _ := run(t, newHTTPRunner(), hfRun(c.sources, hfSpecJSON(`["*"]`, `[]`)), e.base())
		if entryOf(t, res, 0).State != "ok" || len(res.Artifacts) == 0 || res.Artifacts[0].Source != c.want {
			t.Fatalf("want source %s: %+v, requests %q", c.want, res, e.requests())
		}
	}
}

func TestHFEntryNoMatch(t *testing.T) {
	e := newRouted(t)
	hfRepo(t, e, "hf", "config.json", "model.safetensors")
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*.gguf"]`, `[]`)), e.base())
	wantCode(t, res, 0, "mirror.prefill_no_match")
	if got := e.requestsWith("hf/org/m/resolve/"); len(got) != 0 {
		t.Fatalf("files fetched %q", got)
	}
	// Everything excluded is no match too.
	res, _ = run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*"]`, `["*.json","*.safetensors"]`)), e.base())
	wantCode(t, res, 0, "mirror.prefill_no_match")
}

func TestHFEntryGated(t *testing.T) {
	e := newRouted(t)
	e.set("hf/api/models/org/m/revision/main", answer{status: http.StatusUnauthorized, body: `{"error":"gated"}`})
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*"]`, `[]`)), e.base())
	wantCode(t, res, 0, "mirror.prefill_access_denied")
	if res.State != "failed" || res.Code != "mirror.prefill_access_denied" {
		t.Fatalf("run %+v", res)
	}
}

// TestHFEntryStatusMapping: how endpoint answers map to entry codes. A
// miss offline is an upstream failure, not a missing repository.
func TestHFEntryStatusMapping(t *testing.T) {
	codeBody := func(c string) string { return `{"code":"` + c + `"}` }
	for _, c := range []struct {
		name string
		a    answer
		want string
	}{
		{"not found", answer{status: 404, body: `{"error":"Repository not found"}`}, "mirror.prefill_not_found"},
		{"miss offline", answer{status: 404, header: map[string]string{mirror.HeaderMirror: mirror.MissOffline}, body: "not found"}, "mirror.upstream_failed"},
		{"forbidden", answer{status: 403}, "mirror.prefill_access_denied"},
		{"upstream", answer{status: 502, body: codeBody("mirror.upstream_failed")}, "mirror.upstream_failed"},
		{"integrity", answer{status: 502, body: codeBody("mirror.integrity_failed")}, "mirror.integrity_failed"},
		{"no commit", answer{body: `{"sha":"main"}`}, "mirror.upstream_failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newRouted(t)
			e.set("hf/api/models/org/m/revision/main", c.a)
			res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*"]`, `[]`)), e.base())
			wantCode(t, res, 0, c.want)
		})
	}
}

// TestHFEntryTriesEveryFile: a failing file does not stop the others; the
// entry fails with the first failure's code.
func TestHFEntryTriesEveryFile(t *testing.T) {
	e := newRouted(t)
	hfRepo(t, e, "hf", "a.bin", "b.bin", "c.bin", "d.bin")
	resolve := func(p string) string {
		return "hf/" + huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, p)
	}
	e.set(resolve("a.bin"), answer{status: 502, body: `{"code":"mirror.integrity_failed"}`})
	e.set(resolve("c.bin"), answer{status: 404})
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*"]`, `[]`)), e.base())
	wantCode(t, res, 0, "mirror.integrity_failed")
	if got := e.requestsWith("hf/org/m/resolve/"); len(got) != 4 {
		t.Fatalf("resolve requests %q, want all four", got)
	}
	var stored []string
	for _, g := range res.Artifacts {
		stored = append(stored, g.Paths...)
	}
	for _, p := range []string{"b.bin", "d.bin"} {
		if !slices.Contains(stored, huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, p)) {
			t.Errorf("%s not reported in %q", p, stored)
		}
	}
	for _, p := range []string{"a.bin", "c.bin"} {
		if slices.Contains(stored, huggingface.ResolveKey(huggingface.KindModels, "org/m", hfSHA, p)) {
			t.Errorf("failed %s reported", p)
		}
	}
}

func TestHFSpecInvalid(t *testing.T) {
	e := newRouted(t)
	specs := []string{
		`{"repo":"a/b/c","include":["*"]}`,
		`{"repo":"a/b"}`,
		`{"repo":"a/b","include":[]}`,
		`{"repo":"a/b","include":["*"],"x":1}`,
		`{"repo":"a/b","repo_type":"space","include":["*"]}`,
		`{"repo":"a/b","revision":"a..b","include":["*"]}`,
		`{"repo":"a/b","include":[""]}`,
		`{"repo":"a/b","include":["a` + "\n" + `"]}`,
		`{"repo":"a/b","include":["*"]} trailing`,
		`not json`,
		`{"repo":"a/b","include":["*"],"exclude":[` + strings.Repeat(`"x",`, 32) + `"x"]}`,
		`{"repo":"a/b","include":["` + strings.Repeat("x", 201) + `"]}`,
	}
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), specs...), e.base())
	for i := range specs {
		wantCode(t, res, i, "mirror.prefill_spec_invalid")
	}
	if got := e.requests(); len(got) != 0 {
		t.Fatalf("requests %q", got)
	}
}

// TestHFSpecDefaults: repo_type defaults to model and revision to main.
func TestHFSpecDefaults(t *testing.T) {
	e := newRouted(t)
	hfRepo(t, e, "hf", "config.json")
	res, _ := run(t, newHTTPRunner(), hfRun(hfSources(), `{"repo":"org/m","include":["*.json"]}`), e.base())
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v, requests %q", res, e.requests())
	}
}

// TestHFEntryTooLargeStops: when the artifacts outgrow the report bound in
// the middle of an entry, the run ends there failed with
// mirror.prefill_too_large; no further file is fetched and no report is
// over the bound.
func TestHFEntryTooLargeStops(t *testing.T) {
	e := newRouted(t)
	tag := strings.Repeat("a", 200)
	var paths []string
	for i := range 3000 {
		paths = append(paths, fmt.Sprintf("f%04d-%s.bin", i, tag))
	}
	hfRepo(t, e, "hf", paths...)
	res, progress := run(t, newHTTPRunner(), hfRun(hfSources(), hfSpecJSON(`["*"]`, `[]`), hfSpecJSON(`["*"]`, `[]`)), e.base())
	if res.State != "failed" || res.Code != transfer.CodePrefillTooLarge || len(res.Artifacts) != 0 {
		t.Fatalf("result %s %q artifacts=%d", res.State, res.Code, len(res.Artifacts))
	}
	if n := len(e.requestsWith("hf/org/m/resolve/")); n == 0 || n >= len(paths) {
		t.Fatalf("resolve requests = %d of %d, want the run to stop early", n, len(paths))
	}
	if n := len(e.requestsWith("hf/api/models/org/m/revision/")); n != 1 {
		t.Fatalf("revision requests = %d, want 1 (the second entry does not run)", n)
	}
	if len(progress) == 0 {
		t.Fatal("no progress reports")
	}
	// The artifacts only grow, so the last report is the largest.
	if raw, _ := json.Marshal(progress[len(progress)-1].Artifacts); len(raw) > transfer.MaxPrefillArtifactBytes {
		t.Fatalf("progress with %d artifact bytes", len(raw))
	}
}

// TestArtifactsSizeIsTheEncodedLength: the kept size equals the JSON length
// of the list, whatever the paths hold.
func TestArtifactsSizeIsTheEncodedLength(t *testing.T) {
	a := &artifacts{seen: map[string]bool{}, groups: map[string]int{}}
	check := func() {
		t.Helper()
		raw, err := json.Marshal(a.list())
		if err != nil {
			t.Fatal(err)
		}
		if a.size != len(raw) {
			t.Fatalf("size %d, encoded %d (%s)", a.size, len(raw), raw)
		}
	}
	a.add("hf", "", "api/models/org/m/tree/x?cursor=a%2Bb&expand=false&recursive=true")
	check()
	a.add("hf", "", "a<b>&c\"d\\e f\x01g ä.bin")
	check()
	a.add("hf", "srv-<b>", "x")
	a.add("files", "", "o/r/releases/download/v1/my file.tar.gz")
	a.add("hf", "", "a<b>&c\"d\\e f\x01g ä.bin") // a repeat changes nothing
	check()
}

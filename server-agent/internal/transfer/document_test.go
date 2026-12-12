// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestScriptedJobReportWire pins the wire names a scripted install adds: the
// scripting phase, the script log and the snapshot digest, all omitted when
// empty.
func TestScriptedJobReportWire(t *testing.T) {
	if PhaseScripting != "scripting" {
		t.Fatalf("PhaseScripting = %q", PhaseScripting)
	}
	raw, err := json.Marshal(JobReport{JobID: "j", Phase: PhaseScripting, ScriptLog: "log", Result: &JobResult{SnapshotDigest: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"phase":"scripting"`, `"script_log":"log"`, `"snapshot_digest":"d"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s lacks %s", raw, want)
		}
	}
	raw, _ = json.Marshal(JobReport{JobID: "j", Phase: PhaseDone, Result: &JobResult{Path: "/p"}})
	if strings.Contains(string(raw), "script_log") || strings.Contains(string(raw), "snapshot_digest") {
		t.Fatalf("empty script fields travel: %s", raw)
	}
}

// mirrorDoc carries both mirror sections with every list present, the shape
// the gateway sends.
const mirrorDoc = `{"etag":"m1",` +
	`"storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[],` +
	`"mirror":{"internet":true,"retention":{"mode":"lru","max_bytes":1024},` +
	`"sources":[{"name":"pypi","type":"pypi","config":{"base_url":"https://pypi.org/simple/"},"redirect_hosts":["files.pythonhosted.org"],"credential_env":"PYPI_TOKEN"}],` +
	`"keys":[{"key_sha256":"aa","kind":"ai","server_id":"s1","sources":["pypi"]}],` +
	`"peer_key":"PEER-KEY-VALUE",` +
	`"prefill":[{"run_id":"r1","target":{"platform":"linux-x86_64"},"sources":[{"name":"pypi","type":"pypi","primary":true,"endpoints":[]}],"entries":[{"index":0,"type":"pypi","spec":"torch==2.5"}]}],` +
	`"fills":[{"run_id":"r1","source":"pypi","paths":["files/torch/x.whl"],"holder":{"server_id":"s2","host":"10.0.0.3","port":8700,"tls":true,"server_name":"s2.example"}}],` +
	`"cache_deletes":[{"id":"d1","source":"pypi","prefix":"files/"}],"cache_entry_deletes":[{"id":"e1","source":"pypi","key":"files/x.whl"}],"cache_lists":[]}},` +
	`"mirror":{"read_key":"READ-KEY-VALUE","container_access":true,"sources":[{"name":"pypi","type":"pypi","primary":true,"endpoints":[{"server_id":"s2","host":"10.0.0.3","port":8700,"tls":false}]}]}}`

// TestParseDocumentMirrorSections round-trips both mirror sections through
// parseDocument and marshalDocument byte for byte, and normalises every list
// a gateway may omit to [].
func TestParseDocumentMirrorSections(t *testing.T) {
	doc, err := parseDocument([]byte(mirrorDoc))
	if err != nil {
		t.Fatal(err)
	}
	m := doc.Storage.Mirror
	if m == nil || !m.Internet || m.Retention.Mode != "lru" || m.Retention.MaxBytes != 1024 || m.PeerKey != "PEER-KEY-VALUE" ||
		m.Sources[0].CredentialEnv != "PYPI_TOKEN" || m.Keys[0].KeySHA256 != "aa" || m.Prefill[0].Entries[0].Spec != "torch==2.5" ||
		m.Fills[0].Holder.ServerID != "s2" || m.CacheDeletes[0].Prefix != "files/" {
		t.Fatalf("storage.mirror = %+v", m)
	}
	if c := doc.Mirror; c == nil || c.ReadKey != "READ-KEY-VALUE" || !c.ContainerAccess || c.Sources[0].Endpoints[0].Port != 8700 || c.Sources[0].Endpoints[0].TLS {
		t.Fatalf("mirror = %+v", doc.Mirror)
	}
	raw, err := marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != mirrorDoc {
		t.Fatalf("round trip changed the document:\n got %s\nwant %s", raw, mirrorDoc)
	}

	// Every list absent from the wire comes back as [].
	sparse := `{"etag":"m2","storage":{"mirror":{"retention":{"mode":"keep","max_bytes":0},` +
		`"sources":[{"name":"pypi","type":"pypi"}],"keys":[{"key_sha256":"aa","kind":"storage","server_id":"s1"}],` +
		`"prefill":[{"run_id":"r1","sources":[{"name":"pypi","type":"pypi","primary":true}]}],` +
		`"fills":[{"run_id":"r1","source":"pypi","holder":{"server_id":"s2","host":"h","port":1,"tls":true}}]}},` +
		`"mirror":{"read_key":"k","sources":[{"name":"pypi","type":"pypi","primary":true}]}}`
	doc, err = parseDocument([]byte(sparse))
	if err != nil {
		t.Fatal(err)
	}
	raw, err = marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "null") {
		t.Fatalf("a nil list survives normalisation: %s", raw)
	}
	for _, want := range []string{
		`"uploads":[]`, `"grants":[]`, `"redirect_hosts":[]`, `"sources":[]`, `"cache_deletes":[]`,
		`"entries":[]`, `"endpoints":[]`, `"paths":[]`, `"config":{}`, `"target":{}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("normalised document lacks %s: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), "credential_env") || strings.Contains(string(raw), "server_name") {
		t.Errorf("empty optional fields travel: %s", raw)
	}
	if MirrorGatewayFeature != "storage_mirror" {
		t.Errorf("MirrorGatewayFeature = %q", MirrorGatewayFeature)
	}
}

// TestMirrorReportWire pins the report's wire names, the optional fields
// omitted when empty, and the holder that stays present when empty (the
// resolver itself).
func TestMirrorReportWire(t *testing.T) {
	raw, err := json.Marshal(Report{Jobs: []JobReport{}, Mirror: &MirrorReport{
		Prefill: []MirrorPrefillResult{{
			RunID: "r1", State: "done",
			Entries:   []MirrorPrefillEntryResult{{Index: 0, State: "failed", Code: "mirror.prefill_no_wheel", Message: "no wheel for this platform"}, {Index: 1, State: "ok"}},
			Artifacts: []MirrorArtifacts{{Source: "pypi", Paths: []string{"files/a.whl"}}},
		}},
		Fills:        []MirrorFillResult{{RunID: "r1", Source: "pypi", State: "running", Done: 2, Failed: 1}},
		CacheDeletes: []MirrorCacheDeleteResult{{ID: "d1", State: "done", Entries: 3, Bytes: 4}},
		CacheLists:   []MirrorCacheListResult{{ID: "l1", State: "failed", Code: "mirror.config_invalid", Entries: []MirrorCacheEntry{}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"jobs":[],"mirror":{"prefill":[{"run_id":"r1","state":"done","entries":[{"index":0,"state":"failed","code":"mirror.prefill_no_wheel","message":"no wheel for this platform"},{"index":1,"state":"ok"}],"artifacts":[{"source":"pypi","holder_server_id":"","paths":["files/a.whl"]}]}],` +
		`"fills":[{"run_id":"r1","source":"pypi","state":"running","done":2,"failed":1}],` +
		`"cache_deletes":[{"id":"d1","state":"done","entries":3,"bytes":4}],` +
		`"cache_lists":[{"id":"l1","state":"failed","code":"mirror.config_invalid","entries":[],"next":"","matched":0}]}}`
	if string(raw) != want {
		t.Fatalf("report wire:\n got %s\nwant %s", raw, want)
	}
	raw, _ = json.Marshal(Report{Jobs: []JobReport{}})
	if strings.Contains(string(raw), "mirror") {
		t.Errorf("a nil mirror report travels: %s", raw)
	}
}

// prefillArtifacts returns artifacts of about n encoded bytes.
func prefillArtifacts(n int) []MirrorArtifacts {
	path := strings.Repeat("p", 1000)
	paths := make([]string, 0, n/1003+1)
	for size := 0; size < n; size += len(path) + 3 {
		paths = append(paths, path)
	}
	return []MirrorArtifacts{{Source: "pypi", Paths: paths}}
}

// TestBoundPrefillResult pins the per-run artifact cap: within the bound a
// result is unchanged; over it the run fails mirror.prefill_too_large
// without paths, keeping its entry results only while they fit.
func TestBoundPrefillResult(t *testing.T) {
	entries := []MirrorPrefillEntryResult{{Index: 0, State: "ok"}, {Index: 1, State: "failed", Code: "x"}}
	small := MirrorPrefillResult{RunID: "r", State: "done", Entries: entries, Artifacts: prefillArtifacts(4 << 10)}
	if got, cut := BoundPrefillResult(small); cut || got.State != "done" || len(got.Artifacts[0].Paths) != len(small.Artifacts[0].Paths) {
		t.Fatalf("small result cut: %v %+v", cut, got.State)
	}
	big := small
	big.Artifacts = prefillArtifacts(MaxPrefillArtifactBytes + 1)
	got, cut := BoundPrefillResult(big)
	if !cut || got.RunID != "r" || got.State != "failed" || got.Code != CodePrefillTooLarge || len(got.Artifacts) != 0 || len(got.Entries) != 2 {
		t.Fatalf("big result: cut=%v %+v code=%q artifacts=%d entries=%d", cut, got.State, got.Code, len(got.Artifacts), len(got.Entries))
	}
	raw, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"artifacts":[]`) {
		t.Fatalf("cut result wire %s %v", raw, err)
	}
	// Entry results that alone outgrow the bound go too.
	huge := big
	huge.Entries = make([]MirrorPrefillEntryResult, 0, 20000)
	for i := range 20000 {
		huge.Entries = append(huge.Entries, MirrorPrefillEntryResult{Index: i, State: "failed", Code: "mirror.prefill_failed", Message: strings.Repeat("m", 40)})
	}
	if got, cut := BoundPrefillResult(huge); !cut || len(got.Entries) != 0 || EncodedLen(got) > MaxPrefillArtifactBytes {
		t.Fatalf("huge entries kept: cut=%v entries=%d", cut, len(got.Entries))
	}
}

// TestBoundPrefillReport pins the report budget: results go whole in order
// while they fit; a later one that does not fit is a bare running result.
func TestBoundPrefillReport(t *testing.T) {
	mk := func(id string, n int) MirrorPrefillResult {
		return MirrorPrefillResult{RunID: id, State: "done", Entries: []MirrorPrefillEntryResult{{Index: 0, State: "ok"}}, Artifacts: prefillArtifacts(n)}
	}
	list := []MirrorPrefillResult{mk("a", 400<<10), mk("b", 400<<10), mk("c", 1<<10)}
	got := BoundPrefillReport(list, MaxPrefillReportBytes)
	if len(got) != 3 || got[0].State != "done" || len(got[0].Artifacts) != 1 {
		t.Fatalf("first result not whole: %+v", got[0].State)
	}
	if b := got[1]; b.RunID != "b" || b.State != "running" || b.Code != "" || len(b.Entries) != 0 || len(b.Artifacts) != 0 {
		t.Fatalf("second result not deferred: %+v", b)
	}
	if c := got[2]; c.State != "done" || len(c.Artifacts) != 1 {
		t.Fatalf("small result after a deferred one: %+v", c.State)
	}
	if n := EncodedLen(got); n > MaxPrefillReportBytes+64 {
		t.Fatalf("bounded report %d bytes", n)
	}
	// The caller's list is untouched.
	if list[1].State != "done" || len(list[1].Artifacts) != 1 {
		t.Fatal("input list changed")
	}
}

// TestRouteSourceConfigRoundTrip: a route source's config travels in
// prefill runs when set and is left out when nil.
func TestRouteSourceConfigRoundTrip(t *testing.T) {
	with := MirrorRouteSource{Name: "github", Type: "files", Config: map[string]string{"base_url": "https://github.com"}}
	raw, err := json.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"config":{"base_url":"https://github.com"}`) {
		t.Fatalf("encoded %s, want the config", raw)
	}
	var back MirrorRouteSource
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Config["base_url"] != "https://github.com" {
		t.Fatalf("decoded config %v", back.Config)
	}
	raw, err = json.Marshal(MirrorRouteSource{Name: "pypi", Type: "pypi"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "config") {
		t.Fatalf("encoded %s, want no config", raw)
	}
}

func TestRouteSourcePortOffset(t *testing.T) {
	var s MirrorRouteSource
	if err := json.Unmarshal([]byte(`{"name":"dockerhub","type":"oci","port_offset":0}`), &s); err != nil || s.PortOffset == nil || *s.PortOffset != 0 {
		t.Fatalf("decoded %+v, %v; want offset 0", s, err)
	}
	raw, _ := json.Marshal(s)
	if !strings.Contains(string(raw), `"port_offset":0`) {
		t.Fatalf("encoded %s, want port_offset", raw)
	}
	var none MirrorRouteSource
	if err := json.Unmarshal([]byte(`{"name":"pypi","type":"pypi"}`), &none); err != nil || none.PortOffset != nil {
		t.Fatalf("decoded %+v, %v; want nil offset", none, err)
	}
	raw, _ = json.Marshal(none)
	if strings.Contains(string(raw), "port_offset") {
		t.Fatalf("encoded %s, want no port_offset", raw)
	}
}

func TestParseDocumentCacheLists(t *testing.T) {
	doc, err := parseDocument([]byte(`{"etag":"x","storage":{"mirror":{"retention":{"mode":"keep","max_bytes":0},"cache_lists":[{"id":"l1","source":"pypi","prefix":"files/","after":"files/a","limit":50}],"cache_deletes":[{"id":"d","source":"pypi","prefix":"p/"}],"cache_entry_deletes":[{"id":"e","source":"pypi","key":"p/k"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	m := doc.Storage.Mirror
	if l := m.CacheLists[0]; l.ID != "l1" || l.Source != "pypi" || l.Prefix != "files/" || l.After != "files/a" || l.Limit != 50 {
		t.Fatalf("cache list = %+v", l)
	}
	if d := m.CacheDeletes[0]; d.ID != "d" || d.Prefix != "p/" {
		t.Fatalf("cache delete = %+v", d)
	}
	if d := m.CacheEntryDeletes[0]; d.ID != "e" || d.Source != "pypi" || d.Key != "p/k" {
		t.Fatalf("cache entry delete = %+v", d)
	}
	doc, err = parseDocument([]byte(`{"etag":"x","storage":{"mirror":{"retention":{"mode":"keep","max_bytes":0}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := marshalDocument(doc)
	if !strings.Contains(string(raw), `"cache_lists":[]`) || !strings.Contains(string(raw), `"cache_entry_deletes":[]`) {
		t.Fatalf("nil cache_lists/cache_entry_deletes not normalised: %s", raw)
	}
}

// TestCacheDeleteWireHasNoExact: a cache delete carries only id, source and
// prefix -- the shape a 0.30.0 agent reads -- so an exact delete can never
// reach an agent that would take it for a prefix delete. Exact deletes
// travel only in cache_entry_deletes, which such an agent ignores.
func TestCacheDeleteWireHasNoExact(t *testing.T) {
	raw, err := json.Marshal(MirrorCacheDelete{ID: "d", Source: "pypi", Prefix: "p/"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"id":"d","source":"pypi","prefix":"p/"}`; got != want {
		t.Fatalf("encoded %s, want %s", got, want)
	}
	raw, err = json.Marshal(MirrorCacheEntryDelete{ID: "e", Source: "pypi", Key: "p/k"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"id":"e","source":"pypi","key":"p/k"}`; got != want {
		t.Fatalf("encoded %s, want %s", got, want)
	}
}

// TestPrefillBudgetShrinksByLists: the prefill part of a report is bounded
// by the budget it is given, which the serving side lowers by the size of
// the cache list results.
func TestPrefillBudgetShrinksByLists(t *testing.T) {
	mk := func(id string, n int) MirrorPrefillResult {
		return MirrorPrefillResult{RunID: id, State: "done", Entries: []MirrorPrefillEntryResult{}, Artifacts: prefillArtifacts(n)}
	}
	list := []MirrorPrefillResult{mk("a", 1<<10), mk("b", 300<<10), mk("c", 300<<10)}
	full := BoundPrefillReport(list, MaxPrefillReportBytes)
	if full[2].State != "done" || len(full[2].Artifacts) != 1 {
		t.Fatalf("with the whole budget the third result goes whole: %+v", full[2].State)
	}
	lists := 60 << 10
	small := BoundPrefillReport(list, MaxPrefillReportBytes-lists)
	if n := EncodedLen(small); n > MaxPrefillReportBytes-lists+64 {
		t.Fatalf("prefill part %d bytes over the shrunken budget", n)
	}
	if small[2].State != "running" || len(small[2].Artifacts) != 0 {
		t.Fatalf("third result not deferred: %+v", small[2])
	}
}

func TestBoundCacheListResult(t *testing.T) {
	mk := func(n int) MirrorCacheListResult {
		r := MirrorCacheListResult{ID: "l", State: "done", Entries: []MirrorCacheEntry{}, Matched: n}
		for i := range n {
			r.Entries = append(r.Entries, MirrorCacheEntry{Key: fmt.Sprintf("k%03d%s", i, strings.Repeat("x", 100))})
		}
		return r
	}
	r := mk(10)
	if got := BoundCacheListResult(r, "a"); len(got.Entries) != 10 || got.Next != "" {
		t.Fatalf("within the bound changed: %d %q", len(got.Entries), got.Next)
	}
	one := EncodedLen(mk(1))
	got := boundCacheListResult(r, "a", one+len(`,"next":""`)+300)
	if len(got.Entries) == 0 || len(got.Entries) >= 10 || got.Next != got.Entries[len(got.Entries)-1].Key || EncodedLen(got) > one+len(`,"next":""`)+300 {
		t.Fatalf("cut = %d entries next %q", len(got.Entries), got.Next)
	}
	// Not even one entry fits: next resumes at after.
	if got := boundCacheListResult(r, "after-key", 20); len(got.Entries) != 0 || got.Next != "after-key" {
		t.Fatalf("empty cut = %d next %q", len(got.Entries), got.Next)
	}
}

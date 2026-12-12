// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/huggingface"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// The prefill runner is the service's PrefillRunner.
var _ PrefillRunner = (*prefill.Runner)(nil)

// plusWheel is a wheel whose name holds a "+", published %2B-escaped.
const plusWheel = project + "-1.1+local-py3-none-any.whl"

var plusBytes = []byte("wheel 1.1+local bytes")

// plusUpstream is fakeUpstream with plusWheel added to the project page.
type plusUpstream struct{ fakeUpstream }

func (u *plusUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	ok := func(ctype string, body []byte) (*http.Response, error) {
		h := http.Header{"Content-Type": {ctype}}
		return &http.Response{Request: r, StatusCode: 200, Header: h, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
	}
	switch {
	case r.URL.Host == "pypi.example.com" && r.URL.Path == "/simple/"+project+"/":
		page := `{"meta":{"api-version":"1.0"},"name":"` + project + `","files":[` +
			`{"filename":"` + wheelName("1.1") + `","url":"https://files.example.com/packages/` + wheelName("1.1") + `","hashes":{"sha256":"` + hexSum(wheels["1.1"]) + `"}},` +
			`{"filename":"` + plusWheel + `","url":"https://files.example.com/packages/` + project + `-1.1%2Blocal-py3-none-any.whl","hashes":{"sha256":"` + hexSum(plusBytes) + `"}}]}`
		return ok("application/vnd.pypi.simple.v1+json", []byte(page))
	case r.URL.Host == "files.example.com" && r.URL.Path == "/packages/"+plusWheel:
		return ok("application/octet-stream", plusBytes)
	}
	return u.fakeUpstream.RoundTrip(r)
}

// TestPrefillRunnerStoresWhatItReports runs the real prefill runner (with a
// fake uv) through the internal endpoint and the pypi adapter: every path it
// reports is a key of this server's store, taken with origin prefill, and a
// "+" in a file name stays decoded.
func TestPrefillRunnerStoresWhatItReports(t *testing.T) {
	uv := func(context.Context, string, []string, []string, []byte) ([]byte, []byte, error) {
		return []byte(project + "==1.1\n" + project + "==1.1+local\n"), nil, nil
	}
	runner := prefill.New(prefill.Options{UV: "/opt/uv/bin/uv", Run: uv})
	e := newSvc(t, func(o *Options) {
		o.Prefill = runner
		o.upstream = &plusUpstream{}
	})
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{
		RunID:   "pre-1",
		Target:  map[string]string{"platform": "linux-x86_64", "python_version": "3.12"},
		Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}},
		Entries: []transfer.MirrorPrefillEntry{{Index: 0, Type: "pypi", Spec: project}},
	}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, func(m *transfer.MirrorReport) bool { return len(m.Prefill) == 1 && m.Prefill[0].State != "running" })
	p := r.Prefill[0]
	if p.State != "done" || len(p.Entries) != 1 || p.Entries[0].State != "ok" {
		t.Fatalf("prefill result %+v", p)
	}
	plusPath := "files/" + project + "/files.example.com/packages/" + plusWheel
	if len(p.Artifacts) != 1 || p.Artifacts[0].Source != "pypi" || p.Artifacts[0].HolderServerID != "" ||
		!slices.Equal(p.Artifacts[0].Paths, []string{wheelPath("1.1"), plusPath}) {
		t.Fatalf("artifacts %+v", p.Artifacts)
	}
	for path, body := range map[string][]byte{wheelPath("1.1"): wheels["1.1"], plusPath: plusBytes} {
		ent, ok := e.s.st.Lookup("pypi", path)
		if !ok || ent.SHA256 != hexSum(body) || ent.Origin != store.OriginPrefill {
			t.Errorf("%s: entry %+v %v", path, ent, ok)
		}
	}
	// The project page the run read is stored with origin prefill too.
	if ent, ok := e.s.st.Lookup("pypi", "simple/"+project+"/"); !ok || ent.Origin != store.OriginPrefill {
		t.Errorf("project page: entry %+v %v", ent, ok)
	}
}

// blockingRunner holds a prefill run until its context ends, then records
// that it returned.
type blockingRunner struct {
	started  chan struct{}
	returned chan struct{}
}

func (b *blockingRunner) Run(ctx context.Context, run transfer.MirrorPrefillRun, _ string, _ func() []mirror.FetchRecord, _ func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	close(b.started)
	<-ctx.Done()
	close(b.returned)
	return transfer.MirrorPrefillResult{RunID: run.RunID, State: "failed"}
}

// TestCloseWaitsForAPrefillInFlight: Close cancels a running prefill run
// and returns only once the runner returned, so the store is never closed
// under it; an Apply after Close starts nothing.
func TestCloseWaitsForAPrefillInFlight(t *testing.T) {
	b := &blockingRunner{started: make(chan struct{}), returned: make(chan struct{})}
	e := newSvc(t, func(o *Options) { o.Prefill = b })
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "pre-1", Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}}}}
	e.s.Apply(docOf(m))
	<-b.started
	if err := e.s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-b.returned:
	default:
		t.Fatal("Close returned while the prefill run was still running")
	}
	m.Prefill[0].RunID = "pre-2"
	e.s.Apply(docOf(m))
	r := e.s.Report()
	if r.Mirror == nil || len(r.Mirror.Prefill) != 1 || r.Mirror.Prefill[0].RunID != "pre-1" {
		t.Fatalf("after an Apply past Close the report holds %+v, want only the closed run pre-1", r.Mirror)
	}
}

// hfUpstream is a hub serving org/m at hfSHA: the revision, the recursive
// listing in two pages (the first linking the second absolutely, as the hub
// does), the root directory listing and two files.
type hfUpstream struct {
	files map[string]string
	asked *atomic.Int64 // requests answered
}

func (u hfUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.asked.Add(1)
	reply := func(status int, body string, header ...string) (*http.Response, error) {
		h := http.Header{"Content-Type": {"application/json"}}
		for i := 0; i+1 < len(header); i += 2 {
			h.Set(header[i], header[i+1])
		}
		return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
	}
	entry := func(name string) string {
		return `{"type":"file","oid":"` + gitBlobID(u.files[name]) + `","size":` + strconv.Itoa(len(u.files[name])) + `,"path":"` + name + `"}`
	}
	tree := "/api/models/org/m/tree/" + hfSHA
	switch r.URL.Host + r.URL.Path + "?" + r.URL.RawQuery {
	case "huggingface.co/api/models/org/m/revision/main?":
		return reply(200, `{"id":"org/m","sha":"`+hfSHA+`"}`)
	case "huggingface.co" + tree + "?expand=false&recursive=true":
		return reply(200, "["+entry("config.json")+"]",
			"Link", `<https://huggingface.co`+tree+`?recursive=true&expand=false&cursor=c2>; rel="next"`)
	case "huggingface.co" + tree + "?cursor=c2&expand=false&recursive=true":
		return reply(200, "["+entry("tokenizer.json")+`,{"type":"file","oid":"`+strings.Repeat("0", 40)+`","size":1,"path":"model.bin"}]`)
	case "huggingface.co" + tree + "?expand=false&recursive=false":
		return reply(200, "["+entry("config.json")+","+entry("tokenizer.json")+"]")
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/org/m/resolve/"+hfSHA+"/"); ok && r.URL.Host == "huggingface.co" && u.files[name] != "" {
		return reply(200, u.files[name])
	}
	return reply(404, `{"error":"not found"}`)
}

func gitBlobID(content string) string {
	sum := sha1.Sum([]byte("blob " + strconv.Itoa(len(content)) + "\x00" + content))
	return hex.EncodeToString(sum[:])
}

// TestPrefillRunnerStoresHFPagesAndFiles runs the real prefill runner
// through the internal endpoint and the huggingface adapter: the runner
// follows the listing's next link (which the adapter writes below the
// endpoint's own base), fetches the matching files, and every path it
// reports is a key of this server's store.
func TestPrefillRunnerStoresHFPagesAndFiles(t *testing.T) {
	e, up := newHFPrefillSvc(t)
	p := runHFPrefill(t, e)
	want := hfPrefillKeys()
	if len(p.Artifacts) != 1 || p.Artifacts[0].Source != "hf" || p.Artifacts[0].HolderServerID != "" {
		t.Fatalf("artifacts %+v", p.Artifacts)
	}
	got := slices.Sorted(slices.Values(p.Artifacts[0].Paths))
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Fatalf("paths %q, want %q", got, want)
	}
	// Every reported path is stored with origin prefill, the revision
	// document and the tree pages included.
	for _, k := range want {
		if ent, ok := e.s.st.Lookup("hf", k); !ok || ent.Origin != store.OriginPrefill {
			t.Errorf("%s: entry %+v %v", k, ent, ok)
		}
	}
	if got := e.body(t, "hf", want[4]); got != tokenizer {
		t.Errorf("stored tokenizer %q", got)
	}
	if up.asked.Load() == 0 {
		t.Error("the upstream was never asked")
	}
}

func newHFPrefillSvc(t *testing.T) (*svcEnv, hfUpstream) {
	t.Helper()
	up := hfUpstream{files: map[string]string{"config.json": `{"model_type":"demo"}`, "tokenizer.json": tokenizer}, asked: &atomic.Int64{}}
	e := newSvc(t, func(o *Options) {
		o.Prefill = prefill.New(prefill.Options{})
		o.Adapters = []mirror.Adapter{huggingface.New()}
		o.upstream = up
	})
	m := hfSection(t, e.srv)
	m.Internet, m.Fills = true, nil
	e.s.Apply(docOf(m))
	return e, up
}

// runHFPrefill runs a prefill of org/m's json files and returns its result,
// which must be done.
func runHFPrefill(t *testing.T, e *svcEnv) transfer.MirrorPrefillResult {
	t.Helper()
	m := hfSection(t, e.srv)
	m.Internet, m.Fills = true, nil
	m.Prefill = []transfer.MirrorPrefillRun{{
		RunID:   "pre-hf",
		Target:  map[string]string{},
		Sources: []transfer.MirrorRouteSource{{Name: "hf", Type: "huggingface", Primary: true}},
		Entries: []transfer.MirrorPrefillEntry{{Index: 0, Type: "huggingface", Spec: `{"repo":"org/m","include":["*.json"]}`}},
	}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, func(m *transfer.MirrorReport) bool { return len(m.Prefill) == 1 && m.Prefill[0].State != "running" })
	p := r.Prefill[0]
	if p.State != "done" || len(p.Entries) != 1 || p.Entries[0].State != "ok" {
		t.Fatalf("prefill result %+v", p)
	}
	return p
}

// hfPrefillKeys are the paths runHFPrefill reports.
func hfPrefillKeys() []string {
	return []string{
		huggingface.RevisionKey("models", "org/m", "main"),
		huggingface.TreeKey("models", "org/m", hfSHA, "", huggingface.TreeQuery{Recursive: true}),
		huggingface.ResolveKey("models", "org/m", hfSHA, "config.json"),
		huggingface.TreeKey("models", "org/m", hfSHA, "", huggingface.TreeQuery{Recursive: true, Cursor: "c2"}),
		huggingface.ResolveKey("models", "org/m", hfSHA, "tokenizer.json"),
	}
}

// TestPrefillMarksOnDemandCopies: what a prefill run reports from copies
// this server already stored on demand is marked prefill, with no upstream
// request: a client fetched the revision, both listing pages and the files
// first.
func TestPrefillMarksOnDemandCopies(t *testing.T) {
	e, up := newHFPrefillSvc(t)
	tree := "hf/api/models/org/m/tree/" + hfSHA
	for _, path := range []string{
		"hf/api/models/org/m/revision/main",
		tree + "?recursive=true&expand=false",
		tree + "?recursive=true&expand=false&cursor=c2",
		"hf/org/m/resolve/" + hfSHA + "/config.json",
		"hf/org/m/resolve/" + hfSHA + "/tokenizer.json",
	} {
		if a := e.get(t, path, aiKey); a.status != 200 {
			t.Fatalf("on-demand GET %s: %d %q", path, a.status, a.body)
		}
	}
	want := hfPrefillKeys()
	for _, k := range want {
		if ent, ok := e.s.st.Lookup("hf", k); !ok || ent.Origin != store.OriginOnDemand {
			t.Fatalf("%s before the run: entry %+v %v", k, ent, ok)
		}
	}
	asked := up.asked.Load()
	p := runHFPrefill(t, e)
	if n := up.asked.Load() - asked; n != 0 {
		t.Errorf("upstream requests during the run = %d, want 0", n)
	}
	if len(p.Artifacts) != 1 || len(p.Artifacts[0].Paths) != len(want) {
		t.Fatalf("artifacts %+v", p.Artifacts)
	}
	for _, k := range want {
		if ent, ok := e.s.st.Lookup("hf", k); !ok || ent.Origin != store.OriginPrefill {
			t.Errorf("%s after the run: entry %+v %v", k, ent, ok)
		}
	}
}

// reportingRunner reports keys it never fetched: first in progress, then in
// its terminal result with more. It records the origin of the progress
// keys right after its progress call.
type reportingRunner struct {
	st           *store.Store
	progressKeys []string
	finalKeys    []string
	afterReport  map[string]store.Origin
}

func (f *reportingRunner) Run(_ context.Context, run transfer.MirrorPrefillRun, _ string, _ func() []mirror.FetchRecord, progress func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	res := transfer.MirrorPrefillResult{
		RunID: run.RunID, State: "running",
		Entries:   []transfer.MirrorPrefillEntryResult{},
		Artifacts: []transfer.MirrorArtifacts{{Source: "pypi", Paths: f.progressKeys}, {Source: "pypi", HolderServerID: "srv-x", Paths: []string{"elsewhere"}}},
	}
	progress(res)
	f.afterReport = map[string]store.Origin{}
	for _, k := range f.progressKeys {
		ent, _ := f.st.Lookup("pypi", k)
		f.afterReport[k] = ent.Origin
	}
	res.State = "done"
	res.Entries = []transfer.MirrorPrefillEntryResult{{Index: 0, State: "ok"}}
	res.Artifacts = []transfer.MirrorArtifacts{{Source: "pypi", Paths: append(slices.Clone(f.progressKeys), f.finalKeys...)}}
	return res
}

// TestPrefillReportMarksStoredPaths pins the service's report-based
// marking on its own: a runner that reports keys stored on demand without
// reading them through the cache still leaves them prefill (the progress
// keys at once, the rest from the terminal result); a sync entry stays
// sync, and a path held elsewhere is not touched.
func TestPrefillReportMarksStoredPaths(t *testing.T) {
	runner := &reportingRunner{progressKeys: []string{"simple/a/", "simple/s/"}, finalKeys: []string{"simple/b/", "simple/gone/"}}
	e := newSvc(t, func(o *Options) { o.Prefill = runner })
	runner.st = e.s.st
	m := section(true)
	e.s.Apply(docOf(m))
	put := func(key string, o store.Origin) {
		t.Helper()
		w, err := e.s.st.Begin("pypi", key, store.KindMeta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, "page"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Commit(map[string]string{"content-type": "text/html"}, o, ""); err != nil {
			t.Fatal(err)
		}
	}
	put("simple/a/", store.OriginOnDemand)
	put("simple/b/", store.OriginOnDemand)
	put("simple/s/", store.OriginSync)
	put("elsewhere", store.OriginOnDemand)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "pre-1", Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}}}}
	e.s.Apply(docOf(m))
	waitReport(t, e.s, func(m *transfer.MirrorReport) bool { return len(m.Prefill) == 1 && m.Prefill[0].State == "done" })
	if o := runner.afterReport["simple/a/"]; o != store.OriginPrefill {
		t.Errorf("progress key after its report: origin %v, want prefill", o)
	}
	for key, want := range map[string]store.Origin{
		"simple/a/": store.OriginPrefill, "simple/b/": store.OriginPrefill,
		"simple/s/": store.OriginSync, "elsewhere": store.OriginOnDemand,
	} {
		if ent, ok := e.s.st.Lookup("pypi", key); !ok || ent.Origin != want {
			t.Errorf("%s: entry %+v %v, want origin %v", key, ent, ok, want)
		}
	}
	if n := e.up.total(); n != 0 {
		t.Errorf("upstream requests = %d", n)
	}
}

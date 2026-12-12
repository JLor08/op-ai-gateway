// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	token     = "0123456789abcdef-run-token"
	fileHost  = "files.example.com"
	fakeSHA   = "0000000000000000000000000000000000000000000000000000000000000000"
	jsonCType = "application/vnd.pypi.simple.v1+json"
)

// TestMain keeps the runner's default logger quiet; tests that read the
// log set their own.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

// page is one project page the fake endpoint serves.
type page struct {
	ctype  string
	body   string
	status int // 0 = 200
}

// file is one file the fake endpoint serves.
type file struct {
	holder string
	status int  // 0 = 200
	hangup bool // close the connection without an answer
	stall  bool // send the header and some bytes, then nothing until the client leaves
}

// endpoint is a fake internal endpoint: pages and files below /r/<token>/,
// keyed by the decoded path below it.
type endpoint struct {
	srv *httptest.Server

	mu          sync.Mutex
	pages       map[string]page
	files       map[string]file
	pageReq     []string // decoded paths of page requests, in order
	fileReq     []string // request URIs of file requests, in order
	accepts     []string
	stalled     chan struct{} // closed when a stalling file starts stalling
	stalledOnce sync.Once
}

func newEndpoint(t *testing.T) *endpoint {
	t.Helper()
	e := &endpoint{pages: map[string]page{}, files: map[string]file{}, stalled: make(chan struct{})}
	e.srv = httptest.NewServer(e)
	t.Cleanup(e.srv.Close)
	return e
}

func (e *endpoint) base() string { return e.srv.URL + "/r/" + token + "/" }

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/r/"+token+"/")
	if !ok || r.Method != http.MethodGet {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	e.mu.Lock()
	p, isPage := e.pages[rest]
	f, isFile := e.files[rest]
	switch {
	case isPage:
		e.pageReq = append(e.pageReq, rest)
		e.accepts = append(e.accepts, r.Header.Get("Accept"))
	case isFile:
		e.fileReq = append(e.fileReq, r.RequestURI)
	case strings.Contains(rest, "/simple/"):
		e.pageReq = append(e.pageReq, rest)
	}
	e.mu.Unlock()
	switch {
	case isPage:
		w.Header().Set(mirror.HeaderHolder, "")
		w.Header().Set("Content-Type", p.ctype)
		if p.status != 0 {
			w.WriteHeader(p.status)
		}
		_, _ = w.Write([]byte(p.body))
	case isFile && f.hangup:
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	case isFile && f.stall:
		w.Header().Set(mirror.HeaderHolder, f.holder)
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("partial"))
		_ = http.NewResponseController(w).Flush()
		e.stalledOnce.Do(func() { close(e.stalled) })
		<-r.Context().Done()
	case isFile:
		w.Header().Set(mirror.HeaderHolder, f.holder)
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		_, _ = w.Write([]byte("wheel bytes of " + rest))
	default:
		w.Header().Set(mirror.HeaderHolder, "")
		http.NotFound(w, r)
	}
}

// addProject serves source's page for project listing filenames (in the
// adapter's rewritten form, %-escaping the names) and serves every file
// named in serve with holder. html picks the PEP 503 form.
func (e *endpoint) addProject(source, project string, html bool, filenames []string, serve map[string]file) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var links []string
	for _, n := range filenames {
		links = append(links, "../../files/"+project+"/"+fileHost+"/packages/"+escapeName(n)+"#sha256="+fakeSHA)
	}
	p := page{ctype: jsonCType}
	if html {
		var b strings.Builder
		b.WriteString("<!DOCTYPE html><html><body>\n")
		for i, l := range links {
			fmt.Fprintf(&b, "<a href=\"%s\">%s</a><br/>\n", l, filenames[i])
		}
		b.WriteString("</body></html>\n")
		p = page{ctype: "text/html", body: b.String()}
	} else {
		var files []string
		for i, l := range links {
			files = append(files, fmt.Sprintf(`{"filename":%q,"url":%q,"hashes":{"sha256":%q}}`, filenames[i], l, fakeSHA))
		}
		p.body = `{"meta":{"api-version":"1.0"},"name":"` + project + `","files":[` + strings.Join(files, ",") + `]}`
	}
	e.pages[source+"/simple/"+project+"/"] = p
	for n, f := range serve {
		e.files[source+"/"+artifactPath(project, n)] = f
	}
}

func (e *endpoint) fileRequests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.fileReq)
}

func (e *endpoint) pageRequests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.pageReq)
}

// escapeName escapes a file name as the PyTorch index does: "+" too.
func escapeName(n string) string { return strings.ReplaceAll(url.PathEscape(n), "+", "%2B") }

// artifactPath is a file's path below /<source>/ (its store key).
func artifactPath(project, filename string) string {
	return "files/" + project + "/" + fileHost + "/packages/" + filename
}

// uvCall is one recorded resolver run.
type uvCall struct {
	name        string
	args, env   []string
	stdin       string
	homeExisted bool
}

// fakeUV answers resolver runs: the pinned list for a spec, or err.
type fakeUV struct {
	mu     sync.Mutex
	calls  []uvCall
	out    map[string]string // spec → stdout
	stderr string
	err    error
	hook   func() // called during each run
}

func (f *fakeUV) run(_ context.Context, name string, args, env []string, stdin []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := uvCall{name: name, args: slices.Clone(args), env: slices.Clone(env), stdin: string(stdin)}
	for _, kv := range env {
		if home, ok := strings.CutPrefix(kv, "HOME="); ok {
			fi, err := os.Stat(home)
			c.homeExisted = err == nil && fi.IsDir()
		}
	}
	f.calls = append(f.calls, c)
	if f.hook != nil {
		f.hook()
	}
	return []byte(f.out[string(stdin)]), []byte(f.stderr), f.err
}

func (f *fakeUV) recorded() []uvCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// sources are the profile's sources: pytorch first (profile order), a
// non-pypi source, then the primary pypi index.
func sources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "pytorch", Type: "pypi"},
		{Name: "debian", Type: "apt"},
		{Name: "pypi", Type: "pypi", Primary: true},
	}
}

func newRun(entries ...transfer.MirrorPrefillEntry) transfer.MirrorPrefillRun {
	return transfer.MirrorPrefillRun{
		RunID:   "run-1",
		Target:  map[string]string{"platform": "linux-x86_64", "python_version": "3.12"},
		Sources: sources(),
		Entries: entries,
	}
}

func pypiEntry(i int, spec string) transfer.MirrorPrefillEntry {
	return transfer.MirrorPrefillEntry{Index: i, Type: "pypi", Spec: spec}
}

func newRunner(uv *fakeUV) *Runner {
	return New(Options{UV: "/opt/uv/bin/uv", Run: uv.run})
}

// run runs r and returns the terminal result and every progress report.
func run(t *testing.T, r *Runner, pr transfer.MirrorPrefillRun, base string) (transfer.MirrorPrefillResult, []transfer.MirrorPrefillResult) {
	t.Helper()
	var progress []transfer.MirrorPrefillResult
	res := r.Run(context.Background(), pr, base, nil, func(p transfer.MirrorPrefillResult) { progress = append(progress, p) })
	return res, progress
}

func entryOf(t *testing.T, res transfer.MirrorPrefillResult, index int) transfer.MirrorPrefillEntryResult {
	t.Helper()
	for _, e := range res.Entries {
		if e.Index == index {
			return e
		}
	}
	t.Fatalf("no result for entry %d in %+v", index, res.Entries)
	return transfer.MirrorPrefillEntryResult{}
}

func TestPrefillCompileArgs(t *testing.T) {
	e := newEndpoint(t)
	uv := &fakeUV{out: map[string]string{}}
	spec := "torch==2.8.0\nnumpy<2\n"
	res, _ := run(t, newRunner(uv), newRun(pypiEntry(0, spec)), e.base())
	calls := uv.recorded()
	if len(calls) != 1 {
		t.Fatalf("resolver runs = %d, want 1", len(calls))
	}
	c := calls[0]
	want := []string{
		"pip", "compile", "-",
		"--python-platform", "x86_64-manylinux_2_28",
		"--python-version", "3.12",
		"--only-binary", ":all:",
		"--index-strategy", "unsafe-best-match",
		"--no-python-downloads",
		"--no-header", "--no-annotate", "--no-cache", "--quiet",
	}
	if c.name != "/opt/uv/bin/uv" || !slices.Equal(c.args, want) {
		t.Fatalf("argv = %q %q\nwant %q", c.name, c.args, want)
	}
	if strings.Contains(strings.Join(c.args, " "), token) {
		t.Error("the run token is in the resolver's argv")
	}
	if c.stdin != spec {
		t.Errorf("stdin = %q, want the spec", c.stdin)
	}
	env := envMap(t, c.env)
	if names := envNames(c.env); !slices.Equal(names, []string{"PATH", "HOME", "UV_NO_CONFIG", "UV_DEFAULT_INDEX", "UV_INDEX"}) {
		t.Errorf("env names = %q, want exactly PATH, HOME, UV_NO_CONFIG, UV_DEFAULT_INDEX, UV_INDEX", names)
	}
	if env["PATH"] != os.Getenv("PATH") {
		t.Errorf("PATH = %q, want the agent's", env["PATH"])
	}
	if env["UV_NO_CONFIG"] != "1" {
		t.Errorf("UV_NO_CONFIG = %q", env["UV_NO_CONFIG"])
	}
	if env["UV_DEFAULT_INDEX"] != e.base()+"pypi/simple/" || env["UV_INDEX"] != e.base()+"pytorch/simple/" {
		t.Errorf("indexes: default %q, extra %q", env["UV_DEFAULT_INDEX"], env["UV_INDEX"])
	}
	if !c.homeExisted {
		t.Error("HOME was not an existing directory during the run")
	}
	if _, err := os.Stat(env["HOME"]); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the temporary HOME %q is left behind (%v)", env["HOME"], err)
	}
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v", res)
	}

	// manylinux and aarch64 reach the triple; the extra indexes keep the
	// profile order, space-separated.
	uv2 := &fakeUV{out: map[string]string{}}
	pr := newRun(pypiEntry(0, "x"))
	pr.Target = map[string]string{"platform": "linux-aarch64", "python_version": "3.10", "manylinux": "2_17"}
	pr.Sources = append(pr.Sources, transfer.MirrorRouteSource{Name: "extra", Type: "pypi"})
	run(t, newRunner(uv2), pr, e.base())
	c = uv2.recorded()[0]
	if !slices.Equal(c.args[3:7], []string{"--python-platform", "aarch64-manylinux_2_17", "--python-version", "3.10"}) {
		t.Errorf("target args = %q", c.args[3:7])
	}
	if got, want := envMap(t, c.env)["UV_INDEX"], e.base()+"pytorch/simple/ "+e.base()+"extra/simple/"; got != want {
		t.Errorf("UV_INDEX = %q, want %q", got, want)
	}

	// A profile with the primary pypi source only: no UV_INDEX at all.
	uv3 := &fakeUV{out: map[string]string{}}
	pr = newRun(pypiEntry(0, "x"))
	pr.Sources = []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}}
	run(t, newRunner(uv3), pr, e.base())
	if names := envNames(uv3.recorded()[0].env); !slices.Equal(names, []string{"PATH", "HOME", "UV_NO_CONFIG", "UV_DEFAULT_INDEX"}) {
		t.Errorf("env names without extras = %q", names)
	}
}

func envNames(env []string) []string {
	var names []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		names = append(names, k)
	}
	return names
}

func envMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("env entry %q has no =", kv)
		}
		m[k] = v
	}
	return m
}

func TestPrefillFetchesMatchingWheelsOnly(t *testing.T) {
	e := newEndpoint(t)
	ok := file{}
	demo := []string{
		"demo-1.0-cp312-cp312-manylinux_2_28_x86_64.whl",                      // match
		"demo-1.0-cp312-cp312-manylinux_2_17_x86_64.manylinux2014_x86_64.whl", // match
		"demo-1.0-py3-none-any.whl",                                           // match
		"demo-1.0-cp311-cp311-manylinux_2_28_x86_64.whl",                      // other python
		"demo-1.0-cp312-cp312-manylinux_2_34_x86_64.whl",                      // newer glibc
		"demo-1.0-cp312-cp312-win_amd64.whl",                                  // other platform
		"demo-1.0.tar.gz",                                                     // sdist
		"demo-0.9-py3-none-any.whl",                                           // other version
	}
	e.addProject("pypi", "demo", false, demo, map[string]file{demo[0]: ok, demo[1]: ok, demo[2]: ok})
	// torch is not on pypi; pytorch lists it with a local version, its
	// links %2B-escaped, on an HTML page.
	torch := []string{
		"torch-2.8.0+cu128-cp312-cp312-manylinux_2_28_x86_64.whl",
		"torch-2.8.0+cu126-cp312-cp312-manylinux_2_28_x86_64.whl",
		"torch-2.8.0+cu128-cp312-cp312-manylinux_2_28_aarch64.whl",
	}
	e.addProject("pytorch", "torch", true, torch, map[string]file{torch[0]: ok})
	// A non-normalized pin name is looked up by its normalized page.
	e.addProject("pypi", "typing-extensions", false, []string{"typing_extensions-4.15.0-py3-none-any.whl"},
		map[string]file{"typing_extensions-4.15.0-py3-none-any.whl": ok})

	uv := &fakeUV{out: map[string]string{
		"spec": "demo==1.0\ntorch==2.8.0+cu128\nTyping_Extensions==4.15.0 ; python_version >= '3.9'\n",
	}}
	res, _ := run(t, newRunner(uv), newRun(pypiEntry(3, "spec")), e.base())
	if res.State != "done" || entryOf(t, res, 3).State != "ok" {
		t.Fatalf("result %+v", res)
	}
	wantReq := []string{
		"/r/" + token + "/pypi/" + artifactPath("demo", demo[0]),
		"/r/" + token + "/pypi/" + artifactPath("demo", demo[1]),
		"/r/" + token + "/pypi/" + artifactPath("demo", demo[2]),
		"/r/" + token + "/pytorch/files/torch/" + fileHost + "/packages/torch-2.8.0%2Bcu128-cp312-cp312-manylinux_2_28_x86_64.whl",
		"/r/" + token + "/pypi/" + artifactPath("typing-extensions", "typing_extensions-4.15.0-py3-none-any.whl"),
	}
	if got := e.fileRequests(); !slices.Equal(got, wantReq) {
		t.Fatalf("file requests:\n%q\nwant\n%q", got, wantReq)
	}
	// Pages are tried in profile order: torch's pytorch page answers
	// before pypi is asked; demo is not on pytorch.
	wantPages := []string{
		"pytorch/simple/demo/", "pypi/simple/demo/",
		"pytorch/simple/torch/",
		"pytorch/simple/typing-extensions/", "pypi/simple/typing-extensions/",
	}
	if got := e.pageRequests(); !slices.Equal(got, wantPages) {
		t.Errorf("page requests = %q, want %q", got, wantPages)
	}
	for _, a := range e.accepts {
		if a != "application/vnd.pypi.simple.v1+json, text/html;q=0.1" {
			t.Errorf("page Accept = %q", a)
		}
	}
	want := []transfer.MirrorArtifacts{
		{Source: "pypi", Paths: []string{
			artifactPath("demo", demo[0]), artifactPath("demo", demo[1]), artifactPath("demo", demo[2]),
			artifactPath("typing-extensions", "typing_extensions-4.15.0-py3-none-any.whl"),
		}},
		// The decoded store key: "+", not "%2B".
		{Source: "pytorch", Paths: []string{"files/torch/" + fileHost + "/packages/torch-2.8.0+cu128-cp312-cp312-manylinux_2_28_x86_64.whl"}},
	}
	assertArtifacts(t, res.Artifacts, want)
}

func assertArtifacts(t *testing.T, got, want []transfer.MirrorArtifacts) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("artifacts = %+v\nwant %+v", got, want)
	}
	for i := range want {
		if got[i].Source != want[i].Source || got[i].HolderServerID != want[i].HolderServerID || !slices.Equal(got[i].Paths, want[i].Paths) {
			t.Fatalf("artifacts[%d] = %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

func TestPrefillNoWheel(t *testing.T) {
	e := newEndpoint(t)
	e.addProject("pypi", "sdistonly", false, []string{"sdistonly-1.0.tar.gz", "sdistonly-1.0-cp312-cp312-win_amd64.whl"}, nil)
	e.addProject("pypi", "good", false, []string{"good-2.0-py3-none-any.whl"}, map[string]file{"good-2.0-py3-none-any.whl": {}})
	uv := &fakeUV{out: map[string]string{
		"a": "sdistonly==1.0\ngood==2.0\n",
		"b": "good==2.0\n",
		"c": "missing==1.0\n", // on no page at all
	}}
	pr := newRun(pypiEntry(0, "a"), pypiEntry(1, "b"), pypiEntry(2, "c"))
	res, progress := run(t, newRunner(uv), pr, e.base())
	for i, want := range []transfer.MirrorPrefillEntryResult{
		{Index: 0, State: "failed", Code: "mirror.prefill_no_wheel", Message: "no wheel for this platform"},
		{Index: 1, State: "ok"},
		{Index: 2, State: "failed", Code: "mirror.prefill_no_wheel", Message: "no wheel for this platform"},
	} {
		if got := entryOf(t, res, i); got != want {
			t.Errorf("entry %d = %+v, want %+v", i, got, want)
		}
	}
	// One entry succeeded: the run is done.
	if res.State != "done" || res.Code != "" {
		t.Errorf("run state %q code %q, want done", res.State, res.Code)
	}
	// The failing entry's matching wheels are still fetched and reported.
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{{Source: "pypi", Paths: []string{artifactPath("good", "good-2.0-py3-none-any.whl")}}})
	// Progress: one running report per finished entry.
	if len(progress) != 3 {
		t.Fatalf("progress reports = %d, want 3", len(progress))
	}
	for i, p := range progress {
		if p.State != "running" || p.RunID != "run-1" || len(p.Entries) != i+1 {
			t.Errorf("progress %d = %+v", i, p)
		}
	}

	// Every entry failed: the run failed, with the first entry's code.
	res, _ = run(t, newRunner(uv), newRun(pypiEntry(0, "c")), e.base())
	if res.State != "failed" || res.Code != "mirror.prefill_no_wheel" {
		t.Errorf("all-failed run state %q code %q", res.State, res.Code)
	}
}

func TestPrefillWheelFetchFailed(t *testing.T) {
	e := newEndpoint(t)
	names := []string{"demo-1.0-py3-none-any.whl", "demo-1.0-cp312-abi3-manylinux_2_28_x86_64.whl"}
	e.addProject("pypi", "demo", false, names, map[string]file{
		names[0]: {status: http.StatusBadGateway},
		names[1]: {},
	})
	uv := &fakeUV{out: map[string]string{"s": "demo==1.0\n"}}
	res, _ := run(t, newRunner(uv), newRun(pypiEntry(0, "s")), e.base())
	want := transfer.MirrorPrefillEntryResult{Index: 0, State: "failed", Code: "mirror.upstream_failed", Message: "a file could not be fetched"}
	if got := entryOf(t, res, 0); got != want {
		t.Fatalf("entry = %+v, want %+v", got, want)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{{Source: "pypi", Paths: []string{artifactPath("demo", names[1])}}})
}

// logBuffer captures a runner's log output at debug level.
func logBuffer(r *Runner) *bytes.Buffer {
	var buf bytes.Buffer
	r.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &buf
}

func TestPrefillResolveFailed(t *testing.T) {
	e := newEndpoint(t)
	stderr := "error: index " + e.base() + "pypi/simple/ failed\n" + strings.Repeat("x", 600) + "TAIL-NOT-LOGGED"
	uv := &fakeUV{stderr: stderr, err: errors.New("exit status 2")}
	r := newRunner(uv)
	logs := logBuffer(r)
	res, _ := run(t, r, newRun(pypiEntry(0, "s")), e.base())
	want := transfer.MirrorPrefillEntryResult{Index: 0, State: "failed", Code: "mirror.prefill_resolve_failed", Message: "the resolver failed"}
	if got := entryOf(t, res, 0); got != want {
		t.Fatalf("entry = %+v, want %+v", got, want)
	}
	if res.State != "failed" || res.Code != "mirror.prefill_resolve_failed" {
		t.Fatalf("run %+v", res)
	}
	out := logs.String()
	if !strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "pypi/simple/ failed") {
		t.Errorf("stderr not in the debug log:\n%s", out)
	}
	if strings.Contains(out, "TAIL-NOT-LOGGED") {
		t.Error("more than 512 bytes of stderr logged")
	}
	if strings.Contains(out, token) {
		t.Errorf("the run token reached the log:\n%s", out)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "pypi/simple/ failed") && !strings.Contains(line, "level=DEBUG") {
			t.Errorf("stderr logged above debug: %s", line)
		}
	}

	// An invalid target fails the pypi entries the same way, uv unasked.
	uv2 := &fakeUV{}
	pr := newRun(pypiEntry(0, "s"))
	pr.Target = map[string]string{"platform": "linux-riscv64", "python_version": "3.12"}
	res, _ = run(t, newRunner(uv2), pr, e.base())
	if got := entryOf(t, res, 0); got.Code != "mirror.prefill_resolve_failed" || len(uv2.recorded()) != 0 {
		t.Fatalf("invalid target: entry %+v, resolver runs %d", got, len(uv2.recorded()))
	}
}

func TestPrefillToolMissing(t *testing.T) {
	e := newEndpoint(t)
	want := transfer.MirrorPrefillEntryResult{Index: 0, State: "failed", Code: "mirror.prefill_tool_missing", Message: "the resolver tool is not available"}

	uv := &fakeUV{}
	res, _ := run(t, New(Options{Run: uv.run}), newRun(pypiEntry(0, "s")), e.base())
	if got := entryOf(t, res, 0); got != want || len(uv.recorded()) != 0 {
		t.Fatalf("no uv configured: entry %+v, resolver runs %d", got, len(uv.recorded()))
	}
	if res.State != "failed" || res.Code != "mirror.prefill_tool_missing" {
		t.Fatalf("run %+v", res)
	}

	for _, err := range []error{
		exec.ErrNotFound,
		&fs.PathError{Op: "fork/exec", Path: "/opt/uv/bin/uv", Err: fs.ErrNotExist},
	} {
		uv := &fakeUV{err: err}
		res, _ := run(t, newRunner(uv), newRun(pypiEntry(0, "s")), e.base())
		if got := entryOf(t, res, 0); got != want {
			t.Errorf("%v: entry %+v, want %+v", err, got, want)
		}
	}
}

func TestPrefillArtifactsGroupedBySourceAndHolder(t *testing.T) {
	e := newEndpoint(t)
	a := []string{"a-1.0-py3-none-any.whl", "a-1.0-cp312-cp312-manylinux_2_28_x86_64.whl"}
	e.addProject("pypi", "a", false, a, map[string]file{a[0]: {holder: ""}, a[1]: {holder: "srv-b"}})
	e.addProject("pypi", "b", false, []string{"b-2.0-py3-none-any.whl"}, map[string]file{"b-2.0-py3-none-any.whl": {holder: "srv-b"}})
	e.addProject("pytorch", "c", true, []string{"c-3.0-py3-none-any.whl"}, map[string]file{"c-3.0-py3-none-any.whl": {holder: "srv-c"}})
	e.addProject("pypi", "d", false, []string{"d-4.0-py3-none-any.whl"}, map[string]file{"d-4.0-py3-none-any.whl": {holder: ""}})
	uv := &fakeUV{out: map[string]string{
		"one": "a==1.0\nb==2.0\nc==3.0\n",
		"two": "d==4.0\nb==2.0\n", // b again: reported once
	}}
	res, _ := run(t, newRunner(uv), newRun(pypiEntry(0, "one"), pypiEntry(1, "two")), e.base())
	if res.State != "done" {
		t.Fatalf("run %+v", res)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "pypi", Paths: []string{artifactPath("a", a[0]), artifactPath("d", "d-4.0-py3-none-any.whl")}},
		{Source: "pypi", HolderServerID: "srv-b", Paths: []string{artifactPath("a", a[1]), artifactPath("b", "b-2.0-py3-none-any.whl")}},
		{Source: "pytorch", HolderServerID: "srv-c", Paths: []string{artifactPath("c", "c-3.0-py3-none-any.whl")}},
	})
}

func TestPrefillUnsupportedType(t *testing.T) {
	e := newEndpoint(t)
	uv := &fakeUV{out: map[string]string{}}
	res, _ := run(t, newRunner(uv), newRun(
		transfer.MirrorPrefillEntry{Index: 0, Type: "npm", Spec: "left-pad"},
		pypiEntry(1, "s"),
	), e.base())
	want := transfer.MirrorPrefillEntryResult{Index: 0, State: "failed", Code: "mirror.prefill_type_unsupported", Message: "prefill does not support this source type"}
	if got := entryOf(t, res, 0); got != want {
		t.Fatalf("entry = %+v, want %+v", got, want)
	}
	if calls := uv.recorded(); len(calls) != 1 || calls[0].stdin != "s" {
		t.Fatalf("resolver runs %+v, want only the pypi entry's", calls)
	}
	if res.State != "done" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("run %+v", res)
	}
}

func TestPrefillCancelledRunFails(t *testing.T) {
	e := newEndpoint(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	uv := &fakeUV{out: map[string]string{}}
	res := newRunner(uv).Run(ctx, newRun(pypiEntry(0, "s")), e.base(), nil, func(transfer.MirrorPrefillResult) {})
	if res.State != "failed" || len(uv.recorded()) != 0 {
		t.Fatalf("cancelled run %+v, resolver runs %d", res, len(uv.recorded()))
	}
}

// TestPrefillExecRunner runs the default os/exec runner against
// testdata/fake-uv.sh, which checks its environment and argv and echoes the
// spec as the pinned list.
func TestPrefillExecRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake uv is a shell script")
	}
	script, err := filepath.Abs("testdata/fake-uv.sh")
	if err != nil {
		t.Fatal(err)
	}
	e := newEndpoint(t)
	e.addProject("pypi", "demo", false, []string{"demo-1.0-py3-none-any.whl"}, map[string]file{"demo-1.0-py3-none-any.whl": {}})
	res, _ := run(t, New(Options{UV: script}), newRun(pypiEntry(0, "demo==1.0\n")), e.base())
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{{Source: "pypi", Paths: []string{artifactPath("demo", "demo-1.0-py3-none-any.whl")}}})

	// The script refuses a spec it is told to: a non-zero exit.
	res, _ = run(t, New(Options{UV: script}), newRun(pypiEntry(0, "fail\n")), e.base())
	if got := entryOf(t, res, 0); got.Code != "mirror.prefill_resolve_failed" {
		t.Fatalf("failing uv: entry %+v", got)
	}

	// A configured path that does not exist is a missing tool.
	res, _ = run(t, New(Options{UV: filepath.Join(t.TempDir(), "uv")}), newRun(pypiEntry(0, "demo==1.0\n")), e.base())
	if got := entryOf(t, res, 0); got.Code != "mirror.prefill_tool_missing" {
		t.Fatalf("absent uv: entry %+v", got)
	}
}

func TestPrefillRefusesUnsafeSpecs(t *testing.T) {
	e := newEndpoint(t)
	want := transfer.MirrorPrefillEntryResult{Index: 0, State: "failed", Code: "mirror.prefill_resolve_failed", Message: "the resolver failed"}
	for _, spec := range []string{
		"--extra-index-url https://host.example/simple/\ntorch",
		"--index-url=https://host.example/simple/",
		"--find-links /srv/wheels",
		"-f ./wheels",
		"-r /etc/requirements.txt",
		"-c constraints.txt",
		"-e .",
		"  --trusted-host host.example",
		"pkg @ https://host.example/pkg-1.0-py3-none-any.whl",
		"pkg@ git+ssh://git@host.example/pkg.git",
		"pkg @ ./local/pkg",
		"https://host.example/pkg-1.0-py3-none-any.whl",
		"file:///srv/pkg-1.0-py3-none-any.whl",
		"pkg @ FILE:/srv/pkg.whl",
		"./local/pkg",
		"/srv/pkg-1.0-py3-none-any.whl",
		"C:\\wheels\\pkg.whl",
		"pkg-1.0-py3-none-any.whl",
		"pkg-1.0.tar.gz",
		"torch==2.8.0 \\\n--index-url https://host.example/simple/",
		"torch==2.8.0 --hash=sha256:00",
		"torch==2.8.0 ; python_version >= '3.10' --config-settings x=y",
		"torch (>=2.0)",
		"ok==1.0\nnumpy\n-r other.txt",
		// uv ends a line at a lone CR: what follows would be a new line.
		"torch; python_version >= '3.10'\rhttps:/evil.example/pkg-1.0-py3-none-any.whl",
		"torch;python_version>='3.10'\rhttp:evil.example/simple/pkg.whl",
		"pkg; python_version > '3'\r/srv/wheels/evil-1.0-py3-none-any.whl",
		"pkg; python_version > '3'\r./local/pkg",
		"pkg; python_version > '3'\r~/pkg",
		"pkg; python_version > '3'\rC:/x/pkg.whl",
		"torch\rhttps:/evil.example/x.whl",
		// Other line breaks and control characters.
		"pkg; python_version > '3'\u2028https:/evil.example/x.whl",
		"pkg; python_version > '3'\u2029./local",
		"pkg; python_version > '3'\u0085./local",
		"pkg\x00https:/evil.example/x.whl",
		"pkg\x0b./local",
		"pkg\x7f",
		"pkg\xff",
		// Markers beyond identifiers, operators, parentheses and plain strings.
		"pkg; python_version > '3' https:/evil.example/x.whl",
		"pkg; python_version > 'https:/evil.example'",
		"pkg; python_version > '3\\x'",
		"pkg; python_version > 'a@b'",
		"pkg; python_version > '3",
		"pkg; python_version > '3'; os_name == 'posix'",
		"pkg; python_version > '3' /srv/x.whl",
		"pkg; python_version > '3\t'",
		"pkg.tar",
		"pkg.TGZ",
	} {
		uv := &fakeUV{out: map[string]string{}}
		res, _ := run(t, newRunner(uv), newRun(pypiEntry(0, spec)), e.base())
		if got := entryOf(t, res, 0); got != want || len(uv.recorded()) != 0 {
			t.Errorf("%q: entry %+v, resolver runs %d; want refused before uv", spec, got, len(uv.recorded()))
		}
	}
	for _, spec := range []string{
		"torch==2.8.0",
		`vllm>=0.11; python_version >= "3.10"`,
		"numpy[extra]~=2.0",
		"Typing_Extensions >= 4.0, < 5 ; sys_platform == 'linux'",
		"torch==2.8.0+cu128  # the CUDA 12.8 build",
		"# a comment\n\n   \nrequests[socks,security] != 2.0.*\r\nfoo.bar===1.0",
		"",
		"torch==2.8.0+cu128",
		`pkg[a,b]>=1; sys_platform == "linux"`,
		"pkg===1.0",
		"pkg >=1.0, <2.0",
		"pkg ~= 1.0",
		`pkg; python_version >= "3.10" and (sys_platform == 'linux' or platform_machine != "aarch64")  # pinned`,
		"pkg; platform_release >= '5.4.0-generic'",
		"pkg;\tos_name in 'posix nt' and extra not in 'gpu'",
		"a==1\r\nb==2\r\n",
	} {
		uv := &fakeUV{out: map[string]string{}}
		res, _ := run(t, newRunner(uv), newRun(pypiEntry(0, spec)), e.base())
		if got := entryOf(t, res, 0); got.State != "ok" || len(uv.recorded()) != 1 {
			t.Errorf("%q: entry %+v, resolver runs %d; want resolved", spec, got, len(uv.recorded()))
		}
	}
}

func TestCanonicalVersion(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"1.0", "1.0"},
		{"V1.0", "1.0"},
		{"v2.8.0+CU128", "2.8.0+cu128"},
		{"01.002.0", "1.2.0"},
		{"1.0alpha1", "1.0a1"},
		{"1.0-a.1", "1.0a1"},
		{"1.0beta2", "1.0b2"},
		{"1.0.b", "1.0b0"},
		{"1.0c1", "1.0rc1"},
		{"1.0pre1", "1.0rc1"},
		{"1.0preview3", "1.0rc3"},
		{"1.0-RC_01", "1.0rc1"},
		{"1.0-1", "1.0.post1"},
		{"1.0post2", "1.0.post2"},
		{"1.0.rev3", "1.0.post3"},
		{"1.0r", "1.0.post0"},
		{"1.0_post_04", "1.0.post4"},
		{"1.0dev", "1.0.dev0"},
		{"1.0-dev-5", "1.0.dev5"},
		{"1.0a1.post2.dev3", "1.0a1.post2.dev3"},
		{"0!1.0", "1.0"},
		{"2!1.0", "2!1.0"},
		{"1.0+local-007_x", "1.0+local.7.x"},
		{"not a version", "not a version"},
	} {
		if got := canonicalVersion(c.in); got != c.want {
			t.Errorf("canonicalVersion(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// A pin matches a wheel whose file name spells the version differently.
	if !wheelOf("demo-1.0.0rc1-py3-none-any.whl", pin{name: "demo", version: "1.0.0-RC1"}) {
		t.Error("1.0.0rc1 does not match 1.0.0-RC1")
	}
	if wheelOf("demo-1.0.1-py3-none-any.whl", pin{name: "demo", version: "1.0.10"}) {
		t.Error("1.0.1 matches 1.0.10")
	}
}

func TestPrefillNoPinsWarns(t *testing.T) {
	e := newEndpoint(t)
	uv := &fakeUV{out: map[string]string{}} // stdout empty for any spec
	r := newRunner(uv)
	logs := logBuffer(r)
	res, _ := run(t, r, newRun(pypiEntry(0, "torch")), e.base())
	if res.State != "done" || !strings.Contains(logs.String(), "level=WARN msg=\"mirror: prefill resolver returned no pins\"") {
		t.Fatalf("run %+v, log:\n%s", res, logs)
	}
	logs.Reset()
	run(t, r, newRun(pypiEntry(0, "# only a comment\n")), e.base())
	if strings.Contains(logs.String(), "no pins") {
		t.Errorf("an empty spec warned:\n%s", logs)
	}
}

func TestPrefillFetchFailuresLogRedacted(t *testing.T) {
	e := newEndpoint(t)
	e.mu.Lock()
	e.pages["pytorch/simple/demo/"] = page{ctype: "text/plain", body: "bad gateway", status: http.StatusBadGateway}
	e.mu.Unlock()
	names := []string{"demo-1.0-py3-none-any.whl"}
	e.addProject("pypi", "demo", false, names, map[string]file{names[0]: {hangup: true}})
	uv := &fakeUV{out: map[string]string{"s": "demo==1.0\n"}}
	r := newRunner(uv)
	logs := logBuffer(r)
	res, _ := run(t, r, newRun(pypiEntry(0, "s")), e.base())
	if got := entryOf(t, res, 0); got.Code != "mirror.upstream_failed" {
		t.Fatalf("entry %+v", got)
	}
	out := logs.String()
	for _, msg := range []string{"mirror: prefill page fetch failed", "mirror: prefill wheel fetch failed"} {
		var line string
		for l := range strings.SplitSeq(out, "\n") {
			if strings.Contains(l, msg) {
				line = l
			}
		}
		if line == "" || !strings.Contains(line, "/r/<redacted>/") {
			t.Errorf("%q: no redacted URL in %q", msg, line)
		}
	}
	if strings.Contains(out, token) {
		t.Errorf("the run token reached the log:\n%s", out)
	}
}

func TestPrefillStalledDownloadFails(t *testing.T) {
	e := newEndpoint(t)
	names := []string{"demo-1.0-py3-none-any.whl", "demo-1.0-cp312-cp312-manylinux_2_28_x86_64.whl"}
	e.addProject("pypi", "demo", false, names, map[string]file{names[0]: {stall: true}, names[1]: {}})
	uv := &fakeUV{out: map[string]string{"s": "demo==1.0\n"}}
	r := newRunner(uv)
	r.idle = 100 * time.Millisecond
	logs := logBuffer(r)
	res, _ := run(t, r, newRun(pypiEntry(0, "s")), e.base())
	if got := entryOf(t, res, 0); got.Code != "mirror.upstream_failed" || res.State != "failed" {
		t.Fatalf("run %+v", res)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{{Source: "pypi", Paths: []string{artifactPath("demo", names[1])}}})
	if !strings.Contains(logs.String(), "idle timeout") {
		t.Errorf("the stall is not named in the log:\n%s", logs)
	}
}

func TestPrefillCancelledDuringDownload(t *testing.T) {
	e := newEndpoint(t)
	names := []string{"demo-1.0-py3-none-any.whl"}
	e.addProject("pypi", "demo", false, names, map[string]file{names[0]: {stall: true}})
	uv := &fakeUV{out: map[string]string{"s": "demo==1.0\n"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-e.stalled
		cancel()
	}()
	res := newRunner(uv).Run(ctx, newRun(pypiEntry(0, "s"), pypiEntry(1, "s")), e.base(), nil, func(transfer.MirrorPrefillResult) {})
	// The cancellation is not reported as an entry failure.
	if res.State != "failed" || res.Code != "" || len(res.Entries) != 0 || len(uv.recorded()) != 1 {
		t.Fatalf("cancelled run %+v, resolver runs %d", res, len(uv.recorded()))
	}
}

func TestPrefillCancelledDuringResolveDoesNotWarn(t *testing.T) {
	e := newEndpoint(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	uv := &fakeUV{err: context.Canceled, hook: cancel}
	r := newRunner(uv)
	logs := logBuffer(r)
	res := r.Run(ctx, newRun(pypiEntry(0, "s")), e.base(), nil, func(transfer.MirrorPrefillResult) {})
	if res.State != "failed" || res.Code != "" || len(res.Entries) != 0 {
		t.Fatalf("run %+v", res)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("a cancelled resolve warned:\n%s", logs)
	}
}

// TestPrefillTooLargeStops pins the per-run artifact cap: once a run's
// artifacts outgrow transfer.MaxPrefillArtifactBytes it ends failed with
// mirror.prefill_too_large and no paths, keeping the entry results, and the
// next entry does not run.
func TestPrefillTooLargeStops(t *testing.T) {
	e := newEndpoint(t)
	tag := strings.Repeat("a", 200)
	var names []string
	serve := map[string]file{}
	for i := range 2200 {
		n := fmt.Sprintf("demo-1.0-%d%s-py3-none-any.whl", i, tag)
		names = append(names, n)
		serve[n] = file{}
	}
	e.addProject("pypi", "demo", false, names, serve)
	uv := &fakeUV{out: map[string]string{"spec": "demo==1.0\n", "next": "demo==1.0\n"}}
	res, progress := run(t, newRunner(uv), newRun(pypiEntry(0, "spec"), pypiEntry(1, "next")), e.base())
	if res.State != "failed" || res.Code != transfer.CodePrefillTooLarge || len(res.Artifacts) != 0 {
		t.Fatalf("result %s %q artifacts=%d", res.State, res.Code, len(res.Artifacts))
	}
	if len(res.Entries) != 1 || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("entries %+v", res.Entries)
	}
	if n := len(uv.recorded()); n != 1 {
		t.Fatalf("resolver runs = %d, want 1 (the run stops)", n)
	}
	for _, p := range progress {
		if raw, _ := json.Marshal(p.Artifacts); len(raw) > transfer.MaxPrefillArtifactBytes {
			t.Fatalf("progress with %d artifact bytes", len(raw))
		}
	}
}

// TestExecRunBoundsOutput: execRun keeps the head of stderr only and fails
// a run whose stdout exceeds its bound instead of returning a cut list.
func TestExecRunBoundsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	ctx := context.Background()
	script := fmt.Sprintf("head -c %d /dev/zero >&2; echo ok", maxToolStderr+4096)
	out, errOut, err := execRun(ctx, "sh", []string{"-c", script}, nil, nil)
	if err != nil || string(out) != "ok\n" || len(errOut) != maxToolStderr {
		t.Fatalf("stderr overflow: out %q, %d stderr bytes, err %v", out, len(errOut), err)
	}
	script = fmt.Sprintf("head -c %d /dev/zero", maxToolStdout+1)
	out, _, err = execRun(ctx, "sh", []string{"-c", script}, nil, nil)
	if !errors.Is(err, errToolOutputTooLarge) || len(out) != maxToolStdout {
		t.Fatalf("stdout overflow: %d bytes, err %v", len(out), err)
	}
}

func TestHeadWriter(t *testing.T) {
	w := &headWriter{limit: 5}
	for _, p := range []string{"abc", "defg", "hij"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}
	if w.buf.String() != "abcde" || !w.cut {
		t.Fatalf("buf %q cut %v", w.buf.String(), w.cut)
	}
}

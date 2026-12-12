// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/apt"
	"op-ai-server-agent/internal/mirror/files"
	"op-ai-server-agent/internal/mirror/oci"
	"op-ai-server-agent/internal/mirror/pypi"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	aiKey      = "ai-read-key"
	storageKey = "storage-peer-key"
	peerSecret = "this-servers-peer-key"
	project    = "demo"
)

// wheels are the fake upstream's files, by version.
var wheels = map[string][]byte{
	"1.0": []byte("wheel 1.0 bytes"),
	"1.1": []byte("wheel 1.1 bytes"),
	"1.2": []byte("wheel 1.2 bytes"),
	"1.3": []byte("wheel 1.3 bytes"),
	"2.0": []byte("wheel 2.0 bytes"), // listed only on the holder's newer page
}

// upstreamVersions are the versions the upstream page lists.
var upstreamVersions = []string{"1.0", "1.1", "1.2", "1.3"}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func wheelName(v string) string { return project + "-" + v + "-py3-none-any.whl" }

// wheelPath is a wheel's path below /<source>/ (and its store key).
func wheelPath(v string) string {
	return "files/" + project + "/files.example.com/packages/" + wheelName(v)
}

// upstreamPage is the fake index's PEP 691 page for the project.
func upstreamPage() []byte { return pageFor(upstreamVersions) }

// pageFor is an upstream-form page listing versions.
func pageFor(versions []string) []byte {
	type file struct {
		Filename string            `json:"filename"`
		URL      string            `json:"url"`
		Hashes   map[string]string `json:"hashes"`
	}
	page := struct {
		Meta  map[string]string `json:"meta"`
		Name  string            `json:"name"`
		Files []file            `json:"files"`
	}{Meta: map[string]string{"api-version": "1.0"}, Name: project}
	for _, v := range versions {
		page.Files = append(page.Files, file{
			Filename: wheelName(v),
			URL:      "https://files.example.com/packages/" + wheelName(v),
			Hashes:   map[string]string{"sha256": hexSum(wheels[v])},
		})
	}
	b, _ := json.Marshal(page)
	return b
}

// fakeUpstream answers the fetcher's requests in memory and counts them.
type fakeUpstream struct {
	mu   sync.Mutex
	hits map[string]int
}

func (u *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	if u.hits == nil {
		u.hits = map[string]int{}
	}
	u.hits[r.URL.Host+r.URL.Path]++
	u.mu.Unlock()
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	switch {
	case r.URL.Host == "pypi.example.com" && r.URL.Path == "/simple/"+project+"/":
		body := upstreamPage()
		resp.StatusCode, resp.Body, resp.ContentLength = 200, io.NopCloser(bytes.NewReader(body)), int64(len(body))
		resp.Header.Set("Content-Type", "application/vnd.pypi.simple.v1+json")
	case r.URL.Host == "files.example.com":
		for v, b := range wheels {
			if r.URL.Path == "/packages/"+wheelName(v) {
				resp.StatusCode, resp.Body, resp.ContentLength = 200, io.NopCloser(bytes.NewReader(b)), int64(len(b))
				resp.Header.Set("Content-Type", "application/octet-stream")
			}
		}
	}
	return resp, nil
}

func (u *fakeUpstream) count(hostPath string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[hostPath]
}

func (u *fakeUpstream) total() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.hits {
		n += c
	}
	return n
}

func pypiSpec(name string) transfer.MirrorSourceSpec {
	return transfer.MirrorSourceSpec{
		Name: name, Type: "pypi",
		Config:        map[string]string{"index_url": "https://pypi.example.com/simple"},
		RedirectHosts: []string{"files.example.com"},
	}
}

func grant(key, kind string, sources ...string) transfer.MirrorKeyGrant {
	return transfer.MirrorKeyGrant{KeySHA256: hexSum([]byte(key)), Kind: kind, ServerID: "srv-" + kind, Sources: sources}
}

// section is a serving section for the "pypi" source opened by the ai and
// the storage key.
func section(internet bool) *transfer.MirrorServeSection {
	return &transfer.MirrorServeSection{
		Internet:  internet,
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources:   []transfer.MirrorSourceSpec{pypiSpec("pypi")},
		Keys:      []transfer.MirrorKeyGrant{grant(aiKey, "ai", "pypi"), grant(storageKey, "storage", "pypi")},
		PeerKey:   peerSecret,
	}
}

func docOf(m *transfer.MirrorServeSection) transfer.Document {
	return transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Mirror: m}}
}

type svcEnv struct {
	s   *Service
	up  *fakeUpstream
	srv *httptest.Server
}

func newSvc(t *testing.T, mod func(*Options)) *svcEnv {
	t.Helper()
	e := &svcEnv{up: &fakeUpstream{}}
	o := Options{
		Dir: t.TempDir(), AllowInternet: true,
		Adapters: []mirror.Adapter{pypi.New()},
		upstream: e.up,
	}
	if mod != nil {
		mod(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	e.s = s
	e.srv = httptest.NewServer(s.Handler())
	t.Cleanup(e.srv.Close)
	return e
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

func (a answer) code() string {
	var v struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(a.body, &v)
	return v.Code
}

func do(t *testing.T, method, rawURL, key string, h http.Header) answer {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range h {
		req.Header[k] = v
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{resp.StatusCode, resp.Header, body}
}

func (e *svcEnv) get(t *testing.T, path, key string) answer {
	t.Helper()
	return do(t, http.MethodGet, e.srv.URL+"/v1/mirror/"+path, key, nil)
}

func TestServeAuthOrder(t *testing.T) {
	e := newSvc(t, nil)
	m := section(true)
	m.Sources = append(m.Sources, pypiSpec("other"))
	m.Keys = append(m.Keys, grant("narrow-key", "ai", "other"))
	e.s.Apply(docOf(m))

	cases := []struct {
		name, path, key string
		status          int
		code            string
	}{
		{"no key", "pypi/simple/demo/", "", 401, "mirror.unauthorized"},
		{"unknown key", "pypi/simple/demo/", "nope", 401, "mirror.unauthorized"},
		{"valid key, source not served", "absent/simple/demo/", aiKey, 404, "mirror.source_unknown"},
		{"key without scope, source not served", "absent/simple/demo/", "narrow-key", 404, "mirror.source_unknown"},
		{"key without scope", "pypi/simple/demo/", "narrow-key", 403, "mirror.source_forbidden"},
		{"no key, source not served", "absent/simple/demo/", "", 401, "mirror.unauthorized"},
	}
	for _, c := range cases {
		a := e.get(t, c.path, c.key)
		if a.status != c.status || a.code() != c.code {
			t.Errorf("%s: got %d %q, want %d %q", c.name, a.status, a.body, c.status, c.code)
		}
	}
	if a := e.get(t, "pypi/simple/demo/", aiKey); a.status != 200 || !bytes.Contains(a.body, []byte("../../files/demo/files.example.com/")) {
		t.Fatalf("authorized page: %d %q", a.status, a.body)
	}
	// A malformed Authorization header is refused like a missing key.
	if a := do(t, http.MethodGet, e.srv.URL+"/v1/mirror/pypi/simple/demo/", "", http.Header{"Authorization": {"Basic " + aiKey}}); a.status != 401 {
		t.Fatalf("basic auth: %d", a.status)
	}
	// A source that leaves the document is no longer served.
	e.s.Apply(docOf(section(true)))
	if a := e.get(t, "other/simple/demo/", "narrow-key"); a.status != 401 {
		t.Fatalf("key that left the document: %d %q", a.status, a.body)
	}
	if a := e.get(t, "other/simple/demo/", aiKey); a.status != 404 || a.code() != "mirror.source_unknown" {
		t.Fatalf("source that left the document: %d %q", a.status, a.body)
	}
}

func TestServeKeyConstantTimeHash(t *testing.T) {
	e := newSvc(t, nil)
	sum := hexSum([]byte(aiKey))
	for _, c := range []struct {
		name, keySHA string
		ok           bool
	}{
		{"the key itself", aiKey, false},
		{"upper-case hash", strings.ToUpper(sum), false},
		{"truncated hash", sum[:63], false},
		{"hash of another key", hexSum([]byte("other")), false},
		{"lower-case 64-hex sha256", sum, true},
	} {
		m := section(true)
		m.Keys = []transfer.MirrorKeyGrant{{KeySHA256: c.keySHA, Kind: "ai", ServerID: "ai-1", Sources: []string{"pypi"}}}
		e.s.Apply(docOf(m))
		a := e.get(t, "pypi/simple/demo/", aiKey)
		if (a.status == 200) != c.ok {
			t.Errorf("%s: status %d, want authorized=%v", c.name, a.status, c.ok)
		}
	}
}

func TestServeMissOffline(t *testing.T) {
	for _, c := range []struct {
		name          string
		docInternet   bool
		allowInternet bool
	}{
		{"internet off in the document", false, true},
		{"local switch off", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSvc(t, func(o *Options) { o.AllowInternet = c.allowInternet })
			e.s.Apply(docOf(section(c.docInternet)))
			for _, p := range []string{"pypi/simple/demo/", "pypi/" + wheelPath("1.0")} {
				a := e.get(t, p, aiKey)
				if a.status != 404 || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
					t.Fatalf("%s: %d %v %q", p, a.status, a.header, a.body)
				}
			}
			if n := e.up.total(); n != 0 {
				t.Fatalf("%d upstream requests while offline", n)
			}
		})
	}
	// The switch is read per fetch: a document turning internet on takes
	// effect at once.
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(false)))
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != 404 {
		t.Fatalf("offline: %d", a.status)
	}
	e.s.Apply(docOf(section(true)))
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != 200 || !bytes.Equal(a.body, wheels["1.0"]) {
		t.Fatalf("online: %d %q", a.status, a.body)
	}
}

func TestServeHeadAndMethods(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	base := e.srv.URL + "/v1/mirror/pypi/"
	if a := do(t, http.MethodHead, base+"simple/demo/", aiKey, nil); a.status != 200 || len(a.body) != 0 {
		t.Fatalf("HEAD page: %d %q", a.status, a.body)
	}
	a := do(t, http.MethodHead, base+wheelPath("1.0"), aiKey, nil)
	if a.status != 200 || len(a.body) != 0 || a.header.Get("Content-Length") != strconv.Itoa(len(wheels["1.0"])) {
		t.Fatalf("HEAD wheel: %d %v", a.status, a.header)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		for _, key := range []string{aiKey, ""} {
			a := do(t, m, base+"simple/demo/", key, nil)
			if a.status != http.StatusMethodNotAllowed || a.header.Get("Allow") != "GET, HEAD" {
				t.Fatalf("%s (key %v): %d %v", m, key != "", a.status, a.header)
			}
		}
	}
	if a := do(t, http.MethodGet, base+wheelPath("1.0"), aiKey, nil); a.status != 200 || !bytes.Equal(a.body, wheels["1.0"]) {
		t.Fatalf("GET wheel: %d %q", a.status, a.body)
	}
}

func TestPrefillOriginOnlyForStorageKeys(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	prefill := http.Header{mirror.HeaderOrigin: {mirror.PrefillOrigin}}
	for _, c := range []struct {
		version string
		key     string
		h       http.Header
		want    store.Origin
	}{
		{"1.0", aiKey, prefill, store.OriginOnDemand},
		{"1.1", storageKey, nil, store.OriginOnDemand},
		{"1.2", storageKey, http.Header{mirror.HeaderOrigin: {"something"}}, store.OriginOnDemand},
		{"1.3", storageKey, prefill, store.OriginPrefill},
	} {
		a := do(t, http.MethodGet, e.srv.URL+"/v1/mirror/pypi/"+wheelPath(c.version), c.key, c.h)
		if a.status != 200 {
			t.Fatalf("%s: %d", c.version, a.status)
		}
		ent, ok := e.s.st.Lookup("pypi", wheelPath(c.version))
		if !ok || ent.Origin != c.want {
			t.Errorf("%s: entry %+v %v, want origin %d", c.version, ent, ok, c.want)
		}
	}
}

// fakeHolder is another mirror server's listener: it serves the project
// page in its stored (rewritten) form, listing 2.0 as well, wheels 1.0 and
// 2.0 intact, wheel 1.1 with the wrong bytes and everything else as a miss
// offline. A non-nil gate holds the first page answer until it is closed.
type fakeHolder struct {
	srv  *httptest.Server
	gate chan struct{}
	// pageAsked is closed when the first page request arrives.
	pageAsked chan struct{}

	mu         sync.Mutex
	auth       map[string]bool
	authByPath map[string]string
	origins    map[string]bool
	paths      []string
	pageOnce   sync.Once
}

func newFakeHolder(t *testing.T) *fakeHolder {
	t.Helper()
	h := &fakeHolder{auth: map[string]bool{}, authByPath: map[string]string{}, origins: map[string]bool{}, pageAsked: make(chan struct{})}
	page := bytes.ReplaceAll(pageFor(append(slices.Clone(upstreamVersions), "2.0")), []byte("https://files.example.com/"), []byte("../../files/demo/files.example.com/"))
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.auth[r.Header.Get("Authorization")] = true
		h.authByPath[r.URL.Path] = r.Header.Get("Authorization")
		h.origins[r.Header.Get(mirror.HeaderOrigin)] = true
		h.paths = append(h.paths, r.URL.Path)
		gate := h.gate
		h.mu.Unlock()
		switch r.URL.Path {
		case "/v1/mirror/pypi/simple/demo/":
			first := false
			h.pageOnce.Do(func() { first = true; close(h.pageAsked) })
			if first && gate != nil {
				<-gate
			}
			w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
			_, _ = w.Write(page)
		case "/v1/mirror/pypi/" + wheelPath("1.0"):
			_, _ = w.Write(wheels["1.0"])
		case "/v1/mirror/pypi/" + wheelPath("2.0"):
			_, _ = w.Write(wheels["2.0"])
		case "/v1/mirror/pypi/" + wheelPath("1.1"):
			_, _ = w.Write([]byte("tampered bytes!"))
		default:
			w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// endpoint is the holder as the document names it.
func (h *fakeHolder) endpoint(t *testing.T, id string) transfer.MirrorEndpoint {
	t.Helper()
	host, port, err := net.SplitHostPort(h.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	return transfer.MirrorEndpoint{ServerID: id, Host: host, Port: p, TLS: true, ServerName: "example.com"}
}

// peerTLS trusts the httptest servers' certificate.
func peerTLS(srv *httptest.Server) func(string) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return func(name string) *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12}
	}
}

// waitReport polls Report until ok accepts it.
func waitReport(t *testing.T, s *Service, ok func(*transfer.MirrorReport) bool) *transfer.MirrorReport {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r := s.Report()
		if r.Mirror != nil && ok(r.Mirror) {
			return r.Mirror
		}
		if time.Now().After(deadline) {
			t.Fatalf("report never matched; last %+v", r.Mirror)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fillDone(run string) func(*transfer.MirrorReport) bool {
	return func(m *transfer.MirrorReport) bool {
		for _, f := range m.Fills {
			if f.RunID == run && f.State != "running" {
				return true
			}
		}
		return false
	}
}

func fillOf(m *transfer.MirrorReport, run string) transfer.MirrorFillResult {
	for _, f := range m.Fills {
		if f.RunID == run {
			return f
		}
	}
	return transfer.MirrorFillResult{}
}

func TestFillFromHolderThenUpstream(t *testing.T) {
	holder := newFakeHolder(t)
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(holder.srv) })
	m := section(true)
	m.Fills = []transfer.MirrorFill{{
		RunID: "run-1", Source: "pypi", Holder: holder.endpoint(t, "holder-1"),
		Paths: []string{
			wheelPath("1.0"), // the holder has it
			wheelPath("1.1"), // the holder's bytes fail the hash: upstream
			wheelPath("1.2"), // a miss on the holder: upstream
			"files/demo/files.example.com/packages/" + wheelName("9.9"), // nowhere
		},
	}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, fillDone("run-1"))
	if f := fillOf(r, "run-1"); f.State != "done" || f.Done != 3 || f.Failed != 1 || f.Source != "pypi" {
		t.Fatalf("fill result %+v", f)
	}
	for _, v := range []string{"1.0", "1.1", "1.2"} {
		ent, ok := e.s.st.Lookup("pypi", wheelPath(v))
		if !ok || ent.SHA256 != hexSum(wheels[v]) || ent.Origin != store.OriginPrefill {
			t.Errorf("%s: entry %+v %v", v, ent, ok)
		}
	}
	if n := e.up.count("files.example.com/packages/" + wheelName("1.0")); n != 0 {
		t.Errorf("wheel 1.0 fetched upstream %d times; the holder had it", n)
	}
	for _, v := range []string{"1.1", "1.2"} {
		if n := e.up.count("files.example.com/packages/" + wheelName(v)); n != 1 {
			t.Errorf("wheel %s fetched upstream %d times, want 1", v, n)
		}
	}
	holder.mu.Lock()
	if len(holder.auth) != 1 || !holder.auth["Bearer "+peerSecret] || len(holder.origins) != 1 || !holder.origins[mirror.PrefillOrigin] {
		t.Errorf("holder saw auth %v origins %v", holder.auth, holder.origins)
	}
	holder.mu.Unlock()

	// Offline: a stored path is done, a miss on the holder fails.
	m = section(false)
	m.Fills = []transfer.MirrorFill{{
		RunID: "run-2", Source: "pypi", Holder: holder.endpoint(t, "holder-1"),
		Paths: []string{wheelPath("1.0"), wheelPath("1.3")},
	}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, fillDone("run-2"))
	if f := fillOf(r, "run-2"); f.State != "done" || f.Done != 1 || f.Failed != 1 {
		t.Fatalf("offline fill result %+v", f)
	}
	if n := e.up.count("files.example.com/packages/" + wheelName("1.3")); n != 0 {
		t.Fatalf("wheel 1.3 fetched upstream while offline")
	}

	// A fill for a source this server does not serve fails as a whole.
	m = section(true)
	m.Fills = []transfer.MirrorFill{{RunID: "run-3", Source: "absent", Holder: holder.endpoint(t, "holder-1"), Paths: []string{"x"}}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, fillDone("run-3"))
	if f := fillOf(r, "run-3"); f.State != "failed" || f.Code != "mirror.source_unknown" || f.Failed != 1 {
		t.Fatalf("unserved fill result %+v", f)
	}
}

func deleteOf(m *transfer.MirrorReport, id string) (transfer.MirrorCacheDeleteResult, bool) {
	for _, d := range m.CacheDeletes {
		if d.ID == id {
			return d, true
		}
	}
	return transfer.MirrorCacheDeleteResult{}, false
}

func deleteDone(id string) func(*transfer.MirrorReport) bool {
	return func(m *transfer.MirrorReport) bool {
		d, ok := deleteOf(m, id)
		return ok && d.State != "running"
	}
}

func TestCacheDeleteReported(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	for _, v := range []string{"1.0", "1.1"} {
		if a := e.get(t, "pypi/"+wheelPath(v), aiKey); a.status != 200 {
			t.Fatalf("%s: %d", v, a.status)
		}
	}
	m := section(true)
	m.CacheDeletes = []transfer.MirrorCacheDelete{{ID: "del-1", Source: "pypi", Prefix: "files/"}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, deleteDone("del-1"))
	d, _ := deleteOf(r, "del-1")
	want := int64(len(wheels["1.0"]) + len(wheels["1.1"]))
	if d.State != "done" || d.Entries != 2 || d.Bytes != want {
		t.Fatalf("delete result %+v, want 2 entries, %d bytes", d, want)
	}
	if _, ok := e.s.st.Lookup("pypi", wheelPath("1.0")); ok {
		t.Fatal("wheel still stored")
	}
	if _, ok := e.s.st.Lookup("pypi", "simple/demo/"); !ok {
		t.Fatal("the page outside the prefix was deleted")
	}
	// A source that left the document keeps its entries until a delete.
	m = section(true)
	m.Sources = []transfer.MirrorSourceSpec{pypiSpec("other")}
	m.CacheDeletes = []transfer.MirrorCacheDelete{{ID: "del-2", Source: "pypi"}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, deleteDone("del-2"))
	if d, _ := deleteOf(r, "del-2"); d.State != "done" || d.Entries != 1 {
		t.Fatalf("delete of a source no longer served: %+v", d)
	}
	// An invalid source name fails.
	m.CacheDeletes = []transfer.MirrorCacheDelete{{ID: "del-3", Source: "../x"}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, deleteDone("del-3"))
	if d, _ := deleteOf(r, "del-3"); d.State != "failed" {
		t.Fatalf("invalid delete: %+v", d)
	}
}

// fakeRunner is a PrefillRunner that reports progress once and returns done.
type fakeRunner struct {
	mu    sync.Mutex
	runs  []string
	bases []string
}

func (f *fakeRunner) Run(_ context.Context, run transfer.MirrorPrefillRun, base string, _ func() []mirror.FetchRecord, progress func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	f.mu.Lock()
	f.runs = append(f.runs, run.RunID)
	f.bases = append(f.bases, base)
	f.mu.Unlock()
	progress(transfer.MirrorPrefillResult{RunID: run.RunID, State: "running"})
	return transfer.MirrorPrefillResult{
		RunID: run.RunID, State: "done",
		Entries:   []transfer.MirrorPrefillEntryResult{{Index: 0, State: "ok"}},
		Artifacts: []transfer.MirrorArtifacts{{Source: "pypi", Paths: []string{wheelPath("1.0")}}},
	}
}

func (f *fakeRunner) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.runs...)
}

func TestTerminalResultsRepeatUntilDropped(t *testing.T) {
	runner := &fakeRunner{}
	e := newSvc(t, func(o *Options) { o.Prefill = runner })
	e.s.Apply(docOf(section(true)))
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != 200 {
		t.Fatal(a.status)
	}
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "pre-1", Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi"}}}}
	m.CacheDeletes = []transfer.MirrorCacheDelete{{ID: "del-1", Source: "pypi", Prefix: "files/"}}
	m.Fills = []transfer.MirrorFill{{RunID: "pre-0", Source: "absent", Paths: []string{"x"}}}
	terminal := func(r *transfer.MirrorReport) bool {
		d, ok := deleteOf(r, "del-1")
		return ok && d.State == "done" && len(r.Prefill) == 1 && r.Prefill[0].State == "done" &&
			len(r.Fills) == 1 && r.Fills[0].State == "failed"
	}
	e.s.Apply(docOf(m))
	waitReport(t, e.s, terminal)
	// Re-applying the same document repeats the results without re-running.
	for range 3 {
		e.s.Apply(docOf(m))
		r := e.s.Report().Mirror
		if r == nil || !terminal(r) {
			t.Fatalf("results not repeated: %+v", r)
		}
		if d, _ := deleteOf(r, "del-1"); d.Entries != 1 {
			t.Fatalf("delete re-ran: %+v", d)
		}
	}
	if c := runner.calls(); len(c) != 1 {
		t.Fatalf("prefill runs = %v, want one", c)
	}
	p := e.s.Report().Mirror.Prefill[0]
	if p.RunID != "pre-1" || len(p.Artifacts) != 1 || p.Artifacts[0].Paths[0] != wheelPath("1.0") {
		t.Fatalf("prefill result %+v", p)
	}
	// Once they leave the document they are gone.
	e.s.Apply(docOf(section(true)))
	if r := e.s.Report(); r.Mirror != nil {
		t.Fatalf("results after they left: %+v", r.Mirror)
	}
}

func TestPrefillWithoutRunnerFails(t *testing.T) {
	e := newSvc(t, nil)
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "pre-1"}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, func(m *transfer.MirrorReport) bool { return len(m.Prefill) == 1 && m.Prefill[0].State != "running" })
	if p := r.Prefill[0]; p.State != "failed" || p.Code != "mirror.prefill_tool_missing" {
		t.Fatalf("prefill result %+v", p)
	}
}

func TestCapsUsageAndTypes(t *testing.T) {
	uv := filepath.Join(t.TempDir(), "uv")
	if err := os.WriteFile(uv, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tool string
		want bool
	}{
		{"", false},
		{"uv", false},
		{filepath.Join(t.TempDir(), "missing-uv"), false},
		{t.TempDir(), false}, // a directory
		{uv, true},
	} {
		e := newSvc(t, func(o *Options) { o.ToolUV = c.tool; o.LocalMax = 1 << 30 })
		caps := e.s.Caps()
		if got, ok := caps.Tools["uv"]; !ok || got != c.want {
			t.Errorf("tool %q: Tools = %v", c.tool, caps.Tools)
		}
		if len(caps.Types) != 1 || caps.Types[0].Type != "pypi" || caps.Types[0].AdapterVersion != 2 {
			t.Errorf("types %+v", caps.Types)
		}
		if !caps.Internet || caps.MaxBytes != 1<<30 {
			t.Errorf("caps %+v", caps)
		}
	}
	e := newSvc(t, func(o *Options) { o.AllowInternet = false })
	e.s.Apply(docOf(section(false)))
	if caps := e.s.Caps(); caps.Internet || len(caps.Usage) != 0 || caps.Usage == nil {
		t.Fatalf("empty caps %+v", caps)
	}
	e2 := newSvc(t, nil)
	e2.s.Apply(docOf(section(true)))
	if a := e2.get(t, "pypi/"+wheelPath("1.0"), storageKey); a.status != 200 {
		t.Fatal(a.status)
	}
	if a := do(t, http.MethodGet, e2.srv.URL+"/v1/mirror/pypi/"+wheelPath("1.1"), storageKey, http.Header{mirror.HeaderOrigin: {mirror.PrefillOrigin}}); a.status != 200 {
		t.Fatal(a.status)
	}
	caps := e2.s.Caps()
	if len(caps.Usage) != 1 {
		t.Fatalf("usage %+v", caps.Usage)
	}
	u := caps.Usage[0]
	pageLen := int64(0)
	if ent, ok := e2.s.st.Lookup("pypi", "simple/demo/"); ok {
		pageLen = ent.Size
	}
	wantBytes := int64(len(wheels["1.0"])+len(wheels["1.1"])) + pageLen
	// The prefill request read the project page the first request stored,
	// which marks it prefill too.
	wantPrefill := int64(len(wheels["1.1"])) + pageLen
	if u.Source != "pypi" || u.Entries != 3 || u.Bytes != wantBytes || u.PrefillBytes != wantPrefill {
		t.Fatalf("usage %+v, want 3 entries, %d bytes, %d prefill bytes", u, wantBytes, wantPrefill)
	}
	if caps.SpaceExhausted {
		t.Fatal("space exhausted with room left")
	}
}

// TestCapsReportSpaceExhausted: a file refused under keep for lack of space
// answers 507 and the caps report the store full.
func TestCapsReportSpaceExhausted(t *testing.T) {
	e := newSvc(t, func(o *Options) { o.LocalMax = 64 })
	e.s.Apply(docOf(section(true)))
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != http.StatusInsufficientStorage || a.code() != "mirror.space_exhausted" {
		t.Fatalf("over the cap: %d %q", a.status, a.body)
	}
	if !e.s.Caps().SpaceExhausted {
		t.Fatal("caps do not report the store full")
	}
}

// TestCapsReportUsedBytes: the caps carry the store's total, each blob
// once, the figure the portal compares with the cap.
func TestCapsReportUsedBytes(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	if got := e.s.Caps().UsedBytes; got != 0 {
		t.Fatalf("empty store: UsedBytes = %d", got)
	}
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != 200 {
		t.Fatalf("fetch: %d %q", a.status, a.body)
	}
	c := e.s.Caps()
	if c.UsedBytes <= 0 || c.UsedBytes != e.s.st.TotalBytes() {
		t.Fatalf("UsedBytes = %d, store total %d", c.UsedBytes, e.s.st.TotalBytes())
	}
}

// TestUnknownTypeNotServed: a source whose type no adapter implements is not
// served.
func TestUnknownTypeNotServed(t *testing.T) {
	e := newSvc(t, nil)
	m := section(true)
	m.Sources = append(m.Sources, transfer.MirrorSourceSpec{Name: "apt", Type: "apt", Config: map[string]string{}})
	m.Keys = []transfer.MirrorKeyGrant{grant(aiKey, "ai", "pypi", "apt")}
	e.s.Apply(docOf(m))
	e.s.Apply(docOf(m))
	if a := e.get(t, "apt/dists/", aiKey); a.status != 404 || a.code() != "mirror.source_unknown" {
		t.Fatalf("apt: %d %q", a.status, a.body)
	}
	if a := e.get(t, "pypi/simple/demo/", aiKey); a.status != 200 {
		t.Fatalf("pypi: %d", a.status)
	}
}

func TestNewRejectsBadOptions(t *testing.T) {
	if _, err := New(Options{Adapters: []mirror.Adapter{pypi.New()}}); err == nil {
		t.Fatal("no dir accepted")
	}
	if _, err := New(Options{Dir: t.TempDir(), Adapters: []mirror.Adapter{pypi.New(), pypi.New()}}); err == nil {
		t.Fatal("duplicate adapter type accepted")
	}
}

func (h *fakeHolder) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.paths)
}

// TestFillRetakesPageFromHolder: a fresh local page that predates a file
// the holder lists does not fail the path; the page is re-taken from the
// holder once.
func TestFillRetakesPageFromHolder(t *testing.T) {
	holder := newFakeHolder(t)
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(holder.srv) })
	e.s.Apply(docOf(section(true)))
	// The local page is fresh and does not list 2.0 (nor does upstream).
	if a := e.get(t, "pypi/simple/demo/", aiKey); a.status != 200 || bytes.Contains(a.body, []byte(wheelName("2.0"))) {
		t.Fatalf("local page: %d", a.status)
	}
	m := section(true)
	m.Fills = []transfer.MirrorFill{{RunID: "run-1", Source: "pypi", Holder: holder.endpoint(t, "holder-1"), Paths: []string{wheelPath("2.0")}}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, fillDone("run-1"))
	if f := fillOf(r, "run-1"); f.State != "done" || f.Done != 1 || f.Failed != 0 {
		t.Fatalf("fill result %+v", f)
	}
	if ent, ok := e.s.st.Lookup("pypi", wheelPath("2.0")); !ok || ent.SHA256 != hexSum(wheels["2.0"]) {
		t.Fatalf("entry %+v %v", ent, ok)
	}
	want := []string{"/v1/mirror/pypi/simple/demo/", "/v1/mirror/pypi/" + wheelPath("2.0")}
	if got := holder.requests(); !slices.Equal(got, want) {
		t.Fatalf("holder requests %q, want %q", got, want)
	}
}

// TestFillReadsPeerKeyPerRequest: a peer key rotated while a fill runs is
// used from the next holder request on.
func TestFillReadsPeerKeyPerRequest(t *testing.T) {
	holder := newFakeHolder(t)
	holder.gate = make(chan struct{})
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(holder.srv) })
	m := section(false)
	m.Fills = []transfer.MirrorFill{{RunID: "run-1", Source: "pypi", Holder: holder.endpoint(t, "holder-1"), Paths: []string{wheelPath("1.0")}}}
	e.s.Apply(docOf(m))
	select {
	case <-holder.pageAsked:
	case <-time.After(10 * time.Second):
		t.Fatal("the holder was never asked")
	}
	m.PeerKey = "rotated-peer-key"
	e.s.Apply(docOf(m))
	close(holder.gate)
	r := waitReport(t, e.s, fillDone("run-1"))
	if f := fillOf(r, "run-1"); f.Done != 1 {
		t.Fatalf("fill result %+v", f)
	}
	holder.mu.Lock()
	defer holder.mu.Unlock()
	if got := holder.authByPath["/v1/mirror/pypi/simple/demo/"]; got != "Bearer "+peerSecret {
		t.Errorf("page asked with %q", got)
	}
	if got := holder.authByPath["/v1/mirror/pypi/"+wheelPath("1.0")]; got != "Bearer rotated-peer-key" {
		t.Errorf("wheel asked with %q, want the rotated key", got)
	}
}

// TestFillWithoutPeerKeySkipsHolder: without a peer key the holder is never
// asked (no empty bearer); online the path comes from upstream, offline it
// fails.
func TestFillWithoutPeerKeySkipsHolder(t *testing.T) {
	holder := newFakeHolder(t)
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(holder.srv) })
	m := section(true)
	m.PeerKey = ""
	m.Fills = []transfer.MirrorFill{{RunID: "run-1", Source: "pypi", Holder: holder.endpoint(t, "holder-1"), Paths: []string{wheelPath("1.0")}}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, fillDone("run-1"))
	if f := fillOf(r, "run-1"); f.Done != 1 {
		t.Fatalf("online fill result %+v", f)
	}
	m = section(false)
	m.PeerKey = ""
	m.Fills = []transfer.MirrorFill{{RunID: "run-2", Source: "pypi", Holder: holder.endpoint(t, "holder-1"), Paths: []string{wheelPath("1.1")}}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, fillDone("run-2"))
	if f := fillOf(r, "run-2"); f.Failed != 1 {
		t.Fatalf("offline fill result %+v", f)
	}
	if got := holder.requests(); len(got) != 0 {
		t.Fatalf("holder asked without a peer key: %q", got)
	}
}

// sizedRunner is a PrefillRunner whose runs return artifacts of the encoded
// size set per run id.
type sizedRunner struct{ sizes map[string]int }

func (f *sizedRunner) Run(_ context.Context, run transfer.MirrorPrefillRun, _ string, _ func() []mirror.FetchRecord, _ func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	path := wheelPath("1.0") + strings.Repeat("x", 900)
	var paths []string
	for size := 0; size < f.sizes[run.RunID]; size += len(path) + 3 {
		paths = append(paths, path)
	}
	return transfer.MirrorPrefillResult{
		RunID: run.RunID, State: "done",
		Entries:   []transfer.MirrorPrefillEntryResult{{Index: 0, State: "ok"}},
		Artifacts: []transfer.MirrorArtifacts{{Source: "pypi", Paths: paths}},
	}
}

// TestPrefillReportStaysWithinFrame pins the agent-side bounds: a run whose
// artifacts outgrow transfer.MaxPrefillArtifactBytes is reported failed
// mirror.prefill_too_large without paths, and results that together outgrow
// the report budget are deferred until the ones before them leave.
func TestPrefillReportStaysWithinFrame(t *testing.T) {
	runner := &sizedRunner{sizes: map[string]int{"big": 600 << 10, "mid-1": 400 << 10, "mid-2": 400 << 10}}
	e := newSvc(t, func(o *Options) { o.Prefill = runner })
	src := []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi"}}
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "big", Sources: src}, {RunID: "mid-1", Sources: src}, {RunID: "mid-2", Sources: src}}
	e.s.Apply(docOf(m))
	within := func(r *transfer.MirrorReport) {
		t.Helper()
		raw, err := json.Marshal(r)
		if err != nil || len(raw) > transfer.MaxPrefillReportBytes+(4<<10) {
			t.Fatalf("report %d bytes (%v)", len(raw), err)
		}
	}
	r := waitReport(t, e.s, func(r *transfer.MirrorReport) bool {
		within(r)
		return len(r.Prefill) == 3 && r.Prefill[0].State == "failed" && r.Prefill[1].State == "done"
	})
	if p := r.Prefill[0]; p.RunID != "big" || p.Code != transfer.CodePrefillTooLarge || len(p.Artifacts) != 0 || len(p.Entries) != 1 {
		t.Fatalf("oversized run: %+v code=%q artifacts=%d", p.State, p.Code, len(p.Artifacts))
	}
	if p := r.Prefill[2]; p.RunID != "mid-2" || p.State != "running" || len(p.Artifacts) != 0 {
		t.Fatalf("third run not deferred: %+v artifacts=%d", p.State, len(p.Artifacts))
	}
	// Once the earlier results leave the document, the deferred one goes whole.
	m.Prefill = m.Prefill[2:]
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, func(r *transfer.MirrorReport) bool {
		within(r)
		return len(r.Prefill) == 1 && r.Prefill[0].State == "done"
	})
	if p := r.Prefill[0]; p.RunID != "mid-2" || len(p.Artifacts) != 1 || len(p.Artifacts[0].Paths) == 0 {
		t.Fatalf("deferred run after release: %+v", p)
	}
}

// stubAdapter is an adapter of a given type that serves nothing.
type stubAdapter struct {
	typ        string
	unverified bool
}

func (a stubAdapter) Type() sample.MirrorType {
	return sample.MirrorType{Type: a.typ, AdapterVersion: 1, Unverified: a.unverified}
}
func (stubAdapter) BaseURLField() string { return "base_url" }
func (stubAdapter) Handler(mirror.Env) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
}

func TestOnlyUnverifiedTypesAllowUnverified(t *testing.T) {
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{stubAdapter{typ: "strict"}, stubAdapter{typ: "lax", unverified: true}}
	})
	cfg := map[string]string{"base_url": "https://up.example/"}
	e.s.Apply(docOf(&transfer.MirrorServeSection{
		Internet:  true,
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{
			{Name: "a", Type: "strict", Config: cfg},
			{Name: "b", Type: "lax", Config: cfg},
		},
		PeerKey: peerSecret,
	}))
	c := e.s.cfg.Load()
	if c.sources["a"] == nil || c.sources["b"] == nil {
		t.Fatalf("sources = %v", c.sources)
	}
	if c.sources["a"].src.AllowUnverified {
		t.Error("a strict type's source allows unverified content")
	}
	if !c.sources["b"].src.AllowUnverified {
		t.Error("an unverified type's source does not allow unverified content")
	}
}

// TestFillCopiesUnverifiedMark: a fill takes a file from a holder as the
// holder stores it: an unverified holder entry fills unverified (with the
// same SHA-256), a verified one fills verified.
func TestFillCopiesUnverifiedMark(t *testing.T) {
	unverifiedBody, verifiedBody := []byte("unverified release asset"), []byte("verified release asset")
	holder := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/mirror/gh/o/r/releases/download/v1/u.bin":
			w.Header().Set(mirror.HeaderSHA256, hexSum(unverifiedBody))
			w.Header().Set(mirror.HeaderUnverified, "1")
			_, _ = w.Write(unverifiedBody)
		case "/v1/mirror/gh/o/r/releases/download/v1/v.bin":
			w.Header().Set(mirror.HeaderSHA256, hexSum(verifiedBody))
			_, _ = w.Write(verifiedBody)
		default:
			w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(holder.Close)
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{files.New()}
		o.PeerTLS = peerTLS(holder)
	})
	host, port, err := net.SplitHostPort(holder.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, _ := strconv.Atoi(port)
	m := &transfer.MirrorServeSection{
		Internet:  false,
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{{
			Name: "gh", Type: "files",
			Config: map[string]string{"base_url": "https://github.example.com"},
		}},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "gh")},
		PeerKey: peerSecret,
		Fills: []transfer.MirrorFill{{
			RunID: "run-u", Source: "gh",
			Holder: transfer.MirrorEndpoint{ServerID: "holder-1", Host: host, Port: portNum, TLS: true, ServerName: "example.com"},
			Paths:  []string{"o/r/releases/download/v1/u.bin", "o/r/releases/download/v1/v.bin"},
		}},
	}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, fillDone("run-u"))
	if f := fillOf(r, "run-u"); f.State != "done" || f.Done != 2 || f.Failed != 0 {
		t.Fatalf("fill result %+v", f)
	}
	for _, tc := range []struct {
		key        string
		body       []byte
		unverified bool
	}{
		{"o/r/releases/download/v1/u.bin", unverifiedBody, true},
		{"o/r/releases/download/v1/v.bin", verifiedBody, false},
	} {
		ent, ok := e.s.st.Lookup("gh", tc.key)
		if !ok || ent.SHA256 != hexSum(tc.body) || ent.Unverified != tc.unverified {
			t.Errorf("%s: entry %+v %v, want unverified=%v", tc.key, ent, ok, tc.unverified)
		}
	}
	if n := e.up.total(); n != 0 {
		t.Errorf("upstream requests = %d", n)
	}
}

// TestCacheEntryDelete: an entry delete (cache_entry_deletes) removes only
// the entry with that very key -- a mere prefix of a key removes nothing --
// and its result is reported in cache_deletes by id.
func TestCacheEntryDelete(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	for _, v := range []string{"1.0", "1.1"} {
		if a := e.get(t, "pypi/"+wheelPath(v), aiKey); a.status != 200 {
			t.Fatalf("%s: %d", v, a.status)
		}
	}
	m := section(true)
	m.CacheEntryDeletes = []transfer.MirrorCacheEntryDelete{{ID: "x1", Source: "pypi", Key: wheelPath("1.0")[:len(wheelPath("1.0"))-2]}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, deleteDone("x1"))
	if d, _ := deleteOf(r, "x1"); d.State != "done" || d.Entries != 0 || d.Bytes != 0 {
		t.Fatalf("entry delete of a mere prefix: %+v", d)
	}
	m.CacheEntryDeletes = []transfer.MirrorCacheEntryDelete{{ID: "x2", Source: "pypi", Key: wheelPath("1.0")}}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, deleteDone("x2"))
	if d, _ := deleteOf(r, "x2"); d.State != "done" || d.Entries != 1 || d.Bytes != int64(len(wheels["1.0"])) {
		t.Fatalf("entry delete: %+v", d)
	}
	if _, ok := e.s.st.Lookup("pypi", wheelPath("1.0")); ok {
		t.Fatal("entry still stored")
	}
	if _, ok := e.s.st.Lookup("pypi", wheelPath("1.1")); !ok {
		t.Fatal("entry delete removed a neighbour")
	}
}

// TestCacheEntryDeleteRunsOncePerID: an entry delete runs once per id; a
// repeat of the id (in either delete array, or a re-applied document) does
// not run it again, so a re-fetched entry stays.
func TestCacheEntryDeleteRunsOncePerID(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(section(true)))
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != 200 {
		t.Fatalf("get: %d", a.status)
	}
	m := section(true)
	m.CacheEntryDeletes = []transfer.MirrorCacheEntryDelete{
		{ID: "x1", Source: "pypi", Key: wheelPath("1.0")},
		{ID: "x1", Source: "pypi", Key: wheelPath("1.1")},
	}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, deleteDone("x1"))
	if len(r.CacheDeletes) != 1 {
		t.Fatalf("results = %+v, want one per id", r.CacheDeletes)
	}
	if a := e.get(t, "pypi/"+wheelPath("1.0"), aiKey); a.status != 200 {
		t.Fatalf("re-get: %d", a.status)
	}
	m.CacheDeletes = []transfer.MirrorCacheDelete{{ID: "x1", Source: "pypi", Prefix: ""}}
	e.s.Apply(docOf(m))
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, deleteDone("x1"))
	if d, _ := deleteOf(r, "x1"); d.Entries != 1 {
		t.Fatalf("result changed on a repeat: %+v", d)
	}
	if _, ok := e.s.st.Lookup("pypi", wheelPath("1.0")); !ok {
		t.Fatal("a repeated id ran again")
	}
}

// ociRegistry is an anonymous registry behind the holder's fetcher: one tag
// manifest (with its digest), the same manifest by digest, and one blob.
type ociRegistry struct {
	manifest, blob []byte
	mu             sync.Mutex
	n              int
}

func (u *ociRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	u.n++
	u.mu.Unlock()
	md, bd := "sha256:"+hexSum(u.manifest), "sha256:"+hexSum(u.blob)
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	set := func(b []byte, ctype string) {
		resp.StatusCode, resp.Body, resp.ContentLength = 200, io.NopCloser(bytes.NewReader(b)), int64(len(b))
		resp.Header.Set("Content-Type", ctype)
	}
	switch r.URL.Path {
	case "/v2/library/ubuntu/manifests/24.04", "/v2/library/ubuntu/manifests/" + md:
		set(u.manifest, "application/vnd.oci.image.index.v1+json")
		resp.Header.Set("Docker-Content-Digest", md)
	case "/v2/library/ubuntu/blobs/" + bd:
		set(u.blob, "application/octet-stream")
	}
	return resp, nil
}

func ociSpec() transfer.MirrorSourceSpec {
	return transfer.MirrorSourceSpec{
		Name: "hub", Type: "oci",
		Config:        map[string]string{oci.BaseURLField: "https://registry.example.org", oci.LibraryPrefixField: "true"},
		RedirectHosts: []string{},
	}
}

// newOCIHolder is a holder service that stored the tag 24.04 of ubuntu
// (meta), its digest copy and the blob from reg, through its own adapter.
// The fill's peer key is a storage key there.
func newOCIHolder(t *testing.T, reg *ociRegistry) *svcEnv {
	t.Helper()
	holder := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{oci.New()}
		o.upstream = reg
	})
	holder.s.Apply(docOf(&transfer.MirrorServeSection{
		Internet: true, Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{ociSpec()},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "hub"), grant(peerSecret, "storage", "hub")},
		PeerKey: "the-holders-own-peer-key",
	}))
	for _, p := range []string{"hub/v2/ubuntu/manifests/24.04", "hub/v2/ubuntu/blobs/sha256:" + hexSum(reg.blob)} {
		if a := holder.get(t, p, aiKey); a.status != http.StatusOK {
			t.Fatalf("holder %s: %d %s", p, a.status, a.body)
		}
	}
	return holder
}

// ociFillSection is an offline serving section for the "hub" source with
// one fill of paths from holder (plain HTTP).
func ociFillSection(t *testing.T, holder *httptest.Server, paths ...string) *transfer.MirrorServeSection {
	t.Helper()
	host, port, err := net.SplitHostPort(holder.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	return &transfer.MirrorServeSection{
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources:   []transfer.MirrorSourceSpec{ociSpec()},
		Keys:      []transfer.MirrorKeyGrant{grant(aiKey, "ai", "hub")},
		PeerKey:   peerSecret,
		Fills: []transfer.MirrorFill{{
			RunID: "run-oci", Source: "hub",
			Holder: transfer.MirrorEndpoint{ServerID: "holder-1", Host: host, Port: p},
			Paths:  paths,
		}},
	}
}

// TestFillOCITagAndBlobs: a holder service stores a tag (meta), its digest
// copy and a blob from the registry; a fill of those three paths on a
// second, offline service takes all three from the holder, the blob and the
// digest copy verified against their digests, and then serves them with
// the same Docker-Content-Digest.
func TestFillOCITagAndBlobs(t *testing.T) {
	reg := &ociRegistry{manifest: []byte(`{"schemaVersion":2,"manifests":[]}`), blob: []byte("layer bytes")}
	md, bd := "sha256:"+hexSum(reg.manifest), "sha256:"+hexSum(reg.blob)
	holder := newOCIHolder(t, reg)
	tagKey, digestKey, blobKey := oci.ManifestKey("library/ubuntu", "24.04"), oci.ManifestKey("library/ubuntu", md), oci.BlobKey("library/ubuntu", bd)
	e := newSvc(t, func(o *Options) { o.Adapters = []mirror.Adapter{oci.New()} })
	e.s.Apply(docOf(ociFillSection(t, holder.srv, tagKey, digestKey, blobKey)))
	r := waitReport(t, e.s, fillDone("run-oci"))
	if f := fillOf(r, "run-oci"); f.State != "done" || f.Done != 3 || f.Failed != 0 {
		t.Fatalf("fill result %+v", f)
	}
	tag, ok := e.s.st.Lookup("hub", tagKey)
	if !ok || tag.Kind != store.KindMeta || tag.SHA256 != hexSum(reg.manifest) || tag.Meta[mirror.MetaContentType] != "application/vnd.oci.image.index.v1+json" {
		t.Fatalf("tag entry %+v %v", tag, ok)
	}
	for k, want := range map[string]string{digestKey: hexSum(reg.manifest), blobKey: hexSum(reg.blob)} {
		ent, ok := e.s.st.Lookup("hub", k)
		if !ok || ent.Kind != store.KindArtifact || ent.Unverified || ent.SHA256 != want || ent.Origin != store.OriginPrefill {
			t.Fatalf("entry %s: %+v %v", k, ent, ok)
		}
	}
	if n := e.up.total(); n != 0 {
		t.Fatalf("the filling server asked the upstream %d times", n)
	}
	for path, digest := range map[string]string{"manifests/24.04": md, "manifests/" + md: md, "blobs/" + bd: bd} {
		a := e.get(t, "hub/v2/ubuntu/"+path, aiKey)
		if a.status != http.StatusOK || a.header.Get("Docker-Content-Digest") != digest {
			t.Fatalf("filled %s: %d %v", path, a.status, a.header)
		}
	}
}

// TestToolUsableAptGet: apt-get is usable when its configured path is an
// absolute regular file and the host is Debian-family.
func TestToolUsableAptGet(t *testing.T) {
	aptGet := filepath.Join(t.TempDir(), "apt-get")
	if err := os.WriteFile(aptGet, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		tool   string
		debian bool
		want   bool
	}{
		{"usable", aptGet, true, true},
		{"not a Debian-family host", aptGet, false, false},
		{"unset", "", true, false},
		{"relative", "apt-get", true, false},
		{"missing", filepath.Join(t.TempDir(), "apt-get"), true, false},
		{"a directory", t.TempDir(), true, false},
	} {
		e := newSvc(t, func(o *Options) {
			o.Adapters = []mirror.Adapter{pypi.New(), apt.New()}
			o.ToolAptGet = c.tool
			o.DebianFamily = func() bool { return c.debian }
		})
		if got, ok := e.s.Caps().Tools["apt-get"]; !ok || got != c.want {
			t.Errorf("%s: Tools = %v, want apt-get %v", c.name, e.s.Caps().Tools, c.want)
		}
	}
}

// recordsRunner fetches paths from the internal endpoint and reports the
// endpoint's records as its artifacts.
type recordsRunner struct{ paths []string }

func (f *recordsRunner) Run(_ context.Context, run transfer.MirrorPrefillRun, base string, fetched func() []mirror.FetchRecord, _ func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	res := transfer.MirrorPrefillResult{RunID: run.RunID, State: "done", Entries: []transfer.MirrorPrefillEntryResult{{Index: 0, State: "ok"}}}
	for _, p := range f.paths {
		resp, err := http.Get(base + p)
		if err != nil {
			return transfer.MirrorPrefillResult{RunID: run.RunID, State: "failed"}
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	for _, r := range fetched() {
		res.Artifacts = append(res.Artifacts, transfer.MirrorArtifacts{Source: r.Source, HolderServerID: r.Holder, Paths: []string{r.Key}})
	}
	return res
}

// TestPrefillRunnerGetsTheEndpointsRecords: the runner's fetched function
// is the run's internal endpoint's record.
func TestPrefillRunnerGetsTheEndpointsRecords(t *testing.T) {
	runner := &recordsRunner{paths: []string{"pypi/" + wheelPath("1.0"), "pypi/files/nope"}}
	e := newSvc(t, func(o *Options) { o.Prefill = runner })
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "pre-1", Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi"}}}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, func(m *transfer.MirrorReport) bool { return len(m.Prefill) == 1 && m.Prefill[0].State != "running" })
	want := []transfer.MirrorArtifacts{{Source: "pypi", Paths: []string{wheelPath("1.0")}}}
	if p := r.Prefill[0]; p.State != "done" || len(p.Artifacts) != 1 || p.Artifacts[0].Source != "pypi" || !slices.Equal(p.Artifacts[0].Paths, want[0].Paths) {
		t.Fatalf("prefill result %+v", p)
	}
}

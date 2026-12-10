// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// upstream is an https test server answering for any *.example.com host;
// pages are keyed by host + escaped path.
type upstream struct {
	srv *httptest.Server

	mu      sync.Mutex
	pages   map[string]upstreamPage
	hits    map[string]int
	accepts map[string]string
}

type upstreamPage struct {
	status int
	ctype  string
	body   []byte
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{pages: map[string]upstreamPage{}, hits: map[string]int{}, accepts: map[string]string{}}
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.Host + r.URL.EscapedPath()
		u.mu.Lock()
		u.hits[k]++
		u.accepts[k] = r.Header.Get("Accept")
		p, ok := u.pages[k]
		u.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if p.ctype != "" {
			w.Header().Set("Content-Type", p.ctype)
		}
		status := p.status
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(p.body)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) set(hostPath, ctype string, body []byte) {
	u.mu.Lock()
	u.pages[hostPath] = upstreamPage{ctype: ctype, body: body}
	u.mu.Unlock()
}

// fail makes hostPath answer status with an empty body.
func (u *upstream) fail(hostPath string, status int) {
	u.mu.Lock()
	u.pages[hostPath] = upstreamPage{status: status}
	u.mu.Unlock()
}

func (u *upstream) hitCount(hostPath string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[hostPath]
}

func (u *upstream) totalHits() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.hits {
		n += c
	}
	return n
}

func (u *upstream) accept(hostPath string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.accepts[hostPath]
}

// transport dials the test server for every host, trusting its certificate
// (valid for *.example.com).
func (u *upstream) transport() http.RoundTripper {
	tr := u.srv.Client().Transport.(*http.Transport).Clone()
	addr := u.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	return tr
}

type testEnv struct {
	up     *upstream
	online atomic.Bool
	// shift moves the store's clock, which stamps FetchedAt: a negative
	// shift while a page is fetched stores it already aged by that much
	// (the cache judges freshness by the real clock).
	shift  atomic.Int64
	h      http.Handler
	mirror *httptest.Server
	client *http.Client
}

func testSource() mirror.Source {
	return mirror.Source{
		Name: "pypi", Type: "pypi", BaseURLField: New().BaseURLField(),
		Config:        map[string]string{"index_url": "https://pypi.example.com/simple"},
		RedirectHosts: []string{"files.example.com"},
	}
}

// newTestEnv serves the adapter for testSource under two mounts, as the
// storage listener and the internal endpoint do.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvFor(t, testSource(), nil)
}

// newTestEnvFor is newTestEnv for src, with the upstream transport passed
// through tweak (nil: unchanged).
func newTestEnvFor(t *testing.T, src mirror.Source, tweak func(*http.Transport)) *testEnv {
	t.Helper()
	e := &testEnv{up: newUpstream(t)}
	e.online.Store(true)
	now := func() time.Time { return time.Now().Add(time.Duration(e.shift.Load())) }
	st, err := store.Open(t.TempDir(), store.Options{Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tr := e.up.transport()
	if tweak != nil {
		tweak(tr.(*http.Transport))
	}
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: e.online.Load, Transport: tr,
		Getenv: func(string) string { return "" }, Logger: slog.New(slog.DiscardHandler),
	})
	h := New().Handler(mirror.Env{Source: src, Cache: mirror.NewCache(st, f), Origin: store.OriginOnDemand})
	e.h = h
	mux := http.NewServeMux()
	mux.Handle("/v1/mirror/pypi/", http.StripPrefix("/v1/mirror/pypi", h))
	mux.Handle("/r/tok/pypi/", http.StripPrefix("/r/tok/pypi", h))
	e.mirror = httptest.NewServer(mux)
	t.Cleanup(e.mirror.Close)
	e.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return e
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

// clientAccept is what pip 22.2+ and uv send: the JSON form first.
const clientAccept = "application/vnd.pypi.simple.v1+json, application/vnd.pypi.simple.v1+html;q=0.1, text/html;q=0.01"

// get fetches rawURL as a current client does (clientAccept).
func (e *testEnv) get(t *testing.T, rawURL string) answer {
	t.Helper()
	return e.getAccept(t, rawURL, clientAccept)
}

// getAccept fetches rawURL with the given Accept ("" sends none).
func (e *testEnv) getAccept(t *testing.T, rawURL, accept string) answer {
	t.Helper()
	if strings.HasPrefix(rawURL, "/") {
		rawURL = e.mirror.URL + rawURL
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", rawURL, err)
	}
	return answer{resp.StatusCode, resp.Header, b}
}

// getAged fetches path while the store's clock runs age behind, so what it
// stores is that old.
func (e *testEnv) getAged(t *testing.T, path string, age time.Duration) answer {
	t.Helper()
	e.shift.Store(int64(-age))
	defer e.shift.Store(0)
	return e.get(t, path)
}

func errCode(t *testing.T, a answer) string {
	t.Helper()
	var v struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(a.body, &v); err != nil {
		t.Fatalf("error body %q: %v", a.body, err)
	}
	return v.Code
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// resolve resolves a link of a page served at pageURL (a mirror path).
func (e *testEnv) resolve(t *testing.T, pagePath, link string) string {
	t.Helper()
	base := mustURL(t, e.mirror.URL+pagePath)
	return base.ResolveReference(mustURL(t, link)).String()
}

const jsonType = "application/vnd.pypi.simple.v1+json"

// jsonPage is a PEP 691 project page listing one file.
func jsonPage(name, fileURL, sum, metaSum string) []byte {
	f := map[string]any{"filename": fileURL[strings.LastIndex(fileURL, "/")+1:], "url": fileURL, "hashes": map[string]string{}}
	if sum != "" {
		f["hashes"] = map[string]string{"sha256": sum}
	}
	if metaSum != "" {
		f["core-metadata"] = map[string]string{"sha256": metaSum}
	}
	b, _ := json.Marshal(map[string]any{"meta": map[string]string{"api-version": "1.1"}, "name": name, "files": []any{f}})
	return b
}

func firstFileURL(t *testing.T, page []byte) string {
	t.Helper()
	var doc struct {
		Files []struct {
			URL string `json:"url"`
		} `json:"files"`
	}
	if err := json.Unmarshal(page, &doc); err != nil || len(doc.Files) == 0 {
		t.Fatalf("page %s: %v", page, err)
	}
	return doc.Files[0].URL
}

func TestProjectNormalizeRedirect(t *testing.T) {
	e := newTestEnv(t)
	for _, c := range []struct{ path, loc, want string }{
		{"/v1/mirror/pypi/simple/Six_Py/", "../six-py/", "/v1/mirror/pypi/simple/six-py/"},
		{"/v1/mirror/pypi/simple/zope.interface/", "../zope-interface/", "/v1/mirror/pypi/simple/zope-interface/"},
		{"/v1/mirror/pypi/simple/six", "six/", "/v1/mirror/pypi/simple/six/"},
		{"/r/tok/pypi/simple/Foo__Bar", "foo-bar/", "/r/tok/pypi/simple/foo-bar/"},
		{"/v1/mirror/pypi/simple", "simple/", "/v1/mirror/pypi/simple/"},
	} {
		a := e.get(t, c.path)
		if a.status != http.StatusMovedPermanently || a.header.Get("Location") != c.loc {
			t.Errorf("%s: status %d, Location %q; want 301 %q", c.path, a.status, a.header.Get("Location"), c.loc)
			continue
		}
		if got := e.resolve(t, c.path, c.loc); got != e.mirror.URL+c.want {
			t.Errorf("%s: redirect resolves to %s, want %s", c.path, got, e.mirror.URL+c.want)
		}
	}
	if n := e.up.totalHits(); n != 0 {
		t.Fatalf("a redirect reached upstream %d times", n)
	}
}

func TestProjectPageFetchedWithAccept(t *testing.T) {
	e := newTestEnv(t)
	page := jsonPage("pkg", "https://files.example.com/p/pkg-1.0-py3-none-any.whl", strings.Repeat("a", 64), "")
	e.up.set("pypi.example.com/simple/pkg/", jsonType, page)
	a := e.get(t, "/v1/mirror/pypi/simple/pkg/")
	if a.status != 200 || a.header.Get("Content-Type") != jsonType {
		t.Fatalf("status %d, Content-Type %q", a.status, a.header.Get("Content-Type"))
	}
	if got := firstFileURL(t, a.body); got != "../../files/pkg/files.example.com/p/pkg-1.0-py3-none-any.whl" {
		t.Fatalf("file url = %q", got)
	}
	if got := e.up.accept("pypi.example.com/simple/pkg/"); got != "application/vnd.pypi.simple.v1+json, text/html;q=0.1" {
		t.Fatalf("Accept = %q", got)
	}
	e.get(t, "/v1/mirror/pypi/simple/pkg/")
	if n := e.up.hitCount("pypi.example.com/simple/pkg/"); n != 1 {
		t.Fatalf("upstream hits = %d, want 1 (fresh page served from the store)", n)
	}
}

func TestIndexRootStoredAsFetched(t *testing.T) {
	e := newTestEnv(t)
	root := []byte(`{"meta":{"api-version":"1.1"},"projects":[{"name":"pkg"}]}`)
	e.up.set("pypi.example.com/simple/", jsonType, root)
	a := e.get(t, "/v1/mirror/pypi/simple/")
	if a.status != 200 || string(a.body) != string(root) {
		t.Fatalf("status %d, body %s", a.status, a.body)
	}
	if got := e.up.accept("pypi.example.com/simple/"); got != "application/vnd.pypi.simple.v1+json, text/html;q=0.1" {
		t.Fatalf("Accept = %q", got)
	}
}

func TestUpstreamNotFoundIsNative404(t *testing.T) {
	e := newTestEnv(t)
	a := e.get(t, "/v1/mirror/pypi/simple/nope/")
	if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != "" || strings.Contains(string(a.body), "mirror.") {
		t.Fatalf("status %d, header %q, body %s", a.status, a.header.Get(mirror.HeaderMirror), a.body)
	}
	// A listed file the upstream no longer has is a native 404 too.
	data := []byte("wheel bytes")
	e.up.set("pypi.example.com/simple/gone/", jsonType, jsonPage("gone", "https://files.example.com/p/gone-1.0-py3-none-any.whl", sha(data), ""))
	a = e.get(t, "/v1/mirror/pypi/files/gone/files.example.com/p/gone-1.0-py3-none-any.whl")
	if a.status != http.StatusNotFound || strings.Contains(string(a.body), "mirror.") {
		t.Fatalf("file: status %d, body %s", a.status, a.body)
	}
}

func TestUnknownRoutesAre404(t *testing.T) {
	e := newTestEnv(t)
	for _, p := range []string{
		"/v1/mirror/pypi/", "/v1/mirror/pypi/other", "/v1/mirror/pypi/simple/a/b/",
		"/v1/mirror/pypi/simple/-bad-/", "/v1/mirror/pypi/files/pkg", "/v1/mirror/pypi/files/pkg/files.example.com",
		"/v1/mirror/pypi/files/Pkg/files.example.com/p/x.whl",
	} {
		if a := e.get(t, p); a.status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, a.status)
		}
	}
	// Paths a mux would clean first reach the handler directly.
	for _, p := range []string{"/files/pkg/files.example.com/p//x.whl", "/files/pkg/files.example.com/p/../x.whl", "/files/pkg/files.example.com/./x.whl"} {
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mirror"+p, http.NoBody))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://mirror/simple/", http.NoBody))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", rec.Code)
	}
	if n := e.up.totalHits(); n != 0 {
		t.Fatalf("an unknown route reached upstream %d times", n)
	}
}

func TestFileServedAndVerified(t *testing.T) {
	e := newTestEnv(t)
	data := []byte(strings.Repeat("wheel-bytes ", 10000))
	meta := []byte("Metadata-Version: 2.1\nName: pkg\n")
	const file = "files.example.com/packages/ab/cd/pkg-1.0-py3-none-any.whl"
	e.up.set("pypi.example.com/simple/pkg/", jsonType, jsonPage("pkg", "https://"+file, sha(data), sha(meta)))
	e.up.set(file, "application/octet-stream", data)
	e.up.set(file+".metadata", "application/octet-stream", meta)

	const pagePath = "/v1/mirror/pypi/simple/pkg/"
	page := e.get(t, pagePath)
	if page.status != 200 {
		t.Fatalf("page status %d", page.status)
	}
	fileURL := e.resolve(t, pagePath, firstFileURL(t, page.body))
	a := e.get(t, fileURL)
	if a.status != 200 || string(a.body) != string(data) {
		t.Fatalf("file: status %d, %d bytes", a.status, len(a.body))
	}
	if m := e.get(t, fileURL+".metadata"); m.status != 200 || string(m.body) != string(meta) {
		t.Fatalf("metadata: status %d, body %q", m.status, m.body)
	}
	// Stored: served again offline without upstream.
	e.online.Store(false)
	if a := e.get(t, fileURL); a.status != 200 || string(a.body) != string(data) {
		t.Fatalf("offline file: status %d", a.status)
	}
	if n := e.up.hitCount(file); n != 1 {
		t.Fatalf("upstream file hits = %d, want 1", n)
	}

	// Bytes that do not match the published hash are never served as
	// complete, and never stored.
	e.online.Store(true)
	const bad = "files.example.com/packages/ef/bad-1.0-py3-none-any.whl"
	e.up.set("pypi.example.com/simple/bad/", jsonType, jsonPage("bad", "https://"+bad, sha([]byte("the real bytes")), ""))
	e.up.set(bad, "application/octet-stream", []byte("tampered bytes"))
	for range 2 {
		resp, err := e.client.Get(e.mirror.URL + "/v1/mirror/pypi/files/bad/" + bad)
		if err != nil {
			t.Fatal(err)
		}
		body, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 200 && rerr == nil {
			t.Fatalf("tampered file served as complete: %q", body)
		}
		if resp.StatusCode != 200 && resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("tampered file: status %d", resp.StatusCode)
		}
	}
	if n := e.up.hitCount(bad); n != 2 {
		t.Fatalf("upstream hits for the tampered file = %d, want 2 (nothing stored)", n)
	}
}

func TestFileWithoutPublishedHash(t *testing.T) {
	e := newTestEnv(t)
	const file = "files.example.com/p/nohash-1.0-py3-none-any.whl"
	e.up.set("pypi.example.com/simple/nohash/", "text/html",
		[]byte(`<html><body><a href="https://`+file+`">nohash-1.0-py3-none-any.whl</a></body></html>`))
	e.up.set(file, "application/octet-stream", []byte("bytes"))
	for _, p := range []string{
		"/v1/mirror/pypi/files/nohash/" + file,
		"/v1/mirror/pypi/files/nohash/" + file + ".metadata",
	} {
		a := e.get(t, p)
		if a.status != http.StatusConflict || errCode(t, a) != "mirror.integrity_unknown" {
			t.Fatalf("%s: status %d, body %s", p, a.status, a.body)
		}
	}
	if n := e.up.hitCount(file); n != 0 {
		t.Fatalf("a file without a hash was fetched %d times", n)
	}
}

func TestFileHostNotAllowed(t *testing.T) {
	e := newTestEnv(t)
	a := e.get(t, "/v1/mirror/pypi/files/pkg/evil.example.com/p/pkg-1.0-py3-none-any.whl")
	if a.status != http.StatusBadGateway || errCode(t, a) != "mirror.host_not_allowed" {
		t.Fatalf("status %d, body %s", a.status, a.body)
	}
	if n := e.up.totalHits(); n != 0 {
		t.Fatalf("upstream contacted %d times", n)
	}
}

// A wildcard redirect host ("*.<domain>") admits file links on its
// subdomains, as the fetcher does: the link is rewritten and the file served.
// The bare domain and look-alike hosts stay refused.
func TestFileWildcardRedirectHost(t *testing.T) {
	src := testSource()
	src.RedirectHosts = []string{"*.cdn.example.com"}
	// The test certificate covers *.example.com only; verifying every host
	// against one name keeps TLS on while the host rule is under test.
	e := newTestEnvFor(t, src, func(tr *http.Transport) { tr.TLSClientConfig.ServerName = "files.example.com" })
	data := []byte("wheel bytes")
	const file = "eu.cdn.example.com/p/pkg-1.0-py3-none-any.whl"
	links := []string{
		"https://" + file,
		"https://cdn.example.com/p/bare-1.0-py3-none-any.whl",
		"https://evilcdn.example.com/p/look-1.0-py3-none-any.whl",
		"https://eu.cdn.example.com.evil.test/p/suffix-1.0-py3-none-any.whl",
		"https://evil.test/p/eu.cdn.example.com-1.0-py3-none-any.whl",
	}
	var body strings.Builder
	body.WriteString("<html><body>")
	for _, l := range links {
		body.WriteString(`<a href="` + l + `#sha256=` + sha(data) + `">x</a>`)
	}
	body.WriteString("</body></html>")
	e.up.set("pypi.example.com/simple/pkg/", "text/html", []byte(body.String()))
	e.up.set(file, "application/octet-stream", data)
	page := e.get(t, "/v1/mirror/pypi/simple/pkg/")
	if page.status != 200 || !strings.Contains(string(page.body), `href="../../files/pkg/`+file+`#sha256=`) {
		t.Fatalf("page: status %d, body %s", page.status, page.body)
	}
	for _, l := range links[1:] {
		if strings.Contains(string(page.body), strings.TrimPrefix(l, "https://")) {
			t.Errorf("link %s kept: %s", l, page.body)
		}
	}
	a := e.get(t, "/v1/mirror/pypi/files/pkg/"+file)
	if a.status != 200 || string(a.body) != string(data) {
		t.Fatalf("file on the subdomain: status %d, body %q", a.status, a.body)
	}
	for _, host := range []string{"cdn.example.com", "evilcdn.example.com", "eu.cdn.example.com.evil.test", "evil.test"} {
		a := e.get(t, "/v1/mirror/pypi/files/pkg/"+host+"/p/pkg-1.0-py3-none-any.whl")
		if a.status != http.StatusBadGateway || errCode(t, a) != "mirror.host_not_allowed" {
			t.Errorf("%s: status %d, body %s", host, a.status, a.body)
		}
	}
}

func TestMissOfflineHeader(t *testing.T) {
	e := newTestEnv(t)
	e.online.Store(false)
	for _, p := range []string{
		"/v1/mirror/pypi/simple/",
		"/v1/mirror/pypi/simple/pkg/",
		"/v1/mirror/pypi/files/pkg/files.example.com/p/pkg-1.0-py3-none-any.whl",
	} {
		a := e.get(t, p)
		if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
			t.Errorf("%s: status %d, %s %q", p, a.status, mirror.HeaderMirror, a.header.Get(mirror.HeaderMirror))
		}
	}
	// A stored page whose file is not stored: the file is a miss too.
	e.online.Store(true)
	const file = "files.example.com/p/pkg-1.0-py3-none-any.whl"
	e.up.set("pypi.example.com/simple/pkg/", jsonType, jsonPage("pkg", "https://"+file, sha([]byte("x")), ""))
	if a := e.get(t, "/v1/mirror/pypi/simple/pkg/"); a.status != 200 {
		t.Fatalf("page status %d", a.status)
	}
	e.online.Store(false)
	a := e.get(t, "/v1/mirror/pypi/files/pkg/"+file)
	if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("stored page, missing file: status %d, header %q", a.status, a.header.Get(mirror.HeaderMirror))
	}
}

func TestPagesWorkUnderAnyPrefix(t *testing.T) {
	e := newTestEnv(t)
	data := []byte("torch wheel bytes")
	const path = "/whl/cu128/torch-2.8.0%2Bcu128-cp312-cp312-manylinux_2_28_x86_64.whl"
	e.up.set("pypi.example.com/simple/torch/", "text/html; charset=utf-8",
		[]byte(`<html><body><a href="`+path+`#sha256=`+sha(data)+`" data-requires-python="&gt;=3.9">torch</a><br/></body></html>`))
	e.up.set("pypi.example.com"+path, "application/octet-stream", data)

	pages := map[string]answer{}
	for i, mount := range []string{"/v1/mirror/pypi", "/r/tok/pypi"} {
		pagePath := mount + "/simple/torch/"
		page := e.get(t, pagePath)
		if page.status != 200 {
			t.Fatalf("%s: status %d", pagePath, page.status)
		}
		pages[mount] = page
		const prefix = `<a href="`
		start := strings.Index(string(page.body), prefix)
		end := strings.Index(string(page.body), `" data-requires-python`)
		if start < 0 || end < 0 {
			t.Fatalf("no link in %s", page.body)
		}
		link := string(page.body[start+len(prefix) : end])
		fileURL := e.resolve(t, pagePath, link)
		if want := e.mirror.URL + mount + "/files/torch/pypi.example.com" + path + "#sha256=" + sha(data); fileURL != want {
			t.Fatalf("link resolves to %s, want %s", fileURL, want)
		}
		if i == 1 {
			e.online.Store(false) // the second mount is served from the store
		}
		if a := e.get(t, fileURL); a.status != 200 || string(a.body) != string(data) {
			t.Fatalf("%s: file status %d, body %q", mount, a.status, a.body)
		}
	}
	if string(pages["/v1/mirror/pypi"].body) != string(pages["/r/tok/pypi"].body) {
		t.Fatal("the two mounts served different pages")
	}
	if n := e.up.hitCount("pypi.example.com/simple/torch/"); n != 1 {
		t.Fatalf("upstream page hits = %d, want 1", n)
	}
	if n := e.up.hitCount("pypi.example.com" + path); n != 1 {
		t.Fatalf("upstream file hits = %d, want 1", n)
	}
}

func TestTypeDescriptor(t *testing.T) {
	a := New()
	if a.BaseURLField() != "index_url" {
		t.Fatalf("BaseURLField = %q", a.BaseURLField())
	}
	d := a.Type()
	if d.Type != "pypi" || d.AdapterVersion != 2 || d.Tool != "uv" || !d.Primary || d.Unverified {
		t.Fatalf("descriptor = %+v", d)
	}
	if len(d.ConfigFields) != 1 || d.ConfigFields[0].Name != "index_url" || d.ConfigFields[0].Kind != "url" || !d.ConfigFields[0].Required {
		t.Fatalf("config fields = %+v", d.ConfigFields)
	}
	if len(d.TargetFields) != 3 {
		t.Fatalf("target fields = %+v", d.TargetFields)
	}
	plat, py, ml := d.TargetFields[0], d.TargetFields[1], d.TargetFields[2]
	if plat.Name != "platform" || plat.Kind != "enum" || strings.Join(plat.Enum, ",") != "linux-x86_64,linux-aarch64" {
		t.Fatalf("platform = %+v", plat)
	}
	if py.Name != "python_version" || py.Kind != "pattern" || py.Pattern != `^3\.[0-9]{1,2}$` {
		t.Fatalf("python_version = %+v", py)
	}
	if ml.Name != "manylinux" || ml.Kind != "enum" || ml.Default != "2_28" || len(ml.Enum) != 24 || ml.Enum[0] != "2_17" || ml.Enum[23] != "2_40" {
		t.Fatalf("manylinux = %+v", ml)
	}
	want := map[string]struct{ url, redirect, group string }{
		"pypi":          {"https://pypi.org/simple", "files.pythonhosted.org", ""},
		"pytorch-cu126": {"https://download.pytorch.org/whl/cu126", "download.pytorch.org", "pytorch"},
		"pytorch-cu128": {"https://download.pytorch.org/whl/cu128", "download.pytorch.org", "pytorch"},
		"pytorch-cpu":   {"https://download.pytorch.org/whl/cpu", "download.pytorch.org", "pytorch"},
	}
	if len(d.Presets) != len(want) {
		t.Fatalf("presets = %+v", d.Presets)
	}
	for _, p := range d.Presets {
		w, ok := want[p.Name]
		if !ok || len(p.Config) != 1 || p.Config["index_url"] != w.url || len(p.RedirectHosts) != 1 || p.RedirectHosts[0] != w.redirect || p.VariantGroup != w.group {
			t.Errorf("preset %+v", p)
		}
		if _, err := url.Parse(p.Config["index_url"]); err != nil {
			t.Errorf("preset %s: %v", p.Name, err)
		}
	}
}

// TestMain discards the adapter's warnings (dropped links, refused hosts),
// which these tests provoke on purpose.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

func TestFileNotListedOnFreshPage(t *testing.T) {
	e := newTestEnv(t)
	const page = "pypi.example.com/simple/pkg/"
	e.up.set(page, jsonType, jsonPage("pkg", "https://files.example.com/p/pkg-1.0-py3-none-any.whl", sha([]byte("x")), ""))
	// No page stored yet: the first pass fetches it, and a just-fetched page
	// is not fetched a second time.
	a := e.get(t, "/v1/mirror/pypi/files/pkg/files.example.com/p/unlisted-1.0-py3-none-any.whl")
	if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != "" || strings.Contains(string(a.body), "mirror.") {
		t.Fatalf("status %d, header %q, body %s", a.status, a.header.Get(mirror.HeaderMirror), a.body)
	}
	if n := e.up.hitCount(page); n != 1 {
		t.Fatalf("page fetched %d times, want 1", n)
	}
	// A fresh stored page is not refetched either.
	e.get(t, "/v1/mirror/pypi/files/pkg/files.example.com/p/unlisted-1.0-py3-none-any.whl")
	if n := e.up.hitCount(page); n != 1 {
		t.Fatalf("page fetched %d times, want 1", n)
	}
}

func TestStalePageRefreshedOnceForUnlistedFile(t *testing.T) {
	e := newTestEnv(t)
	const page = "pypi.example.com/simple/pkg/"
	const old = "files.example.com/p/pkg-1.0-py3-none-any.whl"
	const added = "files.example.com/p/pkg-1.1-py3-none-any.whl"
	data := []byte("pkg 1.1 wheel")
	e.up.set(page, jsonType, jsonPage("pkg", "https://"+old, sha([]byte("1.0")), ""))
	if a := e.getAged(t, "/v1/mirror/pypi/simple/pkg/", 11*time.Minute); a.status != 200 {
		t.Fatalf("page status %d", a.status)
	}
	e.up.set(page, jsonType, jsonPage("pkg", "https://"+added, sha(data), ""))
	e.up.set(added, "application/octet-stream", data)
	a := e.get(t, "/v1/mirror/pypi/files/pkg/"+added)
	if a.status != 200 || string(a.body) != string(data) {
		t.Fatalf("status %d, body %q", a.status, a.body)
	}
	if n := e.up.hitCount(page); n != 2 {
		t.Fatalf("page fetched %d times, want 2 (one refresh)", n)
	}
}

func TestStalePageListingTheFileIsNotRefreshed(t *testing.T) {
	e := newTestEnv(t)
	const page = "pypi.example.com/simple/pkg/"
	const file = "files.example.com/p/pkg-1.0-py3-none-any.whl"
	data := []byte("pkg wheel")
	e.up.set(page, jsonType, jsonPage("pkg", "https://"+file, sha(data), ""))
	e.up.set(file, "application/octet-stream", data)
	e.getAged(t, "/v1/mirror/pypi/simple/pkg/", time.Hour)
	if a := e.get(t, "/v1/mirror/pypi/files/pkg/"+file); a.status != 200 || string(a.body) != string(data) {
		t.Fatalf("status %d, body %q", a.status, a.body)
	}
	if n := e.up.hitCount(page); n != 1 {
		t.Fatalf("page fetched %d times, want 1 (a stale page that lists the file serves)", n)
	}
}

func TestStalePageUnlistedFileRefreshFails(t *testing.T) {
	const page = "pypi.example.com/simple/pkg/"
	const unlisted = "/v1/mirror/pypi/files/pkg/files.example.com/p/pkg-2.0-py3-none-any.whl"
	setup := func(t *testing.T) *testEnv {
		e := newTestEnv(t)
		e.up.set(page, jsonType, jsonPage("pkg", "https://files.example.com/p/pkg-1.0-py3-none-any.whl", sha([]byte("1.0")), ""))
		if a := e.getAged(t, "/v1/mirror/pypi/simple/pkg/", 11*time.Minute); a.status != 200 {
			t.Fatalf("page status %d", a.status)
		}
		return e
	}
	t.Run("offline", func(t *testing.T) {
		e := setup(t)
		e.online.Store(false)
		a := e.get(t, unlisted)
		if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
			t.Fatalf("status %d, header %q", a.status, a.header.Get(mirror.HeaderMirror))
		}
	})
	t.Run("upstream failing", func(t *testing.T) {
		e := setup(t)
		e.up.fail(page, http.StatusServiceUnavailable)
		a := e.get(t, unlisted)
		if a.status != http.StatusBadGateway || errCode(t, a) != "mirror.upstream_failed" {
			t.Fatalf("status %d, body %s", a.status, a.body)
		}
	})
	t.Run("project gone upstream", func(t *testing.T) {
		e := setup(t)
		e.up.fail(page, http.StatusNotFound)
		a := e.get(t, unlisted)
		if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != "" {
			t.Fatalf("status %d, header %q", a.status, a.header.Get(mirror.HeaderMirror))
		}
	})
	t.Run("listed without hash, offline", func(t *testing.T) {
		e := newTestEnv(t)
		e.up.set(page, "text/html", []byte(`<a href="https://files.example.com/p/pkg-2.0-py3-none-any.whl">pkg</a>`))
		e.getAged(t, "/v1/mirror/pypi/simple/pkg/", 11*time.Minute)
		e.online.Store(false)
		a := e.get(t, unlisted)
		if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
			t.Fatalf("status %d, header %q", a.status, a.header.Get(mirror.HeaderMirror))
		}
	})
}

func TestMetadataThroughHTMLPage(t *testing.T) {
	e := newTestEnv(t)
	const core = "files.example.com/p/pkg-1.0-py3-none-any.whl"
	const legacy = "files.example.com/p/pkg-0.9-py3-none-any.whl"
	coreMeta, legacyMeta := []byte("Metadata-Version: 2.1\nName: pkg\nVersion: 1.0\n"), []byte("Metadata-Version: 2.1\nName: pkg\nVersion: 0.9\n")
	e.up.set("pypi.example.com/simple/pkg/", "text/html", []byte(`<html><body>
<a href="https://`+core+`#sha256=`+sha([]byte("w1"))+`" data-core-metadata="sha256=`+sha(coreMeta)+`">1.0</a>
<a href="https://`+legacy+`#sha256=`+sha([]byte("w0"))+`" data-dist-info-metadata="sha256=`+sha(legacyMeta)+`">0.9</a>
</body></html>`))
	e.up.set(core+".metadata", "text/plain", coreMeta)
	e.up.set(legacy+".metadata", "text/plain", legacyMeta)
	for file, want := range map[string][]byte{core: coreMeta, legacy: legacyMeta} {
		a := e.get(t, "/v1/mirror/pypi/files/pkg/"+file+".metadata")
		if a.status != 200 || string(a.body) != string(want) {
			t.Errorf("%s.metadata: status %d, body %q", file, a.status, a.body)
		}
	}
}

func TestMetadataTTLs(t *testing.T) {
	const page, root = "pypi.example.com/simple/pkg/", "pypi.example.com/simple/"
	for _, c := range []struct {
		path, upstream string
		age            time.Duration
		refetched      bool
	}{
		{"/v1/mirror/pypi/simple/pkg/", page, 9 * time.Minute, false},
		{"/v1/mirror/pypi/simple/pkg/", page, 11 * time.Minute, true},
		{"/v1/mirror/pypi/simple/", root, 59 * time.Minute, false},
		{"/v1/mirror/pypi/simple/", root, 61 * time.Minute, true},
	} {
		e := newTestEnv(t)
		e.up.set(page, jsonType, jsonPage("pkg", "https://files.example.com/p/pkg-1.0-py3-none-any.whl", sha([]byte("x")), ""))
		e.up.set(root, jsonType, []byte(`{"meta":{"api-version":"1.1"},"projects":[{"name":"pkg"}]}`))
		if a := e.getAged(t, c.path, c.age); a.status != 200 {
			t.Fatalf("%s: status %d", c.path, a.status)
		}
		if a := e.get(t, c.path); a.status != 200 {
			t.Fatalf("%s: status %d", c.path, a.status)
		}
		want := 1
		if c.refetched {
			want = 2
		}
		if n := e.up.hitCount(c.upstream); n != want {
			t.Errorf("%s stored %v ago: %d upstream fetches, want %d", c.path, c.age, n, want)
		}
	}
}

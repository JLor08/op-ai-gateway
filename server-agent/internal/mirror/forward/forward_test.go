// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "mk_test_read_key_0123456789"

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

// fakeClock is a settable clock for the backoff.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// storage is a fake storage listener: it records each request and answers
// with handle.
type storage struct {
	srv    *httptest.Server
	hits   atomic.Int64
	mu     sync.Mutex
	last   *http.Request
	handle func(w http.ResponseWriter, r *http.Request)
}

func newStorage(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *storage {
	t.Helper()
	s := &storage{handle: handle}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func newTLSStorage(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *storage {
	t.Helper()
	s := &storage{handle: handle}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *storage) serve(w http.ResponseWriter, r *http.Request) {
	s.hits.Add(1)
	s.mu.Lock()
	s.last = r.Clone(r.Context())
	s.mu.Unlock()
	s.handle(w, r)
}

func (s *storage) lastRequest() *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// endpoint is the storage's MirrorEndpoint.
func (s *storage) endpoint(t *testing.T, id string) transfer.MirrorEndpoint {
	t.Helper()
	u, err := url.Parse(s.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(u.Host)
	p, _ := strconv.Atoi(port)
	return transfer.MirrorEndpoint{ServerID: id, Host: host, Port: p, TLS: u.Scheme == "https"}
}

func ok(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, body)
	}
}

func status(code int) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "failed", code) }
}

func missOffline(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(headerMirror, missOfflineValue)
		http.Error(w, body, http.StatusNotFound)
	}
}

// newTestForwarder serves a forwarder routing source "pypi" over eps.
func newTestForwarder(t *testing.T, clock *fakeClock, tlsFor func(string) *tls.Config, eps ...transfer.MirrorEndpoint) (*forwarder, *httptest.Server) {
	t.Helper()
	now := time.Now
	if clock != nil {
		now = clock.Now
	}
	f := newForwarder(tlsFor, now)
	f.configure(testKey, []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true, Endpoints: eps}})
	srv := httptest.NewServer(f)
	t.Cleanup(func() {
		srv.Close()
		f.close()
	})
	return f, srv
}

func get(t *testing.T, method, u string, hdr http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func errorCode(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("error body %q: %v", body, err)
	}
	return e.Code
}

func assertNoKey(t *testing.T, h http.Header) {
	t.Helper()
	for k, vs := range h {
		for _, v := range vs {
			if strings.Contains(v, testKey) {
				t.Errorf("response header %s carries the read key", k)
			}
		}
	}
}

func TestHeaderConstantsMatchTheStorage(t *testing.T) {
	if headerMirror != mirror.HeaderMirror || missOfflineValue != mirror.MissOffline {
		t.Fatalf("forward's X-OP-Mirror names (%q, %q) differ from internal/mirror's (%q, %q)",
			headerMirror, missOfflineValue, mirror.HeaderMirror, mirror.MissOffline)
	}
}

func TestForwarderRoutesWithKey(t *testing.T) {
	st := newTLSStorage(t, func(w http.ResponseWriter, r *http.Request) {
		// A misbehaving storage echoes what it received.
		w.Header().Set("X-Echo-Auth", r.Header.Get("Authorization"))
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "index")
	})
	pool := x509.NewCertPool()
	pool.AddCert(st.srv.Certificate())
	var names []string
	var mu sync.Mutex
	tlsFor := func(serverName string) *tls.Config {
		mu.Lock()
		names = append(names, serverName)
		mu.Unlock()
		return &tls.Config{RootCAs: pool, ServerName: serverName, MinVersion: tls.VersionTLS12}
	}
	ep := st.endpoint(t, "s1")
	ep.ServerName = "example.com" // in httptest's certificate
	_, fwd := newTestForwarder(t, nil, tlsFor, ep)

	hdr := http.Header{
		"Authorization":   {"Bearer client-secret"},
		"Accept":          {"text/html"},
		"Range":           {"bytes=0-3"},
		"If-Range":        {`"abc"`},
		"If-None-Match":   {`"x"`},
		"User-Agent":      {"pip/25.0"},
		"Cookie":          {"session=1"},
		"X-Forwarded-For": {"10.0.0.1"},
	}
	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/torch/?format=json&x=a%2Fb", hdr)
	if resp.StatusCode != http.StatusOK || body != "index" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	r := st.lastRequest()
	if got, want := r.URL.RequestURI(), "/v1/mirror/pypi/simple/torch/?format=json&x=a%2Fb"; got != want {
		t.Errorf("upstream request URI = %q, want %q", got, want)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+testKey {
		t.Errorf("upstream Authorization = %q, want the read key", got)
	}
	for k, want := range map[string]string{"Accept": "text/html", "Range": "bytes=0-3", "If-Range": `"abc"`, "If-None-Match": `"x"`, "User-Agent": "pip/25.0"} {
		if got := r.Header.Get(k); got != want {
			t.Errorf("upstream %s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"Cookie", "X-Forwarded-For"} {
		if got := r.Header.Get(k); got != "" {
			t.Errorf("upstream got %s = %q, want it dropped", k, got)
		}
	}
	assertNoKey(t, resp.Header)
	if resp.Header.Get("ETag") != `"abc"` || resp.Header.Get("Content-Type") != "text/html" {
		t.Errorf("end-to-end headers not passed: %v", resp.Header)
	}
	if resp.Header.Get("Connection") != "" {
		t.Errorf("hop-by-hop Connection passed: %v", resp.Header)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(names) == 0 || names[0] != "example.com" {
		t.Errorf("TLS configs asked for %q, want example.com", names)
	}
}

func TestForwarderHostIsTheTLSNameWithoutAServerName(t *testing.T) {
	st := newTLSStorage(t, ok("x"))
	pool := x509.NewCertPool()
	pool.AddCert(st.srv.Certificate())
	tlsFor := func(serverName string) *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: serverName, MinVersion: tls.VersionTLS12}
	}
	_, fwd := newTestForwarder(t, nil, tlsFor, st.endpoint(t, "s1")) // 127.0.0.1 is in the certificate
	if resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); resp.StatusCode != http.StatusOK || body != "x" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
}

func TestForwarderFailoverOn5xxAndOffline(t *testing.T) {
	a := newStorage(t, status(http.StatusBadGateway))
	b := newStorage(t, missOffline("not here"))
	c := newStorage(t, ok("from c"))
	f, fwd := newTestForwarder(t, newFakeClock(), nil, a.endpoint(t, "a"), b.endpoint(t, "b"), c.endpoint(t, "c"))

	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/x/", nil)
	if resp.StatusCode != http.StatusOK || body != "from c" {
		t.Fatalf("status %d body %q, want c's answer", resp.StatusCode, body)
	}
	if resp.Header.Get(headerMirror) != "" {
		t.Errorf("a miss-offline header leaked from b: %v", resp.Header)
	}
	if a.hits.Load() != 1 || b.hits.Load() != 1 || c.hits.Load() != 1 {
		t.Fatalf("hits a=%d b=%d c=%d, want 1 each", a.hits.Load(), b.hits.Load(), c.hits.Load())
	}
	// a's 5xx backs it off; b's miss is about one file, not b's health.
	st := f.sourceStatus()
	if len(st) != 1 || st[0].State != stateDegraded || st[0].ActiveServerID != "b" {
		t.Fatalf("source status = %+v, want degraded via b", st)
	}
}

func TestForwarderFailoverOnConnectionError(t *testing.T) {
	dead := newStorage(t, ok("never"))
	deadEP := dead.endpoint(t, "dead")
	dead.srv.Close()
	b := newStorage(t, ok("from b"))
	_, fwd := newTestForwarder(t, newFakeClock(), nil, deadEP, b.endpoint(t, "b"))
	if resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); resp.StatusCode != http.StatusOK || body != "from b" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
}

func TestForwarderAllMissOffline(t *testing.T) {
	a := newStorage(t, missOffline("a misses"))
	b := newStorage(t, missOffline("b misses"))
	f, fwd := newTestForwarder(t, newFakeClock(), nil, a.endpoint(t, "a"), b.endpoint(t, "b"))
	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/files/x/y.whl", nil)
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get(headerMirror) != missOfflineValue {
		t.Fatalf("status %d header %q, want 404 miss-offline", resp.StatusCode, resp.Header.Get(headerMirror))
	}
	if !strings.Contains(body, "b misses") {
		t.Errorf("body %q, want the last answer's", body)
	}
	if st := f.sourceStatus(); st[0].State != stateOK || st[0].ActiveServerID != "a" {
		t.Errorf("misses changed the source status: %+v", st)
	}
}

func TestForwarderAllDown(t *testing.T) {
	dead := newStorage(t, ok("never"))
	deadEP := dead.endpoint(t, "dead")
	dead.srv.Close()
	dead2 := newStorage(t, ok("never"))
	dead2EP := dead2.endpoint(t, "dead2")
	dead2.srv.Close()

	// No endpoint answers at all: 502.
	f, fwd := newTestForwarder(t, newFakeClock(), nil, deadEP, dead2EP)
	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil)
	if resp.StatusCode != http.StatusBadGateway || errorCode(t, body) != codeUpstreamFailed {
		t.Fatalf("status %d body %q, want 502 %s", resp.StatusCode, body, codeUpstreamFailed)
	}
	if st := f.sourceStatus(); st[0].State != stateDown || st[0].ActiveServerID != "" {
		t.Errorf("source status = %+v, want down", st)
	}

	// The last real answer beats a synthesized 502, whatever order.
	a := newStorage(t, status(http.StatusServiceUnavailable))
	_, fwd2 := newTestForwarder(t, newFakeClock(), nil, a.endpoint(t, "a"), deadEP)
	if resp, _ := get(t, http.MethodGet, fwd2.URL+"/pypi/simple/", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want a's 503", resp.StatusCode)
	}
	b := newStorage(t, missOffline("b misses"))
	_, fwd3 := newTestForwarder(t, newFakeClock(), nil, b.endpoint(t, "b"), deadEP)
	if resp, _ := get(t, http.MethodGet, fwd3.URL+"/pypi/simple/", nil); resp.StatusCode != http.StatusNotFound || resp.Header.Get(headerMirror) != missOfflineValue {
		t.Errorf("status %d, want b's miss-offline", resp.StatusCode)
	}
}

func TestForwarderBackoff30s(t *testing.T) {
	clock := newFakeClock()
	var failing atomic.Bool
	failing.Store(true)
	a := newStorage(t, func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			status(http.StatusInternalServerError)(w, r)
			return
		}
		ok("from a")(w, r)
	})
	b := newStorage(t, ok("from b"))
	f, fwd := newTestForwarder(t, clock, nil, a.endpoint(t, "a"), b.endpoint(t, "b"))

	if _, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); body != "from b" {
		t.Fatalf("first request body %q", body)
	}
	failing.Store(false)
	clock.Advance(29 * time.Second)
	if _, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); body != "from b" {
		t.Fatalf("within the backoff body %q, want b's", body)
	}
	if a.hits.Load() != 1 {
		t.Fatalf("a was asked %d times within its backoff, want 1", a.hits.Load())
	}
	if st := f.sourceStatus(); st[0].State != stateDegraded || st[0].ActiveServerID != "b" {
		t.Fatalf("within the backoff status = %+v", st)
	}
	clock.Advance(time.Second)
	if _, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); body != "from a" {
		t.Fatalf("after 30 s body %q, want a's again", body)
	}
	if st := f.sourceStatus(); st[0].State != stateOK || st[0].ActiveServerID != "a" {
		t.Fatalf("after recovery status = %+v", st)
	}
}

func TestForwarderBackedOffEndpointsAreTheLastResort(t *testing.T) {
	clock := newFakeClock()
	var failing atomic.Bool
	failing.Store(true)
	a := newStorage(t, func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			status(http.StatusInternalServerError)(w, r)
			return
		}
		ok("from a")(w, r)
	})
	f, fwd := newTestForwarder(t, clock, nil, a.endpoint(t, "a"))
	get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil)
	if st := f.sourceStatus(); st[0].State != stateDown {
		t.Fatalf("status = %+v, want down", st)
	}
	failing.Store(false)
	// Every endpoint is backed off: they are still tried, so a single
	// server's blip is not a 30 s outage.
	if _, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); body != "from a" {
		t.Fatalf("body %q, want a's", body)
	}
	if st := f.sourceStatus(); st[0].State != stateOK {
		t.Fatalf("status = %+v, want ok after a success", st)
	}
}

func TestForwarderNoFailoverAfterBytes(t *testing.T) {
	a := newStorage(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	b := newStorage(t, ok("from b"))
	f, fwd := newTestForwarder(t, newFakeClock(), nil, a.endpoint(t, "a"), b.endpoint(t, "b"))

	resp, err := http.Get(fwd.URL + "/pypi/files/x/y.whl")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || readErr == nil {
		t.Fatalf("status %d read err %v (%q), want a broken 200", resp.StatusCode, readErr, got)
	}
	if strings.Contains(string(got), "from b") || b.hits.Load() != 0 {
		t.Fatalf("failed over after bytes were sent (b hits %d, body %q)", b.hits.Load(), got)
	}
	// The storage side broke: a is backed off. The forwarder handler may
	// still be unwinding; closing the test server waits for it.
	fwd.Close()
	if st := f.sourceStatus(); st[0].State != stateDegraded || st[0].ActiveServerID != "b" {
		t.Fatalf("source status after a broken body = %+v, want degraded via b", st)
	}
}

func TestForwarderMethods(t *testing.T) {
	st := newStorage(t, ok("body"))
	_, fwd := newTestForwarder(t, newFakeClock(), nil, st.endpoint(t, "s1"))
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		resp, _ := get(t, m, fwd.URL+"/pypi/simple/", nil)
		if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: status %d Allow %q, want 405 GET, HEAD", m, resp.StatusCode, resp.Header.Get("Allow"))
		}
	}
	if st.hits.Load() != 0 {
		t.Fatalf("a refused method reached the storage (%d hits)", st.hits.Load())
	}
	resp, body := get(t, http.MethodHead, fwd.URL+"/pypi/simple/", nil)
	if resp.StatusCode != http.StatusOK || body != "" || st.lastRequest().Method != http.MethodHead {
		t.Errorf("HEAD: status %d body %q upstream method %s", resp.StatusCode, body, st.lastRequest().Method)
	}
	if resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil); resp.StatusCode != http.StatusOK || body != "body" {
		t.Errorf("GET: status %d body %q", resp.StatusCode, body)
	}
}

func TestForwarderUnknownSource404(t *testing.T) {
	st := newStorage(t, ok("body"))
	f, fwd := newTestForwarder(t, newFakeClock(), nil, st.endpoint(t, "s1"))
	for _, p := range []string{"/other/simple/", "/", "/pypi", "/v1/mirror/pypi/simple/", "/pypi/../other/simple/", "/pypi/simple/%2e%2e/x", "/pypi/./simple/", "/pypi//simple/", "/pypi/simple//x"} {
		resp, body := get(t, http.MethodGet, fwd.URL+p, nil)
		if resp.StatusCode != http.StatusNotFound || errorCode(t, body) != codeSourceUnknown {
			t.Errorf("%s: status %d body %q, want 404 %s", p, resp.StatusCode, body, codeSourceUnknown)
		}
	}
	if st.hits.Load() != 0 {
		t.Fatalf("an unrouted path reached the storage (%d hits)", st.hits.Load())
	}
	// Invalid names are never routed.
	f.configure(testKey, []transfer.MirrorRouteSource{
		{Name: "files", Endpoints: []transfer.MirrorEndpoint{st.endpoint(t, "s1")}},
		{Name: "Bad", Endpoints: []transfer.MirrorEndpoint{st.endpoint(t, "s1")}},
	})
	for _, p := range []string{"/files/x", "/Bad/x"} {
		if resp, _ := get(t, http.MethodGet, fwd.URL+p, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
	if len(f.sourceStatus()) != 0 || st.hits.Load() != 0 {
		t.Fatalf("invalid names routed: %+v", f.sourceStatus())
	}
}

func TestForwarderNoKeyNoAuthorization(t *testing.T) {
	st := newStorage(t, ok("x"))
	f, fwd := newTestForwarder(t, newFakeClock(), nil, st.endpoint(t, "s1"))
	f.configure("", []transfer.MirrorRouteSource{{Name: "pypi", Endpoints: []transfer.MirrorEndpoint{st.endpoint(t, "s1")}}})
	get(t, http.MethodGet, fwd.URL+"/pypi/simple/", http.Header{"Authorization": {"Bearer client"}})
	if got := st.lastRequest().Header.Get("Authorization"); got != "" {
		t.Fatalf("upstream Authorization = %q, want none without a key", got)
	}
}

func TestForwarderNoEndpointsIsDown(t *testing.T) {
	f, fwd := newTestForwarder(t, newFakeClock(), nil)
	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/simple/", nil)
	if resp.StatusCode != http.StatusBadGateway || errorCode(t, body) != codeUpstreamFailed {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	if st := f.sourceStatus(); len(st) != 1 || st[0].State != stateDown {
		t.Fatalf("status = %+v, want down", st)
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestForwarderNeverLogsTheKey(t *testing.T) {
	var buf syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a := newStorage(t, status(http.StatusInternalServerError))
	dead := newStorage(t, ok("never"))
	deadEP := dead.endpoint(t, "dead")
	dead.srv.Close()
	untrusted := newTLSStorage(t, ok("never")) // its certificate is not trusted
	b := newStorage(t, missOffline("miss"))
	_, fwd := newTestForwarder(t, newFakeClock(), nil, a.endpoint(t, "a"), deadEP, untrusted.endpoint(t, "tls"), b.endpoint(t, "b"))
	get(t, http.MethodGet, fwd.URL+"/pypi/simple/?k="+testKey, nil)
	for _, want := range []string{"status 500", "connection error", "tls certificate verification failed"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, buf.String())
		}
	}
	if strings.Contains(buf.String(), testKey) {
		t.Fatalf("the read key was logged:\n%s", buf.String())
	}
}

func TestForwarderMissWinsOverALater5xx(t *testing.T) {
	a := newStorage(t, missOffline("a misses"))
	b := newStorage(t, status(http.StatusServiceUnavailable))
	_, fwd := newTestForwarder(t, newFakeClock(), nil, a.endpoint(t, "a"), b.endpoint(t, "b"))
	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/files/x/y.whl", nil)
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get(headerMirror) != missOfflineValue || !strings.Contains(body, "a misses") {
		t.Fatalf("status %d header %q body %q, want a's miss-offline", resp.StatusCode, resp.Header.Get(headerMirror), body)
	}
}

func TestForwarderPartialContent(t *testing.T) {
	content := strings.Repeat("0123456789", 10)
	st := newStorage(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "f.whl", time.Time{}, strings.NewReader(content))
	})
	_, fwd := newTestForwarder(t, newFakeClock(), nil, st.endpoint(t, "s1"))
	resp, body := get(t, http.MethodGet, fwd.URL+"/pypi/files/x/f.whl", http.Header{"Range": {"bytes=10-19"}, "If-Range": {`"v1"`}})
	if resp.StatusCode != http.StatusPartialContent || body != content[10:20] {
		t.Fatalf("status %d body %q, want 206 with bytes 10-19", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 10-19/100" {
		t.Fatalf("Content-Range = %q", got)
	}
}

func TestForwarderClientDisconnectDoesNotBackOff(t *testing.T) {
	entered := make(chan struct{}, 1)
	st := newStorage(t, func(_ http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-r.Context().Done() // never answers; the client gives up
	})
	f, fwd := newTestForwarder(t, newFakeClock(), nil, st.endpoint(t, "s1"))
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fwd.URL+"/pypi/simple/", nil)
	errc := make(chan error, 1)
	go func() {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		errc <- err
	}()
	<-entered
	cancel()
	<-errc
	fwd.Close() // waits for the forwarder handler
	if s := f.sourceStatus(); s[0].State != stateOK {
		t.Fatalf("a client disconnect backed the endpoint off: %+v", s)
	}
}

func TestForwarderRewritesMirrorLocations(t *testing.T) {
	var loc atomic.Value
	st := newStorage(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", loc.Load().(string))
		w.WriteHeader(http.StatusMovedPermanently)
	})
	ep := st.endpoint(t, "s1")
	_, fwd := newTestForwarder(t, newFakeClock(), nil, ep)
	self := "http://" + net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))
	for in, want := range map[string]string{
		"/v1/mirror/pypi/simple/torch/?x=1": "/pypi/simple/torch/?x=1",
		self + "/v1/mirror/pypi/a%2Fb#frag": "/pypi/a%2Fb#frag",
		"https://example.org/v1/mirror/x":   "https://example.org/v1/mirror/x",
		"/other/path":                       "/other/path",
		"https://" + ep.Host + ":1/v1/m":    "https://" + ep.Host + ":1/v1/m",
	} {
		loc.Store(in)
		resp, _ := get(t, http.MethodGet, fwd.URL+"/pypi/simple/torch", nil)
		if got := resp.Header.Get("Location"); got != want {
			t.Errorf("Location %q became %q, want %q", in, got, want)
		}
	}
}

func TestUpstreamRequestRefusesABadEscape(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/pypi/simple/", nil)
	if _, err := upstreamRequest(r, testKey, "pypi", "%zz"); err == nil {
		t.Fatal("a bad escape built an upstream request")
	}
}

// TestForwarderRefusesANameHost pins the DNS-rebinding guard: a request
// whose Host is a name other than localhost or a container runtime's host
// name is refused before routing; an IP literal or those names are served.
func TestForwarderRefusesANameHost(t *testing.T) {
	st := newTLSStorage(t, ok("x"))
	pool := x509.NewCertPool()
	pool.AddCert(st.srv.Certificate())
	tlsFor := func(serverName string) *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: "example.com", MinVersion: tls.VersionTLS12}
	}
	_, fwd := newTestForwarder(t, nil, tlsFor, st.endpoint(t, "s1"))
	for host, want := range map[string]int{
		"rebind.example.test:7480":       http.StatusMisdirectedRequest,
		"rebind.example.test":            http.StatusMisdirectedRequest,
		"localhost:7480":                 http.StatusOK,
		"LOCALHOST":                      http.StatusOK,
		"127.0.0.1:7480":                 http.StatusOK,
		"172.17.0.1:7480":                http.StatusOK,
		"[::1]:7480":                     http.StatusOK,
		"host.docker.internal:7480":      http.StatusOK,
		"host.containers.internal:7480":  http.StatusOK,
		"host.docker.internal.evil.test": http.StatusMisdirectedRequest,
	} {
		req, err := http.NewRequest(http.MethodGet, fwd.URL+"/pypi/simple/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %q: status %d, want %d", host, resp.StatusCode, want)
		}
		if want != http.StatusOK && errorCode(t, string(b)) != "mirror.bad_request" {
			t.Errorf("Host %q: body %q", host, b)
		}
	}
}

func TestForwarderSetsBase(t *testing.T) {
	st := newTLSStorage(t, ok("x"))
	pool := x509.NewCertPool()
	pool.AddCert(st.srv.Certificate())
	tlsFor := func(serverName string) *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: serverName, MinVersion: tls.VersionTLS12}
	}
	f, fwd := newTestForwarder(t, nil, tlsFor, st.endpoint(t, "s1"))
	f.configure(testKey, []transfer.MirrorRouteSource{{Name: "hf", Type: "huggingface", Primary: true, Endpoints: []transfer.MirrorEndpoint{st.endpoint(t, "s1")}}})
	req, err := http.NewRequest(http.MethodGet, fwd.URL+"/hf/api/models/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "127.0.0.1:7480"
	req.Header.Set("X-OP-Mirror-Base", "http://evil/hf/")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := st.lastRequest().Header.Values("X-OP-Mirror-Base"); len(got) != 1 || got[0] != "http://127.0.0.1:7480/hf/" {
		t.Fatalf("upstream X-OP-Mirror-Base = %q, want the forwarder base", got)
	}
}

func TestBaseHeaderConstantMatchesTheStorage(t *testing.T) {
	if headerMirrorBase != mirror.HeaderBase {
		t.Fatalf("forward's %q differs from internal/mirror's %q", headerMirrorBase, mirror.HeaderBase)
	}
}

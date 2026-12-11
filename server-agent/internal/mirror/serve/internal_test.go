// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func endpointOf(t *testing.T, srv *httptest.Server, id string, tlsOn bool) transfer.MirrorEndpoint {
	t.Helper()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	return transfer.MirrorEndpoint{ServerID: id, Host: host, Port: p, TLS: tlsOn, ServerName: "example.com"}
}

func TestInternalEndpointTokenAndRouting(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	record := func(id string, r *http.Request) {
		mu.Lock()
		seen[id] = append(seen[id], r.Header.Get("Authorization")+"|"+r.Header.Get(mirror.HeaderOrigin)+"|"+r.URL.RequestURI())
		mu.Unlock()
	}
	// peer-a fails (5xx), peer-b answers misses offline, peer-c serves.
	peerA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("peer-a", r)
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer peerA.Close()
	peerB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("peer-b", r)
		w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
		http.NotFound(w, r)
	}))
	defer peerB.Close()
	peerC := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("peer-c", r)
		if r.URL.Path == "/v1/mirror/remote/simple/" {
			w.Header().Set("Location", "x/") // a relative redirect is relayed, not followed
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("peer page"))
	}))
	defer peerC.Close()

	// All httptest TLS servers share one certificate.
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(peerA) })
	e.s.Apply(docOf(section(true)))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi"},
		{Name: "remote", Type: "pypi", Endpoints: []transfer.MirrorEndpoint{
			endpointOf(t, peerA, "peer-a", true), endpointOf(t, peerB, "peer-b", true), endpointOf(t, peerC, "peer-c", true),
		}},
		{Name: "missing", Type: "pypi", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peerB, "peer-b", true)}},
		{Name: "unreachable", Type: "pypi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := ir.base
	defer stop()
	if !regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+/r/[0-9a-f]{64}/$`).MatchString(base) {
		t.Fatalf("base %q", base)
	}

	// A local source is served from this server's store with origin prefill
	// and an empty holder.
	a := do(t, http.MethodGet, base+"pypi/"+wheelPath("1.0"), "", nil)
	if a.status != 200 || string(a.body) != string(wheels["1.0"]) {
		t.Fatalf("local: %d %q", a.status, a.body)
	}
	if v, ok := a.header[http.CanonicalHeaderKey(mirror.HeaderHolder)]; !ok || len(v) != 1 || v[0] != "" {
		t.Fatalf("local holder header %v (present %v)", v, ok)
	}
	if ent, ok := e.s.st.Lookup("pypi", wheelPath("1.0")); !ok || ent.Origin != store.OriginPrefill {
		t.Fatalf("local entry %+v %v", ent, ok)
	}

	// A remote source is proxied with the peer key and the origin header,
	// failing over past a 5xx and a miss offline.
	a = do(t, http.MethodGet, base+"remote/simple/demo/?x=1", "", nil)
	if a.status != 200 || string(a.body) != "peer page" || a.header.Get(mirror.HeaderHolder) != "peer-c" || a.header.Get("Content-Type") != "text/html" {
		t.Fatalf("proxied: %d %q %v", a.status, a.body, a.header)
	}
	want := "Bearer " + peerSecret + "|prefill|/v1/mirror/remote/simple/demo/?x=1"
	mu.Lock()
	for _, id := range []string{"peer-a", "peer-b", "peer-c"} {
		if len(seen[id]) != 1 || seen[id][0] != want {
			t.Errorf("%s saw %q, want %q", id, seen[id], want)
		}
	}
	mu.Unlock()

	// Failed endpoints back off: the next request goes to peer-c first.
	a = do(t, http.MethodGet, base+"remote/simple/other/", "", nil)
	if a.status != 200 || a.header.Get(mirror.HeaderHolder) != "peer-c" {
		t.Fatalf("second proxied: %d %v", a.status, a.header)
	}
	mu.Lock()
	if len(seen["peer-a"]) != 1 || len(seen["peer-b"]) != 1 {
		t.Errorf("backed-off endpoints were asked again: a %d, b %d", len(seen["peer-a"]), len(seen["peer-b"]))
	}
	mu.Unlock()

	// Redirects are relayed.
	if a := do(t, http.MethodGet, base+"remote/simple/", "", nil); a.status != http.StatusMovedPermanently || a.header.Get("Location") != "x/" {
		t.Fatalf("redirect: %d %v", a.status, a.header)
	}

	// Every endpoint missing offline: a miss offline.
	a = do(t, http.MethodGet, base+"missing/simple/demo/", "", nil)
	if a.status != 404 || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("all endpoints offline: %d %v", a.status, a.header)
	}

	// Methods, unknown sources and wrong tokens.
	if a := do(t, http.MethodPost, base+"pypi/simple/demo/", "", nil); a.status != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", a.status)
	}
	if a := do(t, http.MethodGet, base+"nope/simple/demo/", "", nil); a.status != 404 || a.code() != "mirror.source_unknown" {
		t.Fatalf("unknown source: %d %q", a.status, a.body)
	}
	// A run source no reachable server serves is an upstream failure, not
	// a project the index lacks.
	if a := do(t, http.MethodGet, base+"unreachable/simple/demo/", "", nil); a.status != http.StatusBadGateway || a.code() != "mirror.upstream_failed" {
		t.Fatalf("unreachable source: %d %q", a.status, a.body)
	}
	tok := strings.TrimSuffix(base[strings.Index(base, "/r/")+3:], "/")
	wrong := strings.Replace(base, tok, strings.Repeat("0", 64), 1)
	if a := do(t, http.MethodGet, wrong+"pypi/simple/demo/", "", nil); a.status != 404 {
		t.Fatalf("wrong token: %d", a.status)
	}
	if a := do(t, http.MethodGet, strings.TrimSuffix(base, tok+"/")+"pypi/simple/demo/", "", nil); a.status != 404 {
		t.Fatalf("no token: %d", a.status)
	}

	// After stop the port refuses.
	stop()
	c := &http.Client{Timeout: 2 * time.Second}
	if resp, err := c.Get(base + "pypi/simple/demo/"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("answered after stop: %d", resp.StatusCode)
	}
}

// TestInternalEndpointAllFailing: no endpoint answers usefully → 502.
func TestInternalEndpointAllFailing(t *testing.T) {
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	ep := endpointOf(t, dead, "dead", true)
	dead.Close()
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(dead) })
	e.s.Apply(docOf(section(true)))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "remote", Endpoints: []transfer.MirrorEndpoint{ep}}})
	if err != nil {
		t.Fatal(err)
	}
	base := ir.base
	defer stop()
	a := do(t, http.MethodGet, base+"remote/simple/demo/", "", nil)
	if a.status != http.StatusBadGateway || a.code() != "mirror.upstream_failed" {
		t.Fatalf("got %d %q", a.status, a.body)
	}
}

// TestInternalStopWaitsForHandlers: stop returns only once a handler in
// flight has finished, so the service never closes the store under one.
func TestInternalStopWaitsForHandlers(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(arrived)
		<-release
		_, _ = w.Write([]byte("late"))
	}))
	defer peer.Close()
	releasePeer := sync.OnceFunc(func() { close(release) })
	defer releasePeer() // runs before peer.Close, also when the test fails
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(peer) })
	e.s.Apply(docOf(section(true)))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "remote", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "peer", true)}}})
	if err != nil {
		t.Fatal(err)
	}
	base := ir.base
	defer stop()
	type result struct {
		status int
		body   string
		err    error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Get(base + "remote/simple/demo/")
		if err != nil {
			got <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- result{resp.StatusCode, string(b), err}
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached the peer")
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop returned while a handler was running")
	case <-time.After(300 * time.Millisecond):
	}
	releasePeer()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stop never returned")
	}
	if r := <-got; r.err != nil || r.status != 200 || r.body != "late" {
		t.Fatalf("in-flight answer: %+v", r)
	}
}

// TestInternalProxyWithoutPeerKey: without a peer key no peer is asked and
// the answer is a local 502.
func TestInternalProxyWithoutPeerKey(t *testing.T) {
	var asked sync.Mutex
	n := 0
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Lock()
		n++
		asked.Unlock()
		_, _ = w.Write([]byte("page"))
	}))
	defer peer.Close()
	e := newSvc(t, func(o *Options) { o.PeerTLS = peerTLS(peer) })
	m := section(true)
	m.PeerKey = ""
	e.s.Apply(docOf(m))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "remote", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "peer", true)}}})
	if err != nil {
		t.Fatal(err)
	}
	base := ir.base
	defer stop()
	a := do(t, http.MethodGet, base+"remote/simple/demo/", "", nil)
	if a.status != http.StatusBadGateway || a.code() != "mirror.upstream_failed" {
		t.Fatalf("got %d %q", a.status, a.body)
	}
	asked.Lock()
	defer asked.Unlock()
	if n != 0 {
		t.Fatalf("peer asked %d times without a peer key", n)
	}
}

// echoAdapter's handler answers the request's base and expected-hash
// headers, so a test sees what a local handler of the internal endpoint
// receives.
type echoAdapter struct{}

func (echoAdapter) Type() sample.MirrorType {
	return sample.MirrorType{Type: "echo", AdapterVersion: 1}
}
func (echoAdapter) BaseURLField() string { return "base_url" }
func (echoAdapter) Handler(mirror.Env) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Header.Get(mirror.HeaderBase) + "|" + r.Header.Get(mirror.HeaderExpectSHA256)))
	})
}

// TestInternalEndpointSetsBaseAndForwardsExpect: a local handler sees the
// endpoint's own base for its source, whatever base the caller sent; a
// proxied request carries the expected hash to the peer but no base (the
// peer answers relative links, which resolve against the endpoint URL).
func TestInternalEndpointSetsBaseAndForwardsExpect(t *testing.T) {
	type seen struct{ base, expect []string }
	got := make(chan seen, 1)
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Header.Values(mirror.HeaderBase), r.Header.Values(mirror.HeaderExpectSHA256)}
		_, _ = w.Write([]byte("peer file"))
	}))
	defer peer.Close()
	e := newSvc(t, func(o *Options) {
		o.PeerTLS = peerTLS(peer)
		o.Adapters = []mirror.Adapter{echoAdapter{}}
	})
	e.s.Apply(docOf(&transfer.MirrorServeSection{
		Internet:  true,
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources:   []transfer.MirrorSourceSpec{{Name: "local", Type: "echo", Config: map[string]string{"base_url": "https://up.example/"}}},
		PeerKey:   peerSecret,
	}))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "local", Type: "echo"},
		{Name: "remote", Type: "echo", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "peer", true)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := ir.base
	defer stop()
	expect := strings.Repeat("ab", 32)
	h := http.Header{}
	h.Set(mirror.HeaderBase, "http://elsewhere.example/other/local/")
	h.Set(mirror.HeaderExpectSHA256, expect)

	a := do(t, http.MethodGet, base+"local/some/file", "", h)
	if want := base + "local/|" + expect; a.status != 200 || string(a.body) != want {
		t.Fatalf("local handler saw %d %q, want %q", a.status, a.body, want)
	}

	a = do(t, http.MethodGet, base+"remote/some/file", "", h)
	if a.status != 200 || string(a.body) != "peer file" {
		t.Fatalf("proxied: %d %q", a.status, a.body)
	}
	s := <-got
	if len(s.base) != 0 {
		t.Errorf("the peer got a base header %q", s.base)
	}
	if len(s.expect) != 1 || s.expect[0] != expect {
		t.Errorf("the peer got expected hash %q, want %q", s.expect, expect)
	}
}

// TestProxiedPrefillMarksHolderCopies: a holder that stored a page and a
// wheel on demand marks them prefill when a resolver's internal endpoint
// asks for them (the storage peer key and the prefill origin), without
// asking its upstream; its on-demand answers, and an ai key claiming the
// prefill origin, leave entries on-demand.
func TestProxiedPrefillMarksHolderCopies(t *testing.T) {
	holder := newSvc(t, nil)
	holder.s.Apply(docOf(section(true)))
	for _, v := range []string{"1.0", "1.1"} {
		if a := holder.get(t, "pypi/"+wheelPath(v), aiKey); a.status != 200 {
			t.Fatalf("on-demand wheel %s: %d %q", v, a.status, a.body)
		}
	}
	page := "simple/" + project + "/"
	origin := func(key string) store.Origin {
		t.Helper()
		ent, ok := holder.s.st.Lookup("pypi", key)
		if !ok {
			t.Fatalf("%s not stored on the holder", key)
		}
		return ent.Origin
	}
	asked := holder.up.total()

	// An ai key claiming the prefill origin is an on-demand request.
	h := http.Header{mirror.HeaderOrigin: {mirror.PrefillOrigin}}
	if a := do(t, http.MethodGet, holder.srv.URL+"/v1/mirror/pypi/"+wheelPath("1.1"), aiKey, h); a.status != 200 {
		t.Fatalf("ai key wheel: %d", a.status)
	}

	resolver := newSvc(t, nil)
	resolver.s.Apply(docOf(&transfer.MirrorServeSection{Retention: transfer.MirrorRetention{Mode: "keep"}, PeerKey: storageKey}))
	ir, stop, err := resolver.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, holder.srv, "holder-1", false)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := ir.base
	defer stop()
	for _, path := range []string{page, wheelPath("1.0")} {
		a := do(t, http.MethodGet, base+"pypi/"+path, "", nil)
		if a.status != 200 || a.header.Get(mirror.HeaderHolder) != "holder-1" {
			t.Fatalf("proxied %s: %d %v", path, a.status, a.header)
		}
	}
	if origin(page) != store.OriginPrefill || origin(wheelPath("1.0")) != store.OriginPrefill {
		t.Fatalf("holder origins after the proxied prefill: page %v, wheel %v", origin(page), origin(wheelPath("1.0")))
	}
	if o := origin(wheelPath("1.1")); o != store.OriginOnDemand {
		t.Fatalf("wheel 1.1 (on-demand hits only): origin %v", o)
	}
	if n := holder.up.total() - asked; n != 0 {
		t.Fatalf("holder upstream requests = %d, want 0", n)
	}
	if _, ok := resolver.s.st.Lookup("pypi", wheelPath("1.0")); ok {
		t.Fatal("the resolver stored a proxied answer")
	}
}

// keyAdapter's handler answers per path: a status and, when set, an
// X-OP-Mirror-Key, as the apt adapter names the store key it served.
type keyAdapter struct{ answers map[string]keyAnswer }

type keyAnswer struct {
	status int
	key    string
	// declare sets a Content-Length ("body" is 4 bytes); stream writes
	// 64 KiB chunks until a write fails; wrote is closed after the body is
	// out and hold, when set, keeps the handler from returning until closed.
	declare int
	stream  bool
	wrote   chan struct{}
	hold    chan struct{}
}

func (keyAdapter) Type() sample.MirrorType {
	return sample.MirrorType{Type: "apt", AdapterVersion: 1}
}
func (keyAdapter) BaseURLField() string { return "base_url" }
func (a keyAdapter) Handler(mirror.Env) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ans, ok := a.answers[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if ans.key != "" {
			w.Header().Set(mirror.HeaderKey, ans.key)
		}
		if ans.declare != 0 {
			w.Header().Set("Content-Length", strconv.Itoa(ans.declare))
		}
		w.WriteHeader(ans.status)
		if ans.stream {
			streamUntilFailure(w)
			return
		}
		_, _ = w.Write([]byte("body"))
		_ = http.NewResponseController(w).Flush()
		if ans.wrote != nil {
			close(ans.wrote)
		}
		if ans.hold != nil {
			<-ans.hold
		}
	})
}

// streamUntilFailure writes 64 KiB chunks (at most 1 GiB) until a write
// fails.
func streamUntilFailure(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	chunk := make([]byte, 64<<10)
	for range 1 << 14 {
		if _, err := w.Write(chunk); err != nil {
			return
		}
		if rc.Flush() != nil {
			return
		}
	}
}

// readSomeAndLeave GETs u, reads one chunk of the body and closes the
// connection.
func readSomeAndLeave(t *testing.T, u string) {
	t.Helper()
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get(u)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func keySection() *transfer.MirrorServeSection {
	return &transfer.MirrorServeSection{
		Internet:  true,
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources:   []transfer.MirrorSourceSpec{{Name: "apt", Type: "apt", Config: map[string]string{"base_url": "https://archive.example.org/ubuntu/"}}},
		PeerKey:   peerSecret,
	}
}

// TestInternalRecordsServedKeys: every GET the endpoint answers 200 is
// recorded with its source, holder and key (the answer's X-OP-Mirror-Key
// when it is a usable key, else the decoded path below the source), in
// request order and once each.
func TestInternalRecordsServedKeys(t *testing.T) {
	byHash := "dists/noble/main/binary-amd64/by-hash/SHA256/" + strings.Repeat("ab", 32)
	const relayedPath = "pool/main/c/curl/curl_8.5.0_amd64.deb"
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mirror/apt/"+relayedPath {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("peer deb"))
	}))
	defer peer.Close()
	e := newSvc(t, func(o *Options) {
		o.PeerTLS = peerTLS(peer)
		o.Adapters = []mirror.Adapter{keyAdapter{answers: map[string]keyAnswer{
			"dists/noble/main/binary-amd64/Packages.xz": {status: 200, key: byHash},
			"pool/a.deb": {status: 200},
			"pool/c.deb": {status: 200, key: "../x"},
			"pool/b.deb": {status: 404},
		}}}
	})
	e.s.Apply(docOf(keySection()))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "apt", Type: "apt", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "s2", true)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, p := range []string{"dists/noble/main/binary-amd64/Packages.xz", "pool/a.deb", "pool/b.deb"} {
		do(t, http.MethodGet, ir.base+"apt/"+p, "", nil)
	}
	// A HEAD answered 200 is no fetch.
	do(t, http.MethodHead, ir.base+"apt/pool/a.deb", "", nil)

	// The source leaves this server's document: the endpoint relays it to
	// the peer s2.
	e.s.Apply(docOf(&transfer.MirrorServeSection{Retention: transfer.MirrorRetention{Mode: "keep"}, PeerKey: peerSecret}))
	if a := do(t, http.MethodGet, ir.base+"apt/"+relayedPath, "", nil); a.status != 200 || a.header.Get(mirror.HeaderHolder) != "s2" {
		t.Fatalf("relayed: %d %v", a.status, a.header)
	}
	if a := do(t, http.MethodGet, ir.base+"apt/pool/missing.deb", "", nil); a.status != 404 {
		t.Fatalf("relayed 404: %d", a.status)
	}
	want := []mirror.FetchRecord{
		{Source: "apt", Key: byHash},
		{Source: "apt", Key: "pool/a.deb"},
		{Source: "apt", Holder: "s2", Key: relayedPath},
	}
	if got := ir.fetched(); !slices.Equal(got, want) {
		t.Fatalf("records %+v, want %+v", got, want)
	}

	// A repeat adds nothing.
	do(t, http.MethodGet, ir.base+"apt/"+relayedPath, "", nil)
	if got := ir.fetched(); !slices.Equal(got, want) {
		t.Fatalf("records after a repeat %+v", got)
	}

	// A key header with a ".." segment records the path instead.
	e.s.Apply(docOf(keySection()))
	do(t, http.MethodGet, ir.base+"apt/pool/c.deb", "", nil)
	got := ir.fetched()
	if len(got) != 4 || got[3] != (mirror.FetchRecord{Source: "apt", Key: "pool/c.deb"}) {
		t.Fatalf("records %+v", got)
	}
	// fetched returns a copy.
	got[0].Key = "changed"
	if ir.fetched()[0].Key != byHash {
		t.Fatal("fetched returned the endpoint's own slice")
	}
}

func TestRecordKey(t *testing.T) {
	for _, c := range []struct{ header, tail, want string }{
		{"dists/noble/InRelease", "dists/noble/InRelease", "dists/noble/InRelease"},
		{"", "pool/a%2Bb.deb", "pool/a+b.deb"},
		{"../x", "pool/c.deb", "pool/c.deb"},
		{"a/../b", "pool/c.deb", "pool/c.deb"},
		{"a/..", "pool/c.deb", "pool/c.deb"},
		{"a/..b/c", "pool/c.deb", "a/..b/c"},
		{"bad\x01key", "pool/c.deb", "pool/c.deb"},
		{"café", "pool/c.deb", "pool/c.deb"},
		{strings.Repeat("k", 1024), "p", strings.Repeat("k", 1024)},
		{strings.Repeat("k", 1025), "p", "p"},
		{"", "bad%zz", ""},
	} {
		if got := recordKey(c.header, c.tail); got != c.want {
			t.Errorf("recordKey(%q, %q) = %q, want %q", c.header, c.tail, got, c.want)
		}
	}
}

// TestInternalRecordsBounded: a run records at most maxRecords distinct
// fetches.
func TestInternalRecordsBounded(t *testing.T) {
	answers := map[string]keyAnswer{}
	for i := range 20001 {
		answers["pool/"+strconv.Itoa(i)+".deb"] = keyAnswer{status: 200}
	}
	e := newSvc(t, func(o *Options) { o.Adapters = []mirror.Adapter{keyAdapter{answers: answers}} })
	e.s.Apply(docOf(keySection()))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "apt", Type: "apt"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for i := range 20001 {
		// Straight through the handler: 20 001 loopback requests would only
		// add time.
		rec := httptest.NewRecorder()
		ir.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ir.base+"apt/pool/"+strconv.Itoa(i)+".deb", http.NoBody))
		if rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	got := ir.fetched()
	if len(got) != 20000 || got[19999].Key != "pool/19999.deb" {
		t.Fatalf("%d records, last %+v", len(got), got[len(got)-1])
	}
}

// TestInternalFetchedWaitsForHandlers: a client can hold an answer's last
// byte before its handler records it; fetched waits for the run's handlers
// in flight, so the record is in. A handler that outlives the settle time is
// not waited for.
func TestInternalFetchedWaitsForHandlers(t *testing.T) {
	wrote, hold := make(chan struct{}), make(chan struct{})
	wrote2, hold2 := make(chan struct{}), make(chan struct{})
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{keyAdapter{answers: map[string]keyAnswer{
			"pool/held.deb":  {status: 200, declare: 4, wrote: wrote, hold: hold},
			"pool/stuck.deb": {status: 200, declare: 4, wrote: wrote2, hold: hold2},
		}}}
	})
	e.s.Apply(docOf(keySection()))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "apt", Type: "apt"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	// Deferred after stop, so they run first: stop waits for the handlers.
	releaseHold := sync.OnceFunc(func() { close(hold) })
	defer releaseHold()
	releaseHold2 := sync.OnceFunc(func() { close(hold2) })
	defer releaseHold2()
	// The goroutines only report: the test fails on its own goroutine.
	got := make(chan getResult, 1)
	go func() { got <- getBody(ir.base + "apt/pool/held.deb") }()
	// The client has the whole body while the handler still runs.
	if g := <-got; g.err != nil || string(g.body) != "body" {
		t.Fatalf("body %q, %v", g.body, g.err)
	}
	<-wrote
	records := make(chan []mirror.FetchRecord, 1)
	go func() { records <- ir.fetched() }()
	select {
	case r := <-records:
		t.Fatalf("fetched returned %+v while a handler was in flight", r)
	case <-time.After(200 * time.Millisecond):
	}
	releaseHold()
	want := []mirror.FetchRecord{{Source: "apt", Key: "pool/held.deb"}}
	if r := <-records; !slices.Equal(r, want) {
		t.Fatalf("records %+v, want %+v", r, want)
	}

	// A handler that does not finish within the settle time.
	ir.mu.Lock()
	ir.settle = 100 * time.Millisecond
	ir.mu.Unlock()
	stuck := make(chan getResult, 1)
	go func() { stuck <- getBody(ir.base + "apt/pool/stuck.deb") }()
	<-wrote2
	start := time.Now()
	if r := ir.fetched(); !slices.Equal(r, want) || time.Since(start) > 5*time.Second {
		t.Fatalf("records %+v after %v", r, time.Since(start))
	}
	releaseHold2()
	if g := <-stuck; g.err != nil || string(g.body) != "body" {
		t.Fatalf("stuck answer %q, %v", g.body, g.err)
	}
}

// getResult is a GET's body or error, sent from a goroutine to the test.
type getResult struct {
	body []byte
	err  error
}

// getBody GETs u and reads the whole body. It never fails the test, so a
// goroutine may call it.
func getBody(u string) getResult {
	resp, err := http.Get(u)
	if err != nil {
		return getResult{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = errors.New("status " + resp.Status)
	}
	return getResult{body: b, err: err}
}

// TestInternalRecordsOnlyFullBodies: an answer whose body did not reach the
// client in full is not recorded: fewer bytes than its Content-Length, a
// local client that left mid-body, a relayed one that did.
func TestInternalRecordsOnlyFullBodies(t *testing.T) {
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		streamUntilFailure(w)
	}))
	defer peer.Close()
	e := newSvc(t, func(o *Options) {
		o.PeerTLS = peerTLS(peer)
		o.Adapters = []mirror.Adapter{keyAdapter{answers: map[string]keyAnswer{
			"pool/short.deb": {status: 200, declare: 10},
			"pool/big.deb":   {status: 200, stream: true},
			"pool/a.deb":     {status: 200, declare: 4},
		}}}
	})
	e.s.Apply(docOf(keySection()))
	ir, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "apt", Type: "apt"},
		{Name: "remote", Type: "apt", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "s2", true)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if resp, err := http.Get(ir.base + "apt/pool/short.deb"); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	readSomeAndLeave(t, ir.base+"apt/pool/big.deb")
	readSomeAndLeave(t, ir.base+"remote/pool/big.deb")
	do(t, http.MethodGet, ir.base+"apt/pool/a.deb", "", nil)
	want := []mirror.FetchRecord{{Source: "apt", Key: "pool/a.deb"}}
	if got := ir.fetched(); !slices.Equal(got, want) {
		t.Fatalf("records %+v, want %+v", got, want)
	}
}

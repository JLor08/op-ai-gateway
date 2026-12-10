// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"regexp"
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
	base, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{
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
	base, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "remote", Endpoints: []transfer.MirrorEndpoint{ep}}})
	if err != nil {
		t.Fatal(err)
	}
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
	base, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "remote", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "peer", true)}}})
	if err != nil {
		t.Fatal(err)
	}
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
	base, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{{Name: "remote", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "peer", true)}}})
	if err != nil {
		t.Fatal(err)
	}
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
	base, stop, err := e.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "local", Type: "echo"},
		{Name: "remote", Type: "echo", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, peer, "peer", true)}},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	base, stop, err := resolver.s.startInternal("run-1", []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Endpoints: []transfer.MirrorEndpoint{endpointOf(t, holder.srv, "holder-1", false)}},
	})
	if err != nil {
		t.Fatal(err)
	}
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

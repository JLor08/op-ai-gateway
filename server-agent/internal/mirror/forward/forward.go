// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package forward is the AI server's side of the storage mirror: a local
// HTTP forwarder that routes /<source>/<rest> to the mirror servers' storage
// listeners with the agent's read key and fails over between them
// (forward.go), and the client that runs it from the transfer document's
// mirror section, writes the user-level pip and uv config natively and in
// the WSL distros, keeps the mirror environment for install scripts and
// runtimes, and reports the client capabilities (client.go, wsl.go).
package forward

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The storage listener's mirror header and its miss-offline value. They are
// internal/mirror's HeaderMirror and MissOffline (a test pins that); forward
// redeclares them rather than import internal/mirror, which pulls in the
// store.
const (
	headerMirror     = "X-OP-Mirror"
	missOfflineValue = "miss-offline"
	// headerMirrorBase is internal/mirror's HeaderBase (pinned by a test).
	headerMirrorBase = "X-OP-Mirror-Base"
)

// Error codes of the forwarder's own answers (body {"code":...}).
const (
	codeSourceUnknown    = "mirror.source_unknown"
	codeUpstreamFailed   = "mirror.upstream_failed"
	codeMethodNotAllowed = "mirror.method_not_allowed"
	codeBadRequest       = "mirror.bad_request"
	codePortUnavailable  = "mirror.port_unavailable"
)

// Source states (sample.MirrorSourceStatus.State).
const (
	stateOK       = "ok"
	stateDegraded = "degraded"
	stateDown     = "down"
)

// Timeouts and the backoff of the Global Constraints.
const (
	// backoff is how long an endpoint that failed (connection error,
	// timeout, 5xx, a body that broke off) is tried only as a last resort:
	// the backoff reorders the endpoints, it never skips one.
	backoff = 30 * time.Second
	// dialTimeout bounds a TCP connect to a storage listener.
	dialTimeout = 5 * time.Second
	// tlsHandshakeTimeout bounds the TLS handshake after the connect.
	tlsHandshakeTimeout = 10 * time.Second
	// responseHeaderTimeout bounds the wait for a storage answer's headers
	// (a cold miss fetches from upstream before it answers).
	responseHeaderTimeout = 120 * time.Second
	// failedBodyMax bounds what is kept of a failing answer (a 5xx or a
	// miss-offline 404) to pass on when no endpoint answers better.
	failedBodyMax = 64 << 10
)

// headerUserAgent is the request header the forwarder passes on verbatim and
// never defaults.
const headerUserAgent = "User-Agent"

// forwardedRequestHeaders are the only client request headers passed on.
// Everything else -- the client's Authorization above all -- is dropped.
var forwardedRequestHeaders = []string{"Accept", "Range", "If-Range", "If-None-Match", "If-Modified-Since", headerUserAgent}

// hopByHopHeaders are never passed on in an answer (RFC 9110 7.6.1), nor
// any header the answer's Connection names.
var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// endpoint is one storage listener a source routes to.
type endpoint struct {
	serverID   string
	scheme     string // https, or http when the endpoint says tls:false
	hostport   string
	serverName string // the TLS name: the endpoint's ServerName, else its host
	id         string // the backoff key
}

func newEndpoint(e transfer.MirrorEndpoint) endpoint {
	scheme := "http"
	if e.TLS {
		scheme = "https"
	}
	name := e.ServerName
	if name == "" {
		name = e.Host
	}
	hostport := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
	return endpoint{
		serverID: e.ServerID, scheme: scheme, hostport: hostport, serverName: name,
		id: e.ServerID + "|" + scheme + "://" + hostport + "|" + name,
	}
}

// routeTable is one configuration: the read key and each routed source's
// endpoints in failover order (names in profile order).
type routeTable struct {
	key     string
	names   []string
	sources map[string][]endpoint
}

// forwarder is the HTTP handler. The route table is swapped atomically by
// configure; the backoff state and the transports are guarded by mu.
type forwarder struct {
	tlsFor func(serverName string) *tls.Config
	now    func() time.Time

	table atomic.Pointer[routeTable]

	mu         sync.Mutex
	until      map[string]time.Time       // endpoint id -> end of its backoff
	transports map[string]*http.Transport // by scheme and TLS name
}

func newForwarder(tlsFor func(serverName string) *tls.Config, now func() time.Time) *forwarder {
	f := &forwarder{tlsFor: tlsFor, now: now, until: map[string]time.Time{}, transports: map[string]*http.Transport{}}
	f.table.Store(&routeTable{sources: map[string][]endpoint{}})
	return f
}

// configure routes the sources whose name is a clientcfg.ValidSourceName
// (the first of a repeated name wins) with key. Transports and backoff
// entries no source uses any more are dropped.
func (f *forwarder) configure(key string, sources []transfer.MirrorRouteSource) {
	t := &routeTable{key: key, sources: map[string][]endpoint{}}
	usedTransport, usedEndpoint := map[string]bool{}, map[string]bool{}
	for _, s := range sources {
		if !clientcfg.ValidSourceName(s.Name) {
			continue
		}
		if _, dup := t.sources[s.Name]; dup {
			continue
		}
		eps := make([]endpoint, 0, len(s.Endpoints))
		for _, e := range s.Endpoints {
			ep := newEndpoint(e)
			eps = append(eps, ep)
			usedTransport[transportKey(ep)], usedEndpoint[ep.id] = true, true
		}
		t.names = append(t.names, s.Name)
		t.sources[s.Name] = eps
	}
	f.table.Store(t)
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, tr := range f.transports {
		if !usedTransport[k] {
			tr.CloseIdleConnections()
			delete(f.transports, k)
		}
	}
	for id := range f.until {
		if !usedEndpoint[id] {
			delete(f.until, id)
		}
	}
}

// close drops every idle upstream connection.
func (f *forwarder) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, tr := range f.transports {
		tr.CloseIdleConnections()
		delete(f.transports, k)
	}
}

// sourceStatus is each routed source's state: ok while its first endpoint
// is not backed off, degraded while a later one is the first healthy one,
// down when none is healthy (or it has no endpoint). ActiveServerID is the
// first healthy endpoint's server.
func (f *forwarder) sourceStatus() []sample.MirrorSourceStatus {
	t := f.table.Load()
	now := f.now()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sample.MirrorSourceStatus, 0, len(t.names))
	for _, name := range t.names {
		st := sample.MirrorSourceStatus{Name: name, State: stateDown}
		for i, ep := range t.sources[name] {
			if f.backedOffLocked(ep, now) {
				continue
			}
			st.ActiveServerID = ep.serverID
			st.State = stateDegraded
			if i == 0 {
				st.State = stateOK
			}
			break
		}
		out = append(out, st)
	}
	return out
}

func (f *forwarder) backedOffLocked(ep endpoint, now time.Time) bool {
	until, ok := f.until[ep.id]
	return ok && now.Before(until)
}

// order is eps with the healthy endpoints first and the backed-off ones
// after them, each group in failover order: a backed-off endpoint is still
// the last resort, so one server's blip is not a 30 s outage.
func (f *forwarder) order(eps []endpoint) []endpoint {
	now := f.now()
	f.mu.Lock()
	defer f.mu.Unlock()
	healthy := make([]endpoint, 0, len(eps))
	var later []endpoint
	for _, ep := range eps {
		if f.backedOffLocked(ep, now) {
			later = append(later, ep)
		} else {
			healthy = append(healthy, ep)
		}
	}
	return append(healthy, later...)
}

// markFailed backs ep off for 30 s; it logs only when ep was healthy, so a
// down server is not logged on every request.
func (f *forwarder) markFailed(source string, ep endpoint, reason string) {
	now := f.now()
	f.mu.Lock()
	was := f.backedOffLocked(ep, now)
	f.until[ep.id] = now.Add(backoff)
	f.mu.Unlock()
	if !was {
		slog.Warn("mirror forwarder: endpoint failed, backing off", "source", source, "server_id", ep.serverID, "reason", reason)
	}
}

func (f *forwarder) markHealthy(ep endpoint) {
	f.mu.Lock()
	delete(f.until, ep.id)
	f.mu.Unlock()
}

func transportKey(ep endpoint) string {
	if ep.scheme == "http" {
		return "http"
	}
	return "https|" + ep.serverName
}

// transport is the shared transport of ep's scheme and TLS name. It reads
// no environment proxy, does not decompress (bytes pass through as the
// storage sent them), and builds a fresh TLS config from tlsFor for every
// connection, so a CA rotation reaches the next connection.
func (f *forwarder) transport(ep endpoint) *http.Transport {
	k := transportKey(ep)
	f.mu.Lock()
	defer f.mu.Unlock()
	if tr, ok := f.transports[k]; ok {
		return tr
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: responseHeaderTimeout,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
	}
	if ep.scheme == "https" {
		name := ep.serverName
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return f.dialTLS(ctx, dialer, network, addr, name)
		}
	}
	f.transports[k] = tr
	return tr
}

func (f *forwarder) dialTLS(ctx context.Context, dialer *net.Dialer, network, addr, serverName string) (net.Conn, error) {
	cfg := f.tlsConfig(serverName)
	raw, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, tlsHandshakeTimeout)
	defer cancel()
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// tlsConfig is tlsFor's config for serverName (a clone, with ServerName
// set), or a config verifying against the system roots without tlsFor.
func (f *forwarder) tlsConfig(serverName string) *tls.Config {
	var cfg *tls.Config
	if f.tlsFor != nil {
		cfg = f.tlsFor(serverName)
	}
	if cfg == nil {
		return &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	}
	cfg = cfg.Clone()
	if cfg.ServerName == "" {
		cfg.ServerName = serverName
	}
	return cfg
}

// ServeHTTP routes GET and HEAD /<source>/<rest> to the source's endpoints.
func (f *forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed)
		return
	}
	if !localHost(r.Host) {
		// A name other than localhost is a page that rebound a name of its
		// own to this address: it must not read through the agent's key.
		writeError(w, http.StatusMisdirectedRequest, codeBadRequest)
		return
	}
	t := f.table.Load()
	name, rest, ok := splitPath(r.URL)
	eps, routed := t.sources[name]
	if !ok || !routed {
		writeError(w, http.StatusNotFound, codeSourceUnknown)
		return
	}
	base, err := upstreamRequest(r, t.key, name, rest)
	if err != nil {
		// The client's request cannot be forwarded; no endpoint is to
		// blame.
		writeError(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	f.forward(w, r, base, t.key, name, eps)
}

// localHost reports whether a request's Host names the forwarder by an IP
// literal, as localhost, or by a container runtime's fixed name for the host
// (host.docker.internal, host.containers.internal). The .internal top-level
// domain is reserved for private use and absent from public DNS, so a
// rebinding page cannot serve its own content under these names; only a
// resolver the attacker already controls could, as it could for localhost.
func localHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	for _, name := range []string{"localhost", "host.docker.internal", "host.containers.internal"} {
		if strings.EqualFold(host, name) {
			return true
		}
	}
	return false
}

// splitPath splits the request path into the source name and the escaped
// rest after /<source>/. ok is false without that slash, when a segment of
// the rest is "." or ".." (the storage's router would clean it into another
// route), or when a segment other than the last is empty (//).
func splitPath(u *url.URL) (name, rest string, ok bool) {
	name, _, found := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if !found || !clientcfg.ValidSourceName(name) {
		return "", "", false
	}
	escaped := u.EscapedPath()
	prefix := "/" + name + "/"
	if !strings.HasPrefix(escaped, prefix) {
		return "", "", false
	}
	rest = escaped[len(prefix):]
	segs := strings.Split(u.Path[len(prefix):], "/")
	for i, seg := range segs {
		if seg == "." || seg == ".." || (seg == "" && i < len(segs)-1) {
			return "", "", false
		}
	}
	return name, rest, true
}

// upstreamRequest is the request every endpoint gets, without its scheme
// and host: the path under /v1/mirror/<source>/ with the client's escaping,
// the client's query unchanged, the forwarded headers and the read key as
// the bearer (none without a key). An error is the client's request's.
func upstreamRequest(r *http.Request, key, name, rest string) (*http.Request, error) {
	escaped := "/v1/mirror/" + name + "/" + rest
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://upstream.invalid/", http.NoBody)
	if err != nil {
		return nil, err
	}
	req.URL = &url.URL{Path: path, RawPath: escaped, RawQuery: r.URL.RawQuery}
	req.Host = ""
	for _, h := range forwardedRequestHeaders {
		if vs := r.Header.Values(h); len(vs) > 0 {
			req.Header[h] = append([]string(nil), vs...)
		}
	}
	if _, ok := req.Header[headerUserAgent]; !ok {
		req.Header[headerUserAgent] = nil // no Go default User-Agent either
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	// The base the client reached the forwarder at, so a local handler can
	// build links the client resolves again through the forwarder. Always
	// set here: a client's own value never passes.
	req.Header.Set(headerMirrorBase, "http://"+r.Host+"/"+name+"/")
	return req, nil
}

// failedAnswer is a failing storage answer kept to pass on when no endpoint
// answers better: its status, headers, (bounded) body and endpoint.
type failedAnswer struct {
	status int
	header http.Header
	body   []byte
	ep     endpoint
}

// forward tries the endpoints in order and passes on the first answer that
// is neither a failure (connection error, timeout, 5xx) nor a miss-offline
// 404. When every endpoint fails, a miss-offline answer is passed (with its
// X-OP-Mirror header; the last one), else the last 5xx, else 502
// mirror.upstream_failed. Once an answer's headers are written there is no
// failover: a body that breaks off aborts the client's connection (and
// backs the endpoint off when the storage side broke).
func (f *forwarder) forward(w http.ResponseWriter, r *http.Request, base *http.Request, key, name string, eps []endpoint) {
	var lastMiss, lastFail *failedAnswer
	for _, ep := range f.order(eps) {
		resp, err := f.roundTrip(r, base, ep)
		if err != nil {
			if r.Context().Err() != nil {
				return // the client went away; not the endpoint's fault
			}
			f.markFailed(name, ep, failureReason(err))
			continue
		}
		switch {
		case resp.StatusCode >= http.StatusInternalServerError:
			f.markFailed(name, ep, "status "+strconv.Itoa(resp.StatusCode))
			lastFail = keepFailed(resp, ep)
			continue
		case resp.Header.Get(headerMirror) == missOfflineValue:
			// A miss is about one file, not the server's health: no backoff.
			lastMiss = keepFailed(resp, ep)
			continue
		}
		f.markHealthy(ep)
		f.pass(w, r, key, name, ep, resp)
		return
	}
	last := lastMiss
	if last == nil {
		last = lastFail
	}
	if last == nil {
		writeError(w, http.StatusBadGateway, codeUpstreamFailed)
		return
	}
	copyAnswerHeaders(w.Header(), last.header, key, last.ep)
	w.Header().Del("Content-Length")
	w.WriteHeader(last.status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(last.body)
	}
}

// roundTrip sends base to ep.
func (f *forwarder) roundTrip(r *http.Request, base *http.Request, ep endpoint) (*http.Response, error) {
	req := base.Clone(r.Context())
	u := *base.URL
	u.Scheme, u.Host = ep.scheme, ep.hostport
	req.URL = &u
	return f.transport(ep).RoundTrip(req)
}

// failureReason names a round-trip failure for the log without its text
// (which carries the request URL): a timeout, a TLS failure or a
// connection error.
func failureReason(err error) string {
	var ne net.Error
	var cv *tls.CertificateVerificationError
	var rh tls.RecordHeaderError
	switch {
	case errors.As(err, &cv):
		return "tls certificate verification failed"
	case errors.As(err, &rh):
		return "tls handshake failed"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "connection error"
}

// keepFailed reads and closes a failing answer of ep, keeping at most
// failedBodyMax of its body.
func keepFailed(resp *http.Response, ep endpoint) *failedAnswer {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, failedBodyMax))
	return &failedAnswer{status: resp.StatusCode, header: resp.Header, body: body, ep: ep}
}

// readSide records a body's read error (not EOF), so a copy failure can be
// told apart: the storage side broke, or the client did.
type readSide struct {
	r   io.Reader
	err error
}

func (b *readSide) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// pass writes ep's answer to the client. A body that breaks off once the
// headers are out aborts the connection, so the client never takes a
// truncated answer for a whole one; when the storage side broke (not the
// client), ep is backed off.
func (f *forwarder) pass(w http.ResponseWriter, r *http.Request, key, name string, ep endpoint, resp *http.Response) {
	defer resp.Body.Close()
	copyAnswerHeaders(w.Header(), resp.Header, key, ep)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.Flush() // the headers go out now, not with the first buffered bytes
	body := &readSide{r: resp.Body}
	if _, err := io.Copy(w, body); err != nil {
		_ = rc.Flush()
		if body.err != nil && r.Context().Err() == nil {
			f.markFailed(name, ep, "answer body broke off")
		}
		panic(http.ErrAbortHandler)
	}
}

// copyAnswerHeaders copies ep's answer headers except the hop-by-hop ones,
// those the answer's Connection names, any (Proxy-)Authorization, and any
// value that carries the read key; a Location under /v1/mirror/ becomes
// the forwarder's path.
func copyAnswerHeaders(dst, src http.Header, key string, ep endpoint) {
	drop := droppedAnswerHeaders(src)
	for k, vs := range src {
		ck := http.CanonicalHeaderKey(k)
		if drop[ck] {
			continue
		}
		for _, v := range vs {
			if key != "" && strings.Contains(v, key) {
				continue
			}
			// The main port's /<source>/... path; it does not apply to an
			// OCI port, whose adapter never answers with a Location.
			if ck == "Location" {
				v = forwarderLocation(v, ep)
			}
			dst.Add(k, v)
		}
	}
}

// droppedAnswerHeaders is the set of canonical header names copyAnswerHeaders
// never copies: Authorization, the hop-by-hop headers and those src's
// Connection names.
func droppedAnswerHeaders(src http.Header) map[string]bool {
	drop := map[string]bool{"Authorization": true}
	for _, h := range hopByHopHeaders {
		drop[h] = true
	}
	for _, v := range src.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			drop[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	return drop
}

// forwarderLocation maps a storage Location under /v1/mirror/ (a path, or
// an absolute URL of ep itself) to the forwarder's /<source>/... path with
// the same query and fragment; any other Location is returned unchanged.
func forwarderLocation(loc string, ep endpoint) string {
	u, err := url.Parse(loc)
	if err != nil || u.Opaque != "" || u.User != nil {
		return loc
	}
	if u.Host != "" || u.Scheme != "" {
		if !strings.EqualFold(u.Scheme, ep.scheme) || !strings.EqualFold(u.Host, ep.hostport) {
			return loc
		}
	}
	const mirrorPrefix = "/v1/mirror/"
	p := u.EscapedPath()
	if !strings.HasPrefix(p, mirrorPrefix) {
		return loc
	}
	out := "/" + strings.TrimPrefix(p, mirrorPrefix)
	if u.RawQuery != "" || u.ForceQuery {
		out += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		out += "#" + u.EscapedFragment()
	}
	return out
}

// writeError writes the forwarder's own error answer, {"code":...}.
func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}

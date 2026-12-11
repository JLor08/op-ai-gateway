// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// peerBackoff is how long an endpoint that failed is tried last.
const peerBackoff = 30 * time.Second

// internalShutdownTimeout bounds the graceful part of stopping an internal
// endpoint; after it connections are closed, and stop still waits for the
// handlers to return.
const internalShutdownTimeout = 5 * time.Second

// forwardHeaders are the client request headers passed on to a peer. The
// expected hash goes along (a files entry's hash is checked by whoever
// fetches it); the base does not: a peer answers relative links, which
// resolve against the endpoint URL the resolver asked.
var forwardHeaders = []string{"Accept", "Range", "If-Range", "If-None-Match", "If-Modified-Since", mirror.HeaderExpectSHA256}

// maxRecords bounds the fetches an internal endpoint records per run.
const maxRecords = 20000

// maxRecordKeyBytes bounds an X-OP-Mirror-Key taken as a record's key.
const maxRecordKeyBytes = 1024

// hopHeaders are not relayed from a peer's answer.
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// internalRun is the internal endpoint of one prefill run: plain HTTP on
// 127.0.0.1, every path below /r/<token>/<source>/.
type internalRun struct {
	s       *Service
	runID   string
	token   string
	base    string // http://127.0.0.1:<port>/r/<token>/
	sources map[string]transfer.MirrorRouteSource

	mu      sync.Mutex
	backoff map[string]time.Time // endpoint → failed-until
	stopped bool                 // no handler starts once set
	active  sync.WaitGroup       // running handlers; Add only while !stopped
	// records are the GETs answered 200, in request order, each (source,
	// holder, key) once, at most maxRecords; seen indexes them.
	records []mirror.FetchRecord
	seen    map[mirror.FetchRecord]bool
}

// startInternal starts the internal endpoint of a prefill run on an
// ephemeral loopback port and returns it (its base URL in base, its record
// through fetched) and the function that closes it (idempotent). A source
// this server serves is served locally with origin prefill; any other
// source of the run is proxied to its endpoints with the peer key, failing
// over as the forwarder does.
func (s *Service) startInternal(runID string, sources []transfer.MirrorRouteSource) (run *internalRun, stop func(), err error) {
	var tok [32]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return nil, nil, err
	}
	run = &internalRun{
		s: s, runID: runID, token: hex.EncodeToString(tok[:]),
		sources: map[string]transfer.MirrorRouteSource{},
		backoff: map[string]time.Time{},
		seen:    map[mirror.FetchRecord]bool{},
	}
	for _, rs := range sources {
		if _, dup := run.sources[rs.Name]; !dup {
			run.sources[rs.Name] = rs
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	run.base = "http://" + ln.Addr().String() + "/r/" + run.token + "/"
	srv := &http.Server{
		Handler:           run,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
	}
	go func() { _ = srv.Serve(ln) }()
	stop = sync.OnceFunc(func() { run.stop(srv, ln) })
	return run, stop, nil
}

// stop closes the endpoint and returns once no handler runs, so the
// service never closes the store under one: handlers starting from now on
// are refused, running ones get internalShutdownTimeout to finish, then
// their connections are closed (which cancels their requests).
func (run *internalRun) stop(srv *http.Server, ln net.Listener) {
	run.mu.Lock()
	run.stopped = true
	run.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), internalShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
	_ = ln.Close()
	run.active.Wait()
}

func (run *internalRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	run.mu.Lock()
	if run.stopped {
		run.mu.Unlock()
		http.Error(w, "run ended", http.StatusServiceUnavailable)
		return
	}
	run.active.Add(1)
	run.mu.Unlock()
	defer run.active.Done()
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/r/")
	tok, rest, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 || subtle.ConstantTimeCompare([]byte(tok), []byte(run.token)) != 1 {
		http.NotFound(w, r)
		return
	}
	if !methodAllowed(w, r) {
		return
	}
	name, tail, _ := strings.Cut(rest, "/")
	rs, inRun := run.sources[name]
	if sv := run.s.cfg.Load().sources[name]; inRun && sv != nil {
		run.serveLocal(w, r, name, tail, sv)
		return
	}
	if !inRun {
		w.Header().Set(mirror.HeaderHolder, "")
		writeCode(w, http.StatusNotFound, codeSourceUnknown)
		return
	}
	if len(rs.Endpoints) == 0 {
		// A run source no reachable server serves: an upstream failure, so
		// the prefill reports mirror.upstream_failed, not a missing wheel.
		w.Header().Set(mirror.HeaderHolder, "")
		writeCode(w, http.StatusBadGateway, codeUpstreamFailed)
		return
	}
	run.proxy(w, r, name, tail, rs.Endpoints)
}

// serveLocal answers r from this server's adapter handler of source name
// (with origin prefill) and records a GET it answered 200 without aborting
// the answer.
func (run *internalRun) serveLocal(w http.ResponseWriter, r *http.Request, name, tail string, sv *served) {
	// The client-visible base of the source is this endpoint's, whatever
	// the caller sent: links in the answer (a tree page's next page) point
	// back here.
	r.Header.Set(mirror.HeaderBase, run.base+name+"/")
	w.Header().Set(mirror.HeaderHolder, "")
	sw := &statusWriter{ResponseWriter: w}
	// A handler that aborts the answer panics past the record.
	http.StripPrefix("/r/"+run.token+"/"+name, sv.prefill).ServeHTTP(sw, r)
	run.record(r, sw.status, name, "", w.Header().Get(mirror.HeaderKey), tail)
}

// record notes a GET answered 200 from holder: the key the answer named
// when it is usable, else the decoded path below the source (recordKey).
func (run *internalRun) record(r *http.Request, status int, source, holder, headerKey, tail string) {
	if r.Method != http.MethodGet || status != http.StatusOK {
		return
	}
	key := recordKey(headerKey, tail)
	if key == "" {
		return
	}
	rec := mirror.FetchRecord{Source: source, Holder: holder, Key: key}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.seen[rec] || len(run.records) >= maxRecords {
		return
	}
	run.seen[rec] = true
	run.records = append(run.records, rec)
}

// fetched returns a copy of the run's records (the PrefillRunner's
// fetched function).
func (run *internalRun) fetched() []mirror.FetchRecord {
	run.mu.Lock()
	defer run.mu.Unlock()
	return slices.Clone(run.records)
}

// recordKey is the key of a recorded fetch: headerKey when it is 1..1024
// bytes of printable ASCII without a ".." segment, else the decoded escaped
// path tail ("" when it does not decode).
func recordKey(headerKey, tail string) string {
	if usableKey(headerKey) {
		return headerKey
	}
	p, err := url.PathUnescape(tail)
	if err != nil {
		return ""
	}
	return p
}

func usableKey(k string) bool {
	if k == "" || len(k) > maxRecordKeyBytes {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x20 || k[i] > 0x7e {
			return false
		}
	}
	return !slices.Contains(strings.Split(k, "/"), "..")
}

// statusWriter notes the status of the answer written through it.
type statusWriter struct {
	http.ResponseWriter
	status int // the final status; 0 until written
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// ReadFrom keeps the underlying writer's ReadFrom (sendfile) in use.
func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return io.Copy(w.ResponseWriter, src)
}

// Unwrap lets http.ResponseController reach the connection (Flush).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// peerRequestHeaders are the headers of r passed on to a peer.
func peerRequestHeaders(r *http.Request) http.Header {
	h := http.Header{}
	for _, k := range forwardHeaders {
		if v := r.Header.Values(k); len(v) > 0 {
			h[k] = v
		}
	}
	return h
}

// proxy answers r for source name (tail below it, escaped) from the first
// endpoint that answers usefully, recording a GET relayed 200 whose body did
// not break off. It
// fails over on a connection error, a timeout, a 5xx or a miss offline --
// always before any byte reached the client -- and tries endpoints that
// failed in the last peerBackoff after the others.
func (run *internalRun) proxy(w http.ResponseWriter, r *http.Request, name, tail string, endpoints []transfer.MirrorEndpoint) {
	escapedPath := listenerPrefix + name + "/" + tail
	h := peerRequestHeaders(r)
	peerKey := run.s.cfg.Load().peerKey
	if peerKey == "" {
		// No peer key, no peer request: an empty bearer is never sent.
		w.Header().Set(mirror.HeaderHolder, "")
		writeCode(w, http.StatusBadGateway, codeUpstreamFailed)
		return
	}
	missOffline := false
	for _, ep := range run.order(endpoints) {
		resp, err := run.s.peers.do(r.Context(), ep, r.Method, escapedPath, r.URL.RawQuery, h, peerKey)
		if err != nil {
			if r.Context().Err() != nil {
				return // the client left
			}
			run.s.log.Debug("mirror: peer unreachable", "run", run.runID, "server_id", ep.ServerID, "error", err)
			run.failed(ep)
			continue
		}
		offline := resp.Header.Get(mirror.HeaderMirror) == mirror.MissOffline
		if resp.StatusCode >= 500 || offline {
			_ = resp.Body.Close()
			missOffline = missOffline || offline
			run.failed(ep)
			continue
		}
		// relay panics on a body that breaks off, past the record.
		relay(w, resp, ep.ServerID)
		run.record(r, resp.StatusCode, name, ep.ServerID, resp.Header.Get(mirror.HeaderKey), tail)
		return
	}
	w.Header().Set(mirror.HeaderHolder, "")
	if missOffline {
		w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeCode(w, http.StatusBadGateway, codeUpstreamFailed)
}

// order returns endpoints in document order, those still backing off last.
func (run *internalRun) order(endpoints []transfer.MirrorEndpoint) []transfer.MirrorEndpoint {
	now := run.s.opts.Now()
	run.mu.Lock()
	defer run.mu.Unlock()
	var ok, later []transfer.MirrorEndpoint
	for _, ep := range endpoints {
		if until, bad := run.backoff[endpointKey(ep)]; bad && now.Before(until) {
			later = append(later, ep)
		} else {
			ok = append(ok, ep)
		}
	}
	return append(ok, later...)
}

func (run *internalRun) failed(ep transfer.MirrorEndpoint) {
	run.mu.Lock()
	run.backoff[endpointKey(ep)] = run.s.opts.Now().Add(peerBackoff)
	run.mu.Unlock()
}

func endpointKey(ep transfer.MirrorEndpoint) string {
	return ep.ServerID + "@" + net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))
}

// relay copies a peer's answer to the client, naming the peer in
// X-OP-Mirror-Holder. A body that breaks off aborts the client connection,
// so a truncated answer never looks complete.
func relay(w http.ResponseWriter, resp *http.Response, holder string) {
	defer resp.Body.Close()
	for k, v := range resp.Header {
		if !hopHeaders[k] {
			w.Header()[k] = v
		}
	}
	w.Header().Set(mirror.HeaderHolder, holder)
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the client left
			}
			_ = rc.Flush()
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

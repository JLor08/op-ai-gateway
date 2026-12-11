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

// settleTimeout bounds how long fetched waits for the run's requests in
// flight to finish before it reads the records.
const settleTimeout = 10 * time.Second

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
	// inflight counts the running handlers too; idle is closed while it is
	// 0 and replaced when a handler starts, so fetched can wait for them.
	inflight int
	idle     chan struct{}
	settle   time.Duration // settleTimeout; tests shorten it
	// records are the GETs answered 200 in full, in request order, each
	// (source, holder, key) once, at most maxRecords; seen indexes them.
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
		idle:    make(chan struct{}),
		settle:  settleTimeout,
	}
	close(run.idle)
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

// enter counts a handler in (false once the run stopped); leave counts it
// out.
func (run *internalRun) enter() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.stopped {
		return false
	}
	run.active.Add(1)
	run.inflight++
	if run.inflight == 1 {
		run.idle = make(chan struct{})
	}
	return true
}

func (run *internalRun) leave() {
	run.mu.Lock()
	run.inflight--
	if run.inflight == 0 {
		close(run.idle)
	}
	run.mu.Unlock()
	run.active.Done()
}

func (run *internalRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !run.enter() {
		http.Error(w, "run ended", http.StatusServiceUnavailable)
		return
	}
	defer run.leave()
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
// (with origin prefill) and records a GET it answered 200 in full.
func (run *internalRun) serveLocal(w http.ResponseWriter, r *http.Request, name, tail string, sv *served) {
	// The client-visible base of the source is this endpoint's, whatever
	// the caller sent: links in the answer (a tree page's next page) point
	// back here.
	r.Header.Set(mirror.HeaderBase, run.base+name+"/")
	w.Header().Set(mirror.HeaderHolder, "")
	sw := &statusWriter{ResponseWriter: w}
	// A handler that aborts the answer panics past the record.
	http.StripPrefix("/r/"+run.token+"/"+name, sv.prefill).ServeHTTP(sw, r)
	run.record(r, fetchAnswer{status: sw.status, complete: sw.complete(r), key: w.Header().Get(mirror.HeaderKey)}, name, tail)
}

// fetchAnswer is what record needs of an answer: its status, whether its
// whole body was written to the client without error, its holder and its
// X-OP-Mirror-Key.
type fetchAnswer struct {
	status      int
	complete    bool
	holder, key string
}

// record notes a GET answered 200 in full: the source, the holder and the
// key the answer named when it is usable, else the decoded path below the
// source (recordKey). It runs before the handler returns, so once no
// handler is in flight (fetched waits for that) every record is in.
func (run *internalRun) record(r *http.Request, a fetchAnswer, source, tail string) {
	if r.Method != http.MethodGet || a.status != http.StatusOK || !a.complete {
		return
	}
	key := recordKey(a.key, tail)
	if key == "" {
		return
	}
	rec := mirror.FetchRecord{Source: source, Holder: a.holder, Key: key}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.seen[rec] || len(run.records) >= maxRecords {
		return
	}
	run.seen[rec] = true
	run.records = append(run.records, rec)
}

// fetched returns a copy of the run's records (the PrefillRunner's
// fetched function) once no handler of the run is in flight: a client may
// hold an answer's last byte (and exit) before its handler has recorded it.
// A handler still running after the run's settle time (one whose client
// left and that has not noticed yet) is not waited for.
func (run *internalRun) fetched() []mirror.FetchRecord {
	run.mu.Lock()
	idle := run.idle
	run.mu.Unlock()
	t := time.NewTimer(run.settle)
	select {
	case <-idle:
	case <-t.C:
		run.s.log.Debug("mirror: prefill records read while a request is still answered", "run", run.runID)
	}
	t.Stop()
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

// statusWriter notes the status of the answer written through it, the body
// bytes written and whether a write or flush failed (the client left).
type statusWriter struct {
	http.ResponseWriter
	status  int // the final status; 0 until written
	written int64
	failed  bool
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
	n, err := w.ResponseWriter.Write(b)
	w.note(int64(n), err)
	return n, err
}

// ReadFrom keeps the underlying writer's ReadFrom (sendfile) in use.
func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := io.Copy(w.ResponseWriter, src)
	w.note(n, err)
	return n, err
}

// FlushError flushes the underlying writer; http.ResponseController asks
// it before it unwraps, so a failed flush is noted too.
func (w *statusWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.note(0, err)
	return err
}

// Flush is FlushError for callers that use http.Flusher.
func (w *statusWriter) Flush() { _ = w.FlushError() }

func (w *statusWriter) note(n int64, err error) {
	w.written += n
	w.failed = w.failed || err != nil
}

// complete reports whether the whole body of r's answer went out without a
// write or flush error: as many bytes as a Content-Length the handler
// declared; without one (chunked, ended only once the handler returns) the
// client must also still be there.
func (w *statusWriter) complete(r *http.Request) bool {
	if w.failed {
		return false
	}
	cl := w.Header().Get("Content-Length")
	if cl == "" {
		return r.Context().Err() == nil
	}
	n, err := strconv.ParseInt(cl, 10, 64)
	return err == nil && n == w.written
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
// endpoint that answers usefully, recording a GET relayed 200 in full. It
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
		complete := relay(w, resp, ep.ServerID)
		run.record(r, fetchAnswer{status: resp.StatusCode, complete: complete, holder: ep.ServerID, key: resp.Header.Get(mirror.HeaderKey)}, name, tail)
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
// X-OP-Mirror-Holder, and reports whether the whole body reached the
// client. A body that breaks off aborts the client connection, so a
// truncated answer never looks complete.
func relay(w http.ResponseWriter, resp *http.Response, holder string) (complete bool) {
	defer resp.Body.Close()
	for k, v := range resp.Header {
		if !hopHeaders[k] {
			w.Header()[k] = v
		}
	}
	w.Header().Set(mirror.HeaderHolder, holder)
	w.WriteHeader(resp.StatusCode)
	return copyFlushing(w, resp.Body)
}

// copyFlushing copies body to w, flushing after every chunk, and reports
// whether all of it reached the client: false when a write or flush failed
// (the client left). A body that breaks off panics with
// http.ErrAbortHandler.
func copyFlushing(w http.ResponseWriter, body io.Reader) bool {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 && !writeFlushed(w, rc, buf[:n]) {
			return false
		}
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func writeFlushed(w http.ResponseWriter, rc *http.ResponseController, b []byte) bool {
	if _, err := w.Write(b); err != nil {
		return false
	}
	return rc.Flush() == nil
}

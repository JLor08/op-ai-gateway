// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"sync"
	"time"
)

// peerBackoff is how long an endpoint that failed is tried last.
const peerBackoff = 30 * time.Second

// forwardHeaders are the client request headers passed on to a peer.
var forwardHeaders = []string{"Accept", "Range", "If-Range", "If-None-Match", "If-Modified-Since"}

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
	sources map[string]transfer.MirrorRouteSource

	mu      sync.Mutex
	backoff map[string]time.Time // endpoint → failed-until
}

// startInternal starts the internal endpoint of a prefill run on an
// ephemeral loopback port and returns its base URL and the function that
// closes it (idempotent). A source this server serves is served locally
// with origin prefill; any other source of the run is proxied to its
// endpoints with the peer key, failing over as the forwarder does.
func (s *Service) startInternal(runID string, sources []transfer.MirrorRouteSource) (base string, stop func(), err error) {
	var tok [32]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return "", nil, err
	}
	run := &internalRun{
		s: s, runID: runID, token: hex.EncodeToString(tok[:]),
		sources: map[string]transfer.MirrorRouteSource{},
		backoff: map[string]time.Time{},
	}
	for _, rs := range sources {
		if _, dup := run.sources[rs.Name]; !dup {
			run.sources[rs.Name] = rs
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{
		Handler:           run,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	go func() { _ = srv.Serve(ln) }()
	stop = sync.OnceFunc(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return "http://" + ln.Addr().String() + "/r/" + run.token + "/", stop, nil
}

func (run *internalRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		w.Header().Set(mirror.HeaderHolder, "")
		http.StripPrefix("/r/"+run.token+"/"+name, sv.prefill).ServeHTTP(w, r)
		return
	}
	if !inRun || len(rs.Endpoints) == 0 {
		w.Header().Set(mirror.HeaderHolder, "")
		writeCode(w, http.StatusNotFound, codeSourceUnknown)
		return
	}
	run.proxy(w, r, listenerPrefix+name+"/"+tail, rs.Endpoints)
}

// proxy answers r from the first endpoint that answers usefully. It fails
// over on a connection error, a timeout, a 5xx or a miss offline -- always
// before any byte reached the client -- and tries endpoints that failed in
// the last peerBackoff after the others.
func (run *internalRun) proxy(w http.ResponseWriter, r *http.Request, escapedPath string, endpoints []transfer.MirrorEndpoint) {
	h := http.Header{}
	for _, k := range forwardHeaders {
		if v := r.Header.Values(k); len(v) > 0 {
			h[k] = v
		}
	}
	peerKey := run.s.cfg.Load().peerKey
	missOffline := false
	for _, ep := range run.order(endpoints) {
		resp, err := run.s.peers.do(r.Context(), ep, r.Method, escapedPath, r.URL.RawQuery, h, peerKey)
		if err != nil {
			if r.Context().Err() != nil {
				return // the client left
			}
			slog.Debug("mirror: peer unreachable", "run", run.runID, "server_id", ep.ServerID, "error", err)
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
		relay(w, resp, ep.ServerID)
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

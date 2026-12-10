// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"sync"
	"time"
)

// Peer request timeouts (the forwarder's).
const (
	peerDialTimeout   = 5 * time.Second
	peerHeaderTimeout = 120 * time.Second
)

// peerClients makes requests to other mirror servers' storage listeners:
// TLS verified against the endpoint's certificate name (Options.PeerTLS),
// never through an environment proxy, redirects relayed rather than
// followed. One client per certificate name.
type peerClients struct {
	tlsFor func(serverName string) *tls.Config

	mu      sync.Mutex
	clients map[string]*http.Client
}

func newPeerClients(tlsFor func(string) *tls.Config) *peerClients {
	return &peerClients{tlsFor: tlsFor, clients: map[string]*http.Client{}}
}

// client returns the client for ep.
func (p *peerClients) client(ep transfer.MirrorEndpoint) *http.Client {
	key := ""
	if ep.TLS {
		key = "tls:" + serverName(ep)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.clients[key]; c != nil {
		return c
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: peerDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: peerHeaderTimeout,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	}
	if ep.TLS {
		var cfg *tls.Config
		if p.tlsFor != nil {
			cfg = p.tlsFor(serverName(ep))
		}
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			cfg = cfg.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = serverName(ep)
		}
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		tr.TLSClientConfig = cfg
	}
	c := &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	p.clients[key] = c
	return c
}

func serverName(ep transfer.MirrorEndpoint) string {
	if ep.ServerName != "" {
		return ep.ServerName
	}
	return ep.Host
}

// do sends method to ep's listener at escapedPath (below the host, already
// escaped) with the peer key and the prefill origin. h is copied first.
func (p *peerClients) do(ctx context.Context, ep transfer.MirrorEndpoint, method, escapedPath, rawQuery string, h http.Header, peerKey string) (*http.Response, error) {
	scheme := "http"
	if ep.TLS {
		scheme = "https"
	}
	u := scheme + "://" + net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)) + escapedPath
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, u, http.NoBody)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+peerKey)
	req.Header.Set(mirror.HeaderOrigin, mirror.PrefillOrigin)
	resp, err := p.client(ep).Do(req)
	if err != nil {
		// A *url.Error repeats the URL; keep the cause only.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	return resp, nil
}

func (p *peerClients) closeIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		c.CloseIdleConnections()
	}
}

// mirrorPath is the escaped listener path of key (a path below /<source>/).
func mirrorPath(source, key string) string {
	return (&url.URL{Path: listenerPrefix + source + "/" + key}).EscapedPath()
}

// applyFillsLocked starts the fills not yet held. A fill is identified by
// its run and source. Called with s.mu held.
func (s *Service) applyFillsLocked(fills []transfer.MirrorFill) {
	ids := make([]string, len(fills))
	byID := map[string]transfer.MirrorFill{}
	for i, f := range fills {
		id := f.RunID + "\x00" + f.Source
		ids[i] = id
		if _, ok := byID[id]; !ok {
			byID[id] = f
		}
	}
	for _, id := range s.fills.sync(ids) {
		f := byID[id]
		ctx, cancel := context.WithCancel(s.ctx)
		j := &job[transfer.MirrorFillResult]{cancel: cancel, result: transfer.MirrorFillResult{RunID: f.RunID, Source: f.Source, State: stateRunning}}
		s.fills.byID[id] = j
		cfg := s.cfg.Load()
		s.goLocked(func() {
			defer cancel()
			s.runFill(ctx, id, j, f, cfg)
		})
	}
}

// runFill takes each path of f: already stored → done; else from the holder
// through the source's adapter (so its hash checks apply); else from the
// upstream when internet is on; else failed. Progress goes to the report.
func (s *Service) runFill(ctx context.Context, id string, j *job[transfer.MirrorFillResult], f transfer.MirrorFill, cfg *config) {
	res := j.result
	update := func() {
		s.mu.Lock()
		s.fills.set(id, j, res)
		s.mu.Unlock()
	}
	sv := cfg.sources[f.Source]
	if sv == nil {
		res.State, res.Code, res.Failed = stateFailed, codeSourceUnknown, len(f.Paths)
		update()
		return
	}
	var fromHolder http.Handler
	if f.Holder.Host != "" && f.Holder.Port > 0 {
		get := func(ctx context.Context, src mirror.Source, key string, h http.Header) (*http.Response, error) {
			return s.peers.do(ctx, f.Holder, http.MethodGet, mirrorPath(src.Name, key), "", h, cfg.peerKey)
		}
		fromHolder = sv.adapter.Handler(mirror.Env{Source: sv.src, Cache: mirror.NewPeerCache(s.st, get), Origin: store.OriginPrefill})
	}
	for _, p := range f.Paths {
		if ctx.Err() != nil {
			return // the fill left the document or the service closes
		}
		if s.fillPath(ctx, sv, fromHolder, p) {
			res.Done++
		} else {
			res.Failed++
		}
		update()
	}
	res.State = stateDone
	update()
}

// fillPath stores one path of sv and reports whether it is stored.
func (s *Service) fillPath(ctx context.Context, sv *served, fromHolder http.Handler, p string) bool {
	if s.stored(sv.src.Name, p) {
		return true
	}
	if fromHolder != nil && s.fetchThrough(ctx, fromHolder, p) && s.stored(sv.src.Name, p) {
		return true
	}
	return s.effectiveInternet() && s.fetchThrough(ctx, sv.prefill, p) && s.stored(sv.src.Name, p)
}

// stored reports whether key is in the store, marking it prefill (a fill is
// part of a prefill run).
func (s *Service) stored(source, key string) bool {
	if _, ok := s.st.Lookup(source, key); !ok {
		return false
	}
	if err := s.st.MarkOrigin(source, key, store.OriginPrefill); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Debug("mirror: marking a filled entry as prefill failed", "source", source, "error", err)
	}
	return true
}

// fetchThrough runs a GET of path on an adapter handler, discarding the
// body, and reports whether it answered 200 in full. A handler that aborts
// (a hash mismatch after the first byte) or panics is a failure.
func (s *Service) fetchThrough(ctx context.Context, h http.Handler, path string) (ok bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, (&url.URL{Path: "/" + path}).EscapedPath(), http.NoBody)
	if err != nil {
		return false
	}
	w := &discardWriter{header: http.Header{}}
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				slog.Error("mirror: adapter panicked during a fill", "panic", panicType(p))
			}
			ok = false
		}
	}()
	h.ServeHTTP(w, req)
	return w.status == http.StatusOK
}

func panicType(p any) string {
	if e, ok := p.(error); ok {
		return e.Error()
	}
	return "non-error panic"
}

// discardWriter is the ResponseWriter of a fill: it keeps the status and
// drops the body.
type discardWriter struct {
	header http.Header
	status int
}

func (d *discardWriter) Header() http.Header { return d.header }

func (d *discardWriter) WriteHeader(code int) {
	if d.status == 0 {
		d.status = code
	}
}

func (d *discardWriter) Write(b []byte) (int, error) {
	if d.status == 0 {
		d.status = http.StatusOK
	}
	return len(b), nil
}

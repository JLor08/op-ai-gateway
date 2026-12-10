// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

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
	"strconv"
	"sync"
	"time"
)

// Listener timeouts. There is deliberately no global read or write timeout: a
// chunk may take long on a slow link. A stalled body is cut by
// bodyIdleTimeout, which is re-armed on every read.
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 60 * time.Second
	bodyIdleTimeout   = 60 * time.Second
	shutdownTimeout   = 10 * time.Second
	maxHeaderBytes    = 64 << 10
)

// meshPrefix is the NetBird mesh range (RFC 6598 shared address space).
var meshPrefix = netip.MustParsePrefix("100.64.0.0/10")

// listenerState is the storage listener; guarded by mu.
type listenerState struct {
	mu      sync.Mutex
	ctx     context.Context
	started bool // Start was called and Close/ctx did not end it
	srv     *http.Server
	ln      net.Listener
}

// Start binds ListenHost:ListenPort and serves the upload API through
// meshOrLoopbackOnly: TLS (min 1.2) with the gateway-issued leaf once one is
// loaded, else plaintext to mesh or loopback peers only. An empty ListenHost
// binds all interfaces, announced at Warn; the host is fixed for the
// process's life. A failed bind is returned and retried by the rescan loop.
// The listener stops when ctx ends or Close is called.
func (s *Server) Start(ctx context.Context) error {
	l := &s.lis
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.started {
		return errors.New("storage: listener already started")
	}
	if s.isClosing() {
		return errors.New("storage: server closed")
	}
	l.started, l.ctx = true, ctx
	s.tlsMode.Store(s.leafLoaded())
	if s.opts.ListenHost == "" {
		slog.Warn("storage listener binds all interfaces; set storage_listen to narrow it",
			"port", s.opts.ListenPort)
	}
	go func() {
		select {
		case <-ctx.Done():
			s.stopListener()
		case <-s.stop:
		}
	}()
	return s.bindLocked()
}

// ReloadCert re-reads the leaf (Options.ReloadLeaf) and, once one is loaded,
// serves every new connection TLS. It never rebinds or waits; connections
// accepted before stay as they are (plaintext ones are mesh or loopback
// peers). GetCertificate reads the live leaf, so a renewal needs nothing.
func (s *Server) ReloadCert() {
	if s.opts.ReloadLeaf != nil {
		if err := s.opts.ReloadLeaf(); err != nil {
			slog.Debug("storage: leaf reload failed; keeping the current one", "error", err)
		}
	}
	if s.leafLoaded() && !s.tlsMode.Swap(true) {
		slog.Info("storage listener now serves TLS")
	}
}

func (s *Server) leafLoaded() bool {
	return s.opts.LeafLoaded != nil && s.opts.GetCertificate != nil && s.opts.LeafLoaded()
}

// connTLS is the per-connection TLS decision of meshOrLoopbackOnly: a config
// while a leaf is loaded, nil for plaintext.
func (s *Server) connTLS() *tls.Config {
	if !s.tlsMode.Load() {
		return nil
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: s.opts.GetCertificate,
		NextProtos:     []string{"http/1.1"},
	}
}

// retryListen binds again after a failed bind or a listener that died
// (called from the rescan loop).
func (s *Server) retryListen() {
	l := &s.lis
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.started || l.srv != nil || l.ctx.Err() != nil || s.isClosing() {
		return
	}
	if err := s.bindLocked(); err != nil {
		slog.Warn("storage listener bind retry failed", "error", err)
	}
}

// bindLocked binds and serves the listener.
func (s *Server) bindLocked() error {
	l := &s.lis
	ln, err := net.Listen("tcp", net.JoinHostPort(s.opts.ListenHost, strconv.Itoa(s.opts.ListenPort)))
	if err != nil {
		s.listening.Store(false)
		return err
	}
	srv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	l.srv, l.ln = srv, ln
	s.listening.Store(true)
	go func() {
		err := srv.Serve(meshOrLoopbackOnly(ln, s.connTLS))
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		slog.Error("storage listener stopped; retrying later", "error", err)
		l.mu.Lock()
		if l.srv == srv {
			l.srv, l.ln = nil, nil
			s.listening.Store(false)
		}
		l.mu.Unlock()
	}()
	slog.Info("storage listener started", "addr", ln.Addr().String(), "tls", s.tlsMode.Load())
	return nil
}

// stopListener ends the listener for good (ctx done or Close): graceful for
// shutdownTimeout, then closed hard (an interrupted PUT is resumable).
func (s *Server) stopListener() {
	l := &s.lis
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = false
	if l.srv == nil {
		return
	}
	srv, ln := l.srv, l.ln
	l.srv, l.ln = nil, nil
	s.listening.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
	// Shutdown only closes listeners Serve has registered already.
	_ = ln.Close()
}

// listenAddr is the bound address ("" when not listening); for tests.
func (s *Server) listenAddr() string {
	l := &s.lis
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ln == nil {
		return ""
	}
	return l.ln.Addr().String()
}

// meshOrLoopbackOnly wraps the raw listener and decides per accepted
// connection: when tlsConfig returns a config the connection is served TLS
// (any peer; the bearer secret and TLS protect it); otherwise it is served
// plaintext only when its local and remote IPs are both in the NetBird mesh
// (100.64.0.0/10) or both loopback, and closed at once in every other case.
func meshOrLoopbackOnly(l net.Listener, tlsConfig func() *tls.Config) net.Listener {
	return &meshFilter{Listener: l, tlsConfig: tlsConfig}
}

type meshFilter struct {
	net.Listener
	tlsConfig func() *tls.Config
}

func (m *meshFilter) Accept() (net.Conn, error) {
	for {
		c, err := m.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if cfg := m.tlsConfig(); cfg != nil {
			return tls.Server(c, cfg), nil
		}
		if peerAllowed(c.LocalAddr(), c.RemoteAddr()) {
			return c, nil
		}
		slog.Debug("storage listener refused a plaintext connection from outside the mesh", "remote", c.RemoteAddr().String())
		_ = c.Close()
	}
}

func peerAllowed(local, remote net.Addr) bool {
	l, ok := addrIP(local)
	if !ok {
		return false
	}
	r, ok := addrIP(remote)
	if !ok {
		return false
	}
	if l.IsLoopback() && r.IsLoopback() {
		return true
	}
	return meshPrefix.Contains(l) && meshPrefix.Contains(r)
}

func addrIP(a net.Addr) (netip.Addr, bool) {
	if a == nil {
		return netip.Addr{}, false
	}
	if t, ok := a.(*net.TCPAddr); ok {
		ip, ok := netip.AddrFromSlice(t.IP)
		return ip.Unmap(), ok
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap(), true
}

// handler is the upload and copy API, plus the mirror when one is set.
func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uploads/{job}", s.handleStatus)
	mux.HandleFunc("PUT /v1/uploads/{job}/files/{index}", s.handlePut)
	mux.HandleFunc("GET /v1/copies/{job}/files/{index}", s.handleCopy)
	if s.opts.Mirror != nil {
		mux.Handle("/v1/mirror/", s.opts.Mirror)
	}
	return mux
}

type apiError struct {
	Code          string `json:"code"`
	ReceivedBytes *int64 `json:"received_bytes,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// session returns the authorized session of the request, or writes 404 (no
// such session in the document) or 401 (wrong secret) and returns nil. No
// other session state is revealed before the secret is checked.
func (s *Server) session(w http.ResponseWriter, r *http.Request) *uploadSession {
	s.mu.Lock()
	u := s.uploads[r.PathValue("job")]
	s.mu.Unlock()
	if u == nil {
		writeJSON(w, http.StatusNotFound, apiError{Code: errUploadSessionUnknown})
		return nil
	}
	if !u.authorized(r.Header.Get("Authorization")) {
		writeJSON(w, http.StatusUnauthorized, apiError{Code: errUploadUnauthorized})
		return nil
	}
	return u
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	u := s.session(w, r)
	if u == nil {
		return
	}
	writeJSON(w, http.StatusOK, u.status())
}

type chunkResponse struct {
	ReceivedBytes int64 `json:"received_bytes"`
	Complete      bool  `json:"complete"`
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	u := s.session(w, r)
	if u == nil {
		return
	}
	bad := func() { writeJSON(w, http.StatusBadRequest, apiError{Code: errUploadInvalidRequest}) }
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || idx < 0 || idx >= len(u.files) {
		bad()
		return
	}
	q := r.URL.Query()
	if len(q["offset"]) != 1 {
		bad()
		return
	}
	offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		bad()
		return
	}
	if r.ContentLength > UploadChunkBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, apiError{Code: errUploadChunkTooLarge})
		return
	}
	body := &idleReader{r: http.MaxBytesReader(w, r.Body, UploadChunkBytes), rc: http.NewResponseController(w)}

	if !u.begin() {
		// The session left the document while the request was routed.
		writeJSON(w, http.StatusNotFound, apiError{Code: errUploadSessionUnknown})
		return
	}
	defer u.end()
	f := u.files[idx]
	select {
	case f.slot <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	res, finalize := s.putChunk(u, f, offset, body, r.ContentLength)
	<-f.slot
	if finalize && u.begin() {
		s.spawnFinalize(u)
	}
	if res.status == http.StatusOK {
		writeJSON(w, http.StatusOK, chunkResponse{ReceivedBytes: res.received, Complete: res.complete})
		return
	}
	e := apiError{Code: res.code, ErrorCode: res.jobCode}
	if res.code == errUploadOffsetMismatch {
		rb := res.received
		e.ReceivedBytes = &rb
	}
	writeJSON(w, res.status, e)
}

// idleReader re-arms the connection's read deadline before every read, so a
// body that stops flowing fails after bodyIdleTimeout instead of holding the
// file's slot forever.
type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i *idleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(bodyIdleTimeout))
	return i.r.Read(p)
}

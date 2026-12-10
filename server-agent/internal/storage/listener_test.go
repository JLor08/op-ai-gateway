// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// pipeConn is one end of a net.Pipe that reports the given addresses.
type pipeConn struct {
	net.Conn
	local, remote net.Addr
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.local }
func (c *pipeConn) RemoteAddr() net.Addr { return c.remote }

// chanListener hands out queued connections.
type chanListener struct{ ch chan net.Conn }

func (l *chanListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *chanListener) Close() error   { return nil }
func (l *chanListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4zero} }

func tcp(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 8700} }

func TestPlaintextListenerRefusesLANPeer(t *testing.T) {
	cases := []struct {
		local, remote string
		served        bool
	}{
		{"192.168.1.10", "192.168.1.5", false},
		{"127.0.0.1", "127.0.0.1", true},
		{"100.64.0.1", "100.64.1.2", true},
		{"100.127.255.254", "100.100.1.1", true},
		{"::1", "::1", true},
		{"::ffff:100.64.0.1", "::ffff:100.64.1.2", true},
		{"100.64.0.1", "127.0.0.1", false},  // mixed
		{"127.0.0.1", "192.168.1.5", false}, // loopback bind, LAN peer
		{"100.64.0.1", "192.168.1.5", false},
		{"100.128.0.1", "100.128.0.2", false}, // just outside 100.64.0.0/10
		{"0.0.0.0", "10.0.0.1", false},
	}
	for _, c := range cases {
		inner := &chanListener{ch: make(chan net.Conn, 2)}
		l := meshOrLoopbackOnly(inner, func() *tls.Config { return nil })
		mine, theirs := net.Pipe()
		inner.ch <- &pipeConn{Conn: mine, local: tcp(c.local), remote: tcp(c.remote)}
		// A sentinel allowed connection proves a refused one was skipped.
		sentinel, _ := net.Pipe()
		inner.ch <- &pipeConn{Conn: sentinel, local: tcp("127.0.0.1"), remote: tcp("127.0.0.1")}
		got, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if served := got.(*pipeConn).Conn == mine; served != c.served {
			t.Errorf("%s <- %s: served=%v, want %v", c.local, c.remote, served, c.served)
		}
		if !c.served {
			// The refused connection is closed: the peer sees EOF/closed.
			_ = theirs.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := theirs.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s <- %s: refused connection not closed (%v)", c.local, c.remote, err)
			}
		}
		_ = theirs.Close()
		close(inner.ch)
	}
}

// In TLS mode every connection, a LAN peer's included, is handed out as a
// TLS server connection: plaintext is impossible from anywhere.
func TestTLSModeWrapsEveryConnection(t *testing.T) {
	inner := &chanListener{ch: make(chan net.Conn, 2)}
	var tlsOn atomic.Bool
	l := meshOrLoopbackOnly(inner, func() *tls.Config {
		if !tlsOn.Load() {
			return nil
		}
		return &tls.Config{MinVersion: tls.VersionTLS12}
	})
	lan, _ := net.Pipe()
	inner.ch <- &pipeConn{Conn: lan, local: tcp("192.168.1.10"), remote: tcp("192.168.1.5")}
	tlsOn.Store(true)
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*tls.Conn); !ok {
		t.Fatalf("LAN connection in TLS mode served as %T", c)
	}
	loop, _ := net.Pipe()
	inner.ch <- &pipeConn{Conn: loop, local: tcp("127.0.0.1"), remote: tcp("127.0.0.1")}
	if c, _ := l.Accept(); func() bool { _, ok := c.(*tls.Conn); return !ok }() {
		t.Fatalf("loopback connection in TLS mode served as %T", c)
	}
	close(inner.ch)
}

func TestListenerBindIsRetried(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := busy.Addr().(*net.TCPAddr).Port
	e := newUploadEnv(t)
	e.s.opts.ListenHost, e.s.opts.ListenPort = "127.0.0.1", port
	if err := e.s.Start(context.Background()); err == nil {
		t.Fatal("bind on a busy port succeeded")
	}
	if e.s.Caps().Listening {
		t.Fatal("listening after a failed bind")
	}
	e.s.retryListen() // still busy: stays down
	if e.s.Caps().Listening {
		t.Fatal("listening while the port is still busy")
	}
	_ = busy.Close()
	e.s.retryListen()
	if !e.s.Caps().Listening {
		t.Fatal("bind not retried")
	}
}

func TestPlaintextListenerServesLoopback(t *testing.T) {
	e := newUploadEnv(t)
	e.s.opts.ListenHost, e.s.opts.ListenPort = "127.0.0.1", 0
	if err := e.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := e.s.Caps(); !c.Listening || c.TLS {
		t.Fatalf("caps: %+v", c)
	}
	resp, err := http.Get("http://" + e.s.listenAddr() + "/v1/uploads/job-x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 404 || string(body) != "{\"code\":\"upload.session_unknown\"}\n" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if err := e.s.Start(context.Background()); err == nil {
		t.Fatal("second Start accepted")
	}
	e.s.Close()
	if e.s.Caps().Listening {
		t.Fatal("still listening after Close")
	}
}

func TestListenerStopsWithContext(t *testing.T) {
	e := newUploadEnv(t)
	e.s.opts.ListenHost, e.s.opts.ListenPort = "127.0.0.1", 0
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	waitFor(t, func() bool { return !e.s.Caps().Listening })
}

func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "storage.test"},
		DNSNames:     []string{"storage.test"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

func TestTLSListenerServesWithLeaf(t *testing.T) {
	cert, pool := selfSignedCert(t)
	var loaded atomic.Bool
	reloads := 0
	s, err := New(Options{
		ModelsDir:  t.TempDir(),
		ListenHost: "127.0.0.1",
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			if !loaded.Load() {
				return nil, errors.New("no leaf")
			}
			return &cert, nil
		},
		LeafLoaded: loaded.Load,
		ReloadLeaf: func() error { reloads++; loaded.Store(true); return nil },
		freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	addr := s.listenAddr()
	if c := s.Caps(); !c.Listening || c.TLS {
		t.Fatalf("before the leaf: %+v", c)
	}

	// A leaf arrives: new connections are served TLS on the same listener.
	s.ReloadCert()
	if reloads != 1 {
		t.Fatalf("leaf reloads = %d", reloads)
	}
	if c := s.Caps(); !c.Listening || !c.TLS || s.listenAddr() != addr {
		t.Fatalf("after the leaf: %+v addr %s (was %s)", c, s.listenAddr(), addr)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "storage.test", MinVersion: tls.VersionTLS12}}}
	resp, err := client.Get("https://" + addr + "/v1/uploads/job-x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 || resp.TLS == nil {
		t.Fatalf("TLS request: %d %v", resp.StatusCode, resp.TLS)
	}
	// Plaintext is no longer spoken.
	plain := &http.Client{Timeout: 2 * time.Second}
	if resp, err := plain.Get("http://" + addr + "/v1/uploads/job-x"); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("plaintext answered %d on the TLS listener", resp.StatusCode)
		}
	}
	// TLS 1.1 is refused.
	old := &tls.Config{RootCAs: pool, ServerName: "storage.test", MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}
	if c, err := tls.Dial("tcp", addr, old); err == nil {
		_ = c.Close()
		t.Fatal("TLS 1.1 accepted")
	}
	// A further reload keeps the TLS listener as it is.
	s.ReloadCert()
	if c := s.Caps(); !c.TLS || s.listenAddr() != addr {
		t.Fatalf("second reload: %+v", c)
	}
}

func TestStartWithLeafServesTLSAtOnce(t *testing.T) {
	cert, pool := selfSignedCert(t)
	s, err := New(Options{
		ModelsDir:      t.TempDir(),
		ListenHost:     "127.0.0.1",
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil },
		LeafLoaded:     func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.Caps().TLS {
		t.Fatal("TLS not reported")
	}
	c, err := tls.Dial("tcp", s.listenAddr(), &tls.Config{RootCAs: pool, ServerName: "storage.test", MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

// TestListenerMountsMirror: Options.Mirror is mounted at /v1/mirror/ on the
// same listener and under the same transport rule as the other routes:
// plaintext for loopback peers before a leaf, TLS only once one is loaded.
func TestListenerMountsMirror(t *testing.T) {
	cert, pool := selfSignedCert(t)
	var loaded atomic.Bool
	var hits atomic.Int32
	var lastPath atomic.Value
	mirror := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	})
	s, err := New(Options{
		ModelsDir:  t.TempDir(),
		ListenHost: "127.0.0.1",
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &cert, nil
		},
		LeafLoaded: loaded.Load,
		Mirror:     mirror,
		freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	addr := s.listenAddr()

	resp, err := http.Get("http://" + addr + "/v1/mirror/x/y")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot || hits.Load() != 1 || lastPath.Load() != "/v1/mirror/x/y" {
		t.Fatalf("plaintext loopback: %d, hits %d, path %v", resp.StatusCode, hits.Load(), lastPath.Load())
	}
	// The other routes are unaffected.
	if resp, err := http.Get("http://" + addr + "/v1/uploads/job-x"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("uploads route: %v %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}

	loaded.Store(true)
	s.ReloadCert()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "storage.test", MinVersion: tls.VersionTLS12}}}
	resp, err = client.Get("https://" + addr + "/v1/mirror/x/y")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot || resp.TLS == nil || hits.Load() != 2 {
		t.Fatalf("TLS: %d, tls %v, hits %d", resp.StatusCode, resp.TLS != nil, hits.Load())
	}
	plain := &http.Client{Timeout: 2 * time.Second}
	if resp, err := plain.Get("http://" + addr + "/v1/mirror/x/y"); err == nil {
		_ = resp.Body.Close()
	}
	if hits.Load() != 2 {
		t.Fatal("a plaintext request reached the mirror on the TLS listener")
	}
}

// TestListenerWithoutMirror: no handler, no route.
func TestListenerWithoutMirror(t *testing.T) {
	e := newUploadEnv(t)
	e.s.opts.ListenHost, e.s.opts.ListenPort = "127.0.0.1", 0
	if err := e.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + e.s.listenAddr() + "/v1/mirror/x/y")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

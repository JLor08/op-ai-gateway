// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/portal"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Transport limits of the storage listener relay. There is deliberately no
// overall request timeout: an 8 MiB chunk over a slow link may take minutes.
// The browser request's context bounds it, the dial and handshake are
// bounded, and the listener must answer within the response-header timeout
// once the chunk is written.
const (
	storageListenerDialTimeout      = 10 * time.Second
	storageListenerTLSTimeout       = 10 * time.Second
	storageListenerResponseTimeout  = 2 * time.Minute
	storageListenerIdleConnTimeout  = 90 * time.Second
	storageListenerMaxTransports    = 64
	storageListenerMaxResponseBytes = 1 << 20
)

// errStorageAgentUnreachable is a relay that never got an HTTP answer from
// the listener: dial, TLS (including a certificate that does not verify for
// the server name) or connection failure.
var errStorageAgentUnreachable = errors.New("storage listener unreachable")

// storageListenerError is a non-200 answer of the storage listener, with the
// fields of its JSON error body (server-agent/internal/storage/listener.go
// apiError).
type storageListenerError struct {
	Status        int
	Code          string
	ReceivedBytes *int64
	ErrorCode     string
}

func (e *storageListenerError) Error() string {
	return fmt.Sprintf("storage listener answered %d %s", e.Status, e.Code)
}

// uploadChunkResult is the listener's answer to an accepted chunk.
type uploadChunkResult struct {
	ReceivedBytes int64 `json:"received_bytes"`
	Complete      bool  `json:"complete"`
}

// storageListenerClient relays upload requests to storage listeners. TLS
// transports are cached per (server name, CA-bundle digest) -- a rotated
// bundle gets a fresh transport -- and bounded; each verifies the listener's
// certificate for the server name against the system roots plus the
// gateway's CA bundle. Plaintext (mesh or loopback only, decided by the
// portal) shares one transport. No transport ever reads a proxy from the
// environment: listeners are reached directly.
type storageListenerClient struct {
	caBundle func(context.Context) (string, error)

	mu         sync.Mutex
	transports map[storageTransportKey]*http.Transport
	order      []storageTransportKey
	plain      *http.Transport
}

type storageTransportKey struct {
	serverName string
	bundle     [sha256.Size]byte
}

func newStorageListenerClient(caBundle func(context.Context) (string, error)) *storageListenerClient {
	return &storageListenerClient{caBundle: caBundle, transports: map[storageTransportKey]*http.Transport{}}
}

func baseStorageTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: storageListenerDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   storageListenerTLSTimeout,
		ResponseHeaderTimeout: storageListenerResponseTimeout,
		IdleConnTimeout:       storageListenerIdleConnTimeout,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     false,
	}
}

// internalCABundle reads the gateway CA bundle ("" when there is no internal
// CA, so the listener's leaf must chain to a system root).
func (c *storageListenerClient) internalCABundle(ctx context.Context) (string, error) {
	if c.caBundle == nil {
		return "", nil
	}
	b, err := c.caBundle(ctx)
	switch {
	case err == nil:
		return b, nil
	case errors.Is(err, portal.ErrCertificateNotFound):
		// No internal CA: the listener's leaf must chain to a system root.
		return "", nil
	default:
		return "", fmt.Errorf("read the gateway CA bundle: %w", err)
	}
}

// newStorageTLSTransport builds a transport that verifies the listener's leaf
// for serverName against the system roots plus the internal CA bundle.
func newStorageTLSTransport(serverName, bundle string) *http.Transport {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if bundle != "" {
		roots.AppendCertsFromPEM([]byte(bundle))
	}
	tr := baseStorageTransport()
	tr.TLSClientConfig = &tls.Config{ServerName: serverName, RootCAs: roots, MinVersion: tls.VersionTLS12}
	return tr
}

// evictOldestTransportLocked drops the least recently used transport once the
// cache is full. The caller holds c.mu.
func (c *storageListenerClient) evictOldestTransportLocked() {
	if len(c.order) < storageListenerMaxTransports {
		return
	}
	oldest := c.order[0]
	c.order = c.order[1:]
	if old, ok := c.transports[oldest]; ok {
		old.CloseIdleConnections()
		delete(c.transports, oldest)
	}
}

// transport returns the transport for t.
func (c *storageListenerClient) transport(ctx context.Context, t portal.StorageListenerTarget) (*http.Transport, error) {
	if !t.TLS {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.plain == nil {
			c.plain = baseStorageTransport()
		}
		return c.plain, nil
	}
	if t.ServerName == "" {
		return nil, errStorageAgentUnreachable
	}
	bundle, err := c.internalCABundle(ctx)
	if err != nil {
		return nil, err
	}
	key := storageTransportKey{serverName: t.ServerName, bundle: sha256.Sum256([]byte(bundle))}
	c.mu.Lock()
	defer c.mu.Unlock()
	if tr, ok := c.transports[key]; ok {
		// Least recently used order: a hit moves the key to the back.
		if i := slices.Index(c.order, key); i >= 0 {
			c.order = append(slices.Delete(c.order, i, i+1), key)
		}
		return tr, nil
	}
	tr := newStorageTLSTransport(t.ServerName, bundle)
	c.evictOldestTransportLocked()
	c.transports[key] = tr
	c.order = append(c.order, key)
	return tr, nil
}

// do sends req over t's transport with the session bearer and reads a
// bounded answer: the body of a 200, else a *storageListenerError.
func (c *storageListenerClient) do(ctx context.Context, t portal.StorageListenerTarget, req *http.Request) ([]byte, error) {
	tr, err := c.transport(ctx, t)
	if err != nil {
		return nil, err
	}
	// The response-header timeout bounds the wait for the answer; reading
	// its (small) body gets the same bound so a listener that stalls after
	// its headers cannot hold the request.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req = req.WithContext(rctx)
	req.Header.Set("Authorization", "Bearer "+t.Secret)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errStorageAgentUnreachable
	}
	defer resp.Body.Close()
	stop := time.AfterFunc(storageListenerResponseTimeout, cancel)
	defer stop.Stop()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, storageListenerMaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errStorageAgentUnreachable
	}
	if len(raw) > storageListenerMaxResponseBytes {
		return nil, &storageListenerError{Status: http.StatusBadGateway}
	}
	if resp.StatusCode == http.StatusOK {
		return raw, nil
	}
	le := &storageListenerError{Status: resp.StatusCode}
	var body struct {
		Code          string `json:"code"`
		ReceivedBytes *int64 `json:"received_bytes"`
		ErrorCode     string `json:"error_code"`
	}
	if json.Unmarshal(raw, &body) == nil {
		le.Code, le.ReceivedBytes, le.ErrorCode = body.Code, body.ReceivedBytes, body.ErrorCode
	}
	return nil, le
}

func (c *storageListenerClient) uploadURL(t portal.StorageListenerTarget, jobID string) string {
	return t.BaseURL + "/v1/uploads/" + url.PathEscape(jobID)
}

// PutChunk streams one chunk of n bytes from body to the listener at the
// given file index and offset. body is read as the request is written,
// never buffered.
func (c *storageListenerClient) PutChunk(ctx context.Context, t portal.StorageListenerTarget, jobID string, index int, offset int64, body io.Reader, n int64) (uploadChunkResult, error) {
	u := c.uploadURL(t, jobID) + "/files/" + strconv.Itoa(index) + "?offset=" + strconv.FormatInt(offset, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, io.NopCloser(body))
	if err != nil {
		return uploadChunkResult{}, err
	}
	req.ContentLength = n
	if n == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	raw, err := c.do(ctx, t, req)
	if err != nil {
		return uploadChunkResult{}, err
	}
	var res uploadChunkResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return uploadChunkResult{}, &storageListenerError{Status: http.StatusBadGateway}
	}
	return res, nil
}

// Status reads the upload's status document from the listener (files with
// their received bytes, state and error code), returned as the listener
// wrote it.
func (c *storageListenerClient) Status(ctx context.Context, t portal.StorageListenerTarget, jobID string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.uploadURL(t, jobID), http.NoBody)
	if err != nil {
		return nil, err
	}
	raw, err := c.do(ctx, t, req)
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, &storageListenerError{Status: http.StatusBadGateway}
	}
	return json.RawMessage(raw), nil
}

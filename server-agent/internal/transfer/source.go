// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/gwapi"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const transfersPath = "/api/agent/v1/transfers"

// sameETag reports whether a and b name the same document; an empty etag
// never matches, so a document without one is always treated as changed.
func sameETag(a, b string) bool { return a != "" && a == b }

// writeCacheFile is writeFileAtomic behind a var so a test can inject a failure.
var writeCacheFile = writeFileAtomic

// writeFileAtomic atomically (over)writes path with data: a dot-prefixed temp
// file created in the target directory, chmod 0600, renamed into place. A
// failure leaves whatever was at path untouched.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

// GatewaySource fetches the transfer document from
// GET /api/agent/v1/transfers with ETag-based conditional GETs and keeps the
// last good document in a disk cache. Like the runtime-config source, every
// non-200 answer, transport error or unparseable body keeps the last
// known-good document: Load returns it with changed=false and a nil error, so
// no bad answer ever tears down running transfers. The etag tracked and sent
// as If-None-Match is the document's own "etag" field, the only etag a
// WS-pushed document carries.
type GatewaySource struct {
	base  string
	token string
	http  *http.Client

	cachePath string
	cacheKey  []byte // seals copy secrets in the cache; empty = plaintext 0600

	mu            sync.Mutex
	cached        Document
	etag          string
	held          bool // a document is held: from the cache, a 200 or a valid push
	loggedMissing bool // a 404 was logged; reset by any non-404 answer
}

// NewGatewaySource builds a GatewaySource. The cache at cachePath, when present
// and parseable, is loaded immediately as the last-known-good document, before
// any gateway contact. A nil client gets a 30 s timeout.
func NewGatewaySource(gatewayURL, token string, client *http.Client, cachePath string, cacheKey []byte) *GatewaySource {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	s := &GatewaySource{
		base:      gwapi.TrimBase(gatewayURL),
		token:     token,
		http:      client,
		cachePath: cachePath,
		cacheKey:  cacheKey,
	}
	if doc, ok := loadCachedDocument(cachePath, cacheKey); ok {
		s.cached = doc
		s.etag = doc.ETag
		s.held = true
	}
	return s
}

// loadCachedDocument reads path as the initial last-known-good document. A
// missing, unreadable or corrupt cache just means none yet.
func loadCachedDocument(path string, key []byte) (Document, bool) {
	if path == "" {
		return Document{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Document{}, false
	}
	doc, err := parseDocument(raw)
	if err != nil {
		slog.Debug("transfer: disk cache parse failed; ignoring stale cache")
		return Document{}, false
	}
	return openCacheSecrets(doc, key), true
}

// Load fetches the document. Every non-200 outcome returns (current, false, nil).
func (s *GatewaySource) Load(ctx context.Context) (Document, bool, error) {
	s.mu.Lock()
	knownETag := s.etag
	current := s.cached
	s.mu.Unlock()

	ep := &gwapi.Endpoint{Base: s.base, Token: s.token, Client: s.http}
	resp, err := ep.GetConditional(ctx, transfersPath, knownETag)
	if err != nil {
		slog.Debug("transfer: gateway document fetch failed; keeping current document", "error", err)
		return current, false, nil
	}
	defer gwapi.DrainLimited(resp)

	switch resp.StatusCode {
	case http.StatusNotModified:
		s.clearMissingFlag()
		return current, false, nil
	case http.StatusNotFound:
		s.warnMissingOnce()
		return current, false, nil
	case http.StatusOK:
	default:
		slog.Debug("transfer: gateway document fetch returned unexpected status; keeping current document", "status", resp.StatusCode)
		return current, false, nil
	}
	s.clearMissingFlag()

	raw, err := io.ReadAll(gwapi.LimitReader(resp))
	if err != nil {
		slog.Debug("transfer: gateway document read failed; keeping current document", "error", err)
		return current, false, nil
	}
	doc, err := parseDocument(raw)
	if err != nil {
		slog.Debug("transfer: gateway document parse failed; keeping current document", "error", err)
		return current, false, nil
	}
	changed := !sameETag(doc.ETag, knownETag)
	s.persist(doc)
	return doc, changed, nil
}

// ApplyPushed adopts a WS-pushed full document. An equal etag is changed=false,
// not an error. A malformed document returns a non-nil error with the held
// document unchanged and changed=false.
func (s *GatewaySource) ApplyPushed(raw []byte) (Document, bool, error) {
	doc, err := parseDocument(raw)
	if err != nil {
		s.mu.Lock()
		current := s.cached
		s.mu.Unlock()
		return current, false, err
	}
	s.mu.Lock()
	knownETag := s.etag
	s.mu.Unlock()
	if sameETag(doc.ETag, knownETag) {
		return doc, false, nil
	}
	s.persist(doc)
	return doc, true, nil
}

// Held reports whether a real document is held (loaded from the cache or
// received in a 200 or a valid push). Until then Load and ApplyPushed return
// the zero Document, which must never be mistaken for the gateway's desired
// state.
func (s *GatewaySource) Held() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

// persist adopts doc in memory and best-effort writes the disk cache.
func (s *GatewaySource) persist(doc Document) {
	s.mu.Lock()
	s.cached = doc
	s.etag = doc.ETag
	s.held = true
	s.mu.Unlock()

	if s.cachePath == "" {
		return
	}
	sealed, err := sealCacheSecrets(doc, s.cacheKey)
	if err != nil {
		slog.Debug("transfer: seal document for disk cache failed", "error", err)
		return
	}
	raw, err := marshalDocument(sealed)
	if err != nil {
		slog.Debug("transfer: marshal document for disk cache failed", "error", err)
		return
	}
	if err := writeCacheFile(s.cachePath, raw); err != nil {
		slog.Debug("transfer: write document disk cache failed", "error", err)
	}
}

func (s *GatewaySource) warnMissingOnce() {
	s.mu.Lock()
	already := s.loggedMissing
	s.loggedMissing = true
	s.mu.Unlock()
	if !already {
		slog.Debug("transfer: gateway transfer endpoint not found (older gateway build?); keeping current document")
	}
}

func (s *GatewaySource) clearMissingFlag() {
	s.mu.Lock()
	s.loggedMissing = false
	s.mu.Unlock()
}

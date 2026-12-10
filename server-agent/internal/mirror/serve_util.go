// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror/store"
	"strconv"
	"time"
)

// ErrIntegrityUnknown: the upstream publishes no hash for the artifact, so
// it cannot be verified and is not served.
var ErrIntegrityUnknown = errors.New("mirror: no published hash for the artifact")

const (
	// HeaderMirror carries mirror-level facts about an answer.
	HeaderMirror = "X-OP-Mirror"
	// MissOffline is the HeaderMirror value of a miss with internet off;
	// forwarders fail over on it.
	MissOffline = "miss-offline"
)

// Error codes of mirror answers. They are fixed per code; the message never
// carries an error's text (which may hold a path or a URL).
const (
	codeUpstreamFailed   = "mirror.upstream_failed"
	codeIntegrityFailed  = "mirror.integrity_failed"
	codeHostNotAllowed   = "mirror.host_not_allowed"
	codeIntegrityUnknown = "mirror.integrity_unknown"
	codeSpaceExhausted   = "mirror.space_exhausted"
	codeIOFailed         = "mirror.io_failed"
)

// ServeStream answers r with s and closes s. A complete stored blob is served
// with HEAD and Range support; a download in flight is served whole (200,
// Range ignored), with Content-Length when known. When s fails before its
// first byte the error is answered with WriteError; when it fails after
// bytes were sent, the connection is aborted (panic(http.ErrAbortHandler))
// so the client never takes a truncated body for a complete one.
func ServeStream(w http.ResponseWriter, r *http.Request, s Stream) {
	defer s.Close()
	ctype := s.ContentType()
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	if b, ok := s.(*blobStream); ok {
		http.ServeContent(w, r, "", time.Time{}, b.Blob)
		return
	}
	if size := s.Size(); size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	buf := make([]byte, copyBufSize)
	n, err := s.Read(buf)
	if err != nil && n == 0 && !errors.Is(err, io.EOF) {
		w.Header().Del("Content-Type")
		w.Header().Del("Content-Length")
		WriteError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for {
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
		n, err = s.Read(buf)
	}
}

// WriteError answers err with the mirror's status and code. ErrMissOffline
// (and ErrOffline) get a plain 404 with X-OP-Mirror: miss-offline; adapters
// that have a native "not found" answer write that themselves.
func WriteError(w http.ResponseWriter, err error) {
	var status int
	var code string
	switch {
	case errors.Is(err, ErrMissOffline), errors.Is(err, ErrOffline):
		w.Header().Set(HeaderMirror, MissOffline)
		http.Error(w, "not found", http.StatusNotFound)
		return
	case errors.Is(err, ErrHostNotAllowed):
		status, code = http.StatusBadGateway, codeHostNotAllowed
	case errors.Is(err, ErrIntegrityUnknown):
		status, code = http.StatusConflict, codeIntegrityUnknown
	case errors.Is(err, store.ErrIntegrity):
		status, code = http.StatusBadGateway, codeIntegrityFailed
	case errors.Is(err, store.ErrSpaceExhausted):
		status, code = http.StatusInsufficientStorage, codeSpaceExhausted
	case errors.Is(err, ErrUpstream):
		status, code = http.StatusBadGateway, codeUpstreamFailed
	default:
		status, code = http.StatusInternalServerError, codeIOFailed
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}

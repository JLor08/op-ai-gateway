// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror/store"
	"strconv"
	"strings"
	"time"
)

// ErrIntegrityUnknown: the upstream publishes no hash for the artifact, so
// it cannot be verified and is not served.
var ErrIntegrityUnknown = errors.New("mirror: no published hash for the artifact")

const (
	// headerContentType is the response header naming the body's media type.
	headerContentType = "Content-Type"
	// headerContentRange is the response header naming the served byte range.
	headerContentRange = "Content-Range"
	// HeaderMirror carries mirror-level facts about an answer.
	HeaderMirror = "X-OP-Mirror"
	// MissOffline is the HeaderMirror value of a miss with internet off;
	// forwarders fail over on it.
	MissOffline = "miss-offline"
	// HeaderOrigin is sent by a storage server's peer requests (prefill
	// routing and fills); with PrefillOrigin, and only from a storage peer
	// key, the answering server records what it fetches as prefill.
	HeaderOrigin  = "X-OP-Mirror-Origin"
	PrefillOrigin = "prefill"
	// HeaderHolder is on every routed answer of the internal endpoint: the
	// server id of the mirror server that answered, empty when the resolver
	// answered from its own store or upstream.
	HeaderHolder = "X-OP-Mirror-Holder"
	// HeaderSHA256 carries the lower-hex SHA-256 of the body a peer answer
	// sends; HeaderUnverified ("1") says the holder's entry was never checked
	// against a published hash. A resolver sends HeaderExpectSHA256 with the
	// hash it expects, and HeaderBase with the client-visible base URL of the
	// source (see ValidBase).
	HeaderSHA256       = "X-OP-Mirror-SHA256"
	HeaderUnverified   = "X-OP-Mirror-Unverified"
	HeaderExpectSHA256 = "X-OP-Mirror-Expect-SHA256"
	HeaderBase         = "X-OP-Mirror-Base"
	// HeaderKey carries the store key a peer request asks for.
	HeaderKey = "X-OP-Mirror-Key"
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
// with HEAD and Range support; a download in flight is served whole (200),
// with Content-Length when known, and a HEAD lets it run to completion (it
// warms the cache). A GET of a download in flight of known size with a single
// open-ended Range "bytes=N-" (a client resuming a partial file) gets 206
// from byte N once N bytes have arrived, or 416 when N is not below the
// size; any other Range, an If-Range or an unknown size is served whole. No
// Accept-Ranges is sent for a download in flight. When s fails before its
// first byte the error is answered with WriteError; when it fails after
// bytes were sent, the connection is aborted (panic(http.ErrAbortHandler)).
// The last byte read is held back until s ends cleanly, so a client never
// receives a body that looks complete (all Content-Length bytes) before s
// has succeeded.
func ServeStream(w http.ResponseWriter, r *http.Request, s Stream) {
	defer s.Close()
	ctype := s.ContentType()
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set(headerContentType, ctype)
	if b, ok := s.(*blobStream); ok {
		http.ServeContent(w, r, "", time.Time{}, b.Blob)
		return
	}
	if size := s.Size(); size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	t, inFlight := s.(*tailStream)
	if r.Method == http.MethodHead {
		if inFlight {
			t.c.keep(t.fl)
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if start, ok := resumeRange(r, s.Size()); ok && inFlight {
		serveTailRange(w, t, start)
		return
	}
	streamBody(w, s, http.StatusOK)
}

// resumeRange returns N of a request's single open-ended Range "bytes=N-",
// when the body's size is known and no If-Range asks for a validator check.
func resumeRange(r *http.Request, size int64) (int64, bool) {
	if size < 0 || r.Header.Get("If-Range") != "" {
		return 0, false
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Range")), "bytes=")
	if !ok {
		return 0, false
	}
	digits, ok := strings.CutSuffix(spec, "-")
	if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// serveTailRange answers a resumed download in flight: 416 when start is not
// below the size, else 206 with the bytes from start, once they arrived. The
// download is kept running even when the client leaves while waiting.
func serveTailRange(w http.ResponseWriter, t *tailStream, start int64) {
	if start >= t.size {
		w.Header().Del("Content-Length")
		w.Header().Set(headerContentRange, "bytes */"+strconv.FormatInt(t.size, 10))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	// The resuming client may be the flight's only reference and may give up
	// before byte start arrives (a read timeout); the download then still
	// finishes and commits, so a retry joins further along or hits the
	// stored blob instead of restarting from byte 0 (as the HEAD above).
	t.c.keep(t.fl)
	if err := t.skipTo(start); err != nil {
		failStream(w, false, err)
		return
	}
	w.Header().Set(headerContentRange, fmt.Sprintf("bytes %d-%d/%d", start, t.size-1, t.size))
	w.Header().Set("Content-Length", strconv.FormatInt(t.size-start, 10))
	streamBody(w, t, http.StatusPartialContent)
}

// streamBody copies s to w under status, holding the last byte read back
// until s ends cleanly. A failure before the first byte is answered with
// WriteError; one after bytes were sent aborts the connection.
func streamBody(w http.ResponseWriter, s Stream, status int) {
	// buf[0] holds the held-back byte when held is 1.
	buf := make([]byte, copyBufSize+1)
	held, sent := 0, false
	rc := http.NewResponseController(w)
	for {
		n, err := s.Read(buf[held:])
		total := held + n
		if err != nil && !errors.Is(err, io.EOF) {
			failStream(w, sent, err)
			return
		}
		out := writableLen(total, err)
		if !sent && (out > 0 || err != nil) {
			w.WriteHeader(status)
			sent = true
		}
		if !writeChunk(w, rc, buf[:out]) {
			return // the client left
		}
		if err != nil { // io.EOF: everything was written
			return
		}
		held = total - out
		if held == 1 {
			buf[0] = buf[total-1]
		}
	}
}

// writableLen is how many of the total buffered bytes may be written now:
// all of them at a clean end of stream, otherwise all but the last, which is
// held back until the stream ends cleanly.
func writableLen(total int, err error) int {
	if err == nil && total > 0 {
		return total - 1
	}
	return total
}

// writeChunk writes chunk and flushes it. An empty chunk is a no-op. It
// reports false when the client has gone away.
func writeChunk(w http.ResponseWriter, rc *http.ResponseController, chunk []byte) bool {
	if len(chunk) == 0 {
		return true
	}
	if _, err := w.Write(chunk); err != nil {
		return false
	}
	_ = rc.Flush()
	return true
}

// failStream reports a stream error: an answer when nothing was sent yet,
// otherwise an aborted connection.
func failStream(w http.ResponseWriter, sent bool, err error) {
	if sent {
		panic(http.ErrAbortHandler)
	}
	w.Header().Del(headerContentType)
	w.Header().Del("Content-Length")
	w.Header().Del(headerContentRange)
	WriteError(w, err)
}

// codeMissOffline is the ErrorStatus code of a miss with internet off; the
// answer carries no JSON body (see WriteError).
const codeMissOffline = "mirror.miss_offline"

// ErrorStatus maps err to the mirror's HTTP status and error code. A miss
// offline (ErrMissOffline, ErrOffline) is 404 with its own code; adapters
// with a native error format (the oci registry) use it instead of copying
// the mapping.
func ErrorStatus(err error) (status int, code string) {
	switch {
	case errors.Is(err, ErrMissOffline), errors.Is(err, ErrOffline):
		return http.StatusNotFound, codeMissOffline
	case errors.Is(err, ErrHostNotAllowed):
		return http.StatusBadGateway, codeHostNotAllowed
	case errors.Is(err, ErrIntegrityUnknown):
		return http.StatusConflict, codeIntegrityUnknown
	case errors.Is(err, store.ErrIntegrity):
		return http.StatusBadGateway, codeIntegrityFailed
	case errors.Is(err, store.ErrSpaceExhausted):
		return http.StatusInsufficientStorage, codeSpaceExhausted
	case errors.Is(err, ErrUpstream):
		return http.StatusBadGateway, codeUpstreamFailed
	default:
		return http.StatusInternalServerError, codeIOFailed
	}
}

// WriteError answers err with the mirror's status and code (ErrorStatus).
// ErrMissOffline (and ErrOffline) get a plain 404 with X-OP-Mirror:
// miss-offline; adapters that have a native "not found" answer write that
// themselves.
func WriteError(w http.ResponseWriter, err error) {
	status, code := ErrorStatus(err)
	if code == codeMissOffline {
		w.Header().Set(HeaderMirror, MissOffline)
		http.Error(w, "not found", status)
		return
	}
	WriteCode(w, status, code)
}

// WriteCode answers status with the mirror's JSON error body {"code": code}.
func WriteCode(w http.ResponseWriter, status int, code string) {
	w.Header().Set(headerContentType, "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}

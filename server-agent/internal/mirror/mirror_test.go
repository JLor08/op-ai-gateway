// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"testing"
)

// fakeStream returns its data in one read, then err.
type fakeStream struct {
	data []byte
	err  error
	size int64
	sent bool
}

func (s *fakeStream) Read(p []byte) (int, error) {
	if !s.sent && len(s.data) > 0 {
		s.sent = true
		return copy(p, s.data), nil
	}
	return 0, s.err
}
func (s *fakeStream) Close() error        { return nil }
func (s *fakeStream) Size() int64         { return s.size }
func (s *fakeStream) ContentType() string { return "application/octet-stream" }

func TestServeStreamAbortsOnLateError(t *testing.T) {
	data := []byte("first bytes")
	// With the exact size, every byte arrives before the error: the client
	// must still not see a complete body.
	for _, size := range []int64{-1, int64(len(data))} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ServeStream(w, r, &fakeStream{data: data, err: store.ErrIntegrity, size: size})
			}))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("client read err = %v, want unexpected EOF (not a clean end)", err)
			}
		})
	}
}

func TestServeStreamEarlyErrorAnswers(t *testing.T) {
	// No byte, or only the held-back last byte, was read before the error:
	// nothing was sent, so the error gets a proper answer.
	for _, data := range []string{"", "x"} {
		rec := httptest.NewRecorder()
		ServeStream(rec, httptest.NewRequest(http.MethodGet, "/x", nil), &fakeStream{data: []byte(data), err: store.ErrIntegrity, size: 10})
		if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "mirror.integrity_failed" || rec.Header().Get("Content-Length") != "" {
			t.Fatalf("data %q: status = %d, headers = %v, body = %s", data, rec.Code, rec.Header(), rec.Body)
		}
	}
}

func TestServeStreamTailIgnoresRangeAndHead(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Range", "bytes=2-4")
	ServeStream(rec, req, &fakeStream{data: []byte("abcdefgh"), err: io.EOF, size: 8})
	if rec.Code != 200 || rec.Body.String() != "abcdefgh" || rec.Header().Get("Content-Length") != "8" {
		t.Fatalf("status = %d, body = %q, headers = %v", rec.Code, rec.Body, rec.Header())
	}

	rec = httptest.NewRecorder()
	ServeStream(rec, httptest.NewRequest(http.MethodHead, "/x", nil), &fakeStream{data: []byte("abcdefgh"), err: io.EOF, size: 8})
	if rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "8" {
		t.Fatalf("HEAD: status = %d, body = %q, headers = %v", rec.Code, rec.Body, rec.Header())
	}
}

func TestServeStreamRangeOnHit(t *testing.T) {
	data := []byte("0123456789")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 200, string(data), "Content-Type", "application/zip"), nil
	})
	open := func() Stream {
		s, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	_, _ = io.ReadAll(s)
	_ = s.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Range", "bytes=2-4")
	ServeStream(rec, req, open())
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "234" || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("status = %d, body = %q, headers = %v", rec.Code, rec.Body, rec.Header())
	}

	rec = httptest.NewRecorder()
	ServeStream(rec, httptest.NewRequest(http.MethodHead, "/x", nil), open())
	if rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "10" {
		t.Fatalf("HEAD: status = %d, body = %q, headers = %v", rec.Code, rec.Body, rec.Header())
	}
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	return body.Code
}

func TestWriteErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrUpstream, http.StatusBadGateway, "mirror.upstream_failed"},
		{fmt.Errorf("%w: connection refused", ErrUpstream), http.StatusBadGateway, "mirror.upstream_failed"},
		{&StatusError{Status: 404}, http.StatusBadGateway, "mirror.upstream_failed"},
		{ErrHostNotAllowed, http.StatusBadGateway, "mirror.host_not_allowed"},
		{fmt.Errorf("%w: %w", ErrUpstream, ErrHostNotAllowed), http.StatusBadGateway, "mirror.host_not_allowed"},
		{store.ErrIntegrity, http.StatusBadGateway, "mirror.integrity_failed"},
		{ErrIntegrityUnknown, http.StatusConflict, "mirror.integrity_unknown"},
		{store.ErrSpaceExhausted, http.StatusInsufficientStorage, "mirror.space_exhausted"},
		{errors.New("disk on fire"), http.StatusInternalServerError, "mirror.io_failed"},
	} {
		rec := httptest.NewRecorder()
		WriteError(rec, tc.err)
		if rec.Code != tc.status || errorCode(t, rec) != tc.code {
			t.Errorf("%v: status %d body %s; want %d %s", tc.err, rec.Code, rec.Body, tc.status, tc.code)
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("fire")) || bytes.Contains(rec.Body.Bytes(), []byte("refused")) {
			t.Errorf("%v: the error text leaked into the body %s", tc.err, rec.Body)
		}
	}
	for _, err := range []error{ErrMissOffline, ErrOffline} {
		rec := httptest.NewRecorder()
		WriteError(rec, err)
		if rec.Code != http.StatusNotFound || rec.Header().Get(HeaderMirror) != MissOffline {
			t.Errorf("%v: status %d, %s = %q", err, rec.Code, HeaderMirror, rec.Header().Get(HeaderMirror))
		}
	}
}

func TestValidBase(t *testing.T) {
	hash64 := strings.Repeat("a", 64)
	long := "http://h/" + strings.Repeat("x", 520) + "/hf/"
	tests := []struct {
		name, in string
		ok       bool
	}{
		{"direct", "http://127.0.0.1:7480/hf/", true},
		{"routed", "http://127.0.0.1:7480/r/" + hash64 + "/hf/", true},
		{"https", "https://mirror.example/hf/", true},
		{"wrong source", "http://h/other/", false},
		{"scheme", "ftp://h/hf/", false},
		{"userinfo", "http://u@h/hf/", false},
		{"control chars", "http://h/hf/\r\nX: y", false},
		{"quote", "http://h/hf/\"", false},
		{"angle", "http://h/hf/<", false},
		{"too long", long, false},
		{"empty", "", false},
		{"space", "http://h/ x/hf/", false},
		{"comma", "http://h/a,b/hf/", false},
		{"semicolon", "http://h/a;b/hf/", false},
		{"backslash", "http://h/a\\b/hf/", false},
		{"encoded slash", "http://h/x%2Fhf/", false},
	}
	for _, tc := range tests {
		got, ok := ValidBase(tc.in, "hf")
		if ok != tc.ok || (ok && got != tc.in) || (!ok && got != "") {
			t.Errorf("%s: ValidBase(%q) = %q, %v; want ok=%v", tc.name, tc.in, got, ok, tc.ok)
		}
	}
	if len(long) <= 512 {
		t.Fatalf("test input is %d bytes, want > 512", len(long))
	}
}

func TestErrorStatus(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrMissOffline, 404, "mirror.miss_offline"},
		{ErrHostNotAllowed, 502, "mirror.host_not_allowed"},
		{&StatusError{Status: 503}, 502, "mirror.upstream_failed"},
		{store.ErrSpaceExhausted, 507, "mirror.space_exhausted"},
		{errors.New("disk"), 500, "mirror.io_failed"},
	} {
		if st, code := ErrorStatus(tc.err); st != tc.status || code != tc.code {
			t.Errorf("ErrorStatus(%v) = %d %q, want %d %q", tc.err, st, code, tc.status, tc.code)
		}
	}
}

// TestEnvStoredOnRefetchCache: Held is false on a peer cache that refetches
// metadata; Stored still reports the local entry.
func TestEnvStoredOnRefetchCache(t *testing.T) {
	st, err := store.Open(t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	get := func(context.Context, Source, string, http.Header) (*http.Response, error) {
		return nil, errors.New("no peer")
	}
	env := Env{Source: Source{Name: "src"}, Cache: NewPeerCache(st, get, true)}
	if _, err := env.PutArtifact("k", []byte("body"), sum([]byte("body")), nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := env.Held("k"); ok {
		t.Fatal("Held true on a refetch cache")
	}
	if e, ok := env.Stored("k"); !ok || e.Key != "k" {
		t.Fatalf("Stored = %+v, %v", e, ok)
	}
	if _, ok := env.Stored("other"); ok {
		t.Fatal("Stored true for a missing key")
	}
}

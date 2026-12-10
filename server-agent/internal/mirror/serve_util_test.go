// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror/store"
	"testing"
	"time"
)

// inFlight starts a download of data (announced as size bytes, -1 =
// unknown) and returns its stream, still in flight, and the pipe feeding it.
func inFlight(t *testing.T, data []byte, size int64) (Stream, *io.PipeWriter) {
	t.Helper()
	h, pw := pipeResponse(size)
	e := newCacheEnv(t, h)
	s, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if _, stored := StreamEntry(s); stored {
		t.Fatal("the stream is a stored blob, not a download in flight")
	}
	t.Cleanup(func() { _ = pw.CloseWithError(errors.New("test over")) })
	return s, pw
}

// serveAsync runs ServeStream for a GET with the given Range in the
// background; the returned channel closes when it returned.
func serveAsync(s Stream, rangeHeader string) (*httptest.ResponseRecorder, chan struct{}) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/k", nil)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil && p != http.ErrAbortHandler {
				panic(p)
			} else if p != nil {
				rec.Code = 0 // aborted after bytes were sent
			}
		}()
		ServeStream(rec, req, s)
	}()
	return rec, done
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ServeStream did not return")
	}
}

func TestInFlightResumeRange(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefghij"), 10) // 100 bytes
	s, pw := inFlight(t, data, int64(len(data)))
	rec, done := serveAsync(s, "bytes=40-")
	if _, err := pw.Write(data[:10]); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("answered before byte 40 arrived")
	case <-time.After(50 * time.Millisecond):
	}
	for _, part := range [][]byte{data[10:60], data[60:]} {
		if _, err := pw.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	_ = pw.Close()
	waitDone(t, done)
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Range") != "bytes 40-99/100" ||
		rec.Header().Get("Content-Length") != "60" || !bytes.Equal(rec.Body.Bytes(), data[40:]) {
		t.Fatalf("answer %d %v %q", rec.Code, rec.Header(), rec.Body.Bytes())
	}
	if rec.Header().Get("Accept-Ranges") != "" {
		t.Errorf("an answer in flight carries Accept-Ranges: %v", rec.Header())
	}
}

func TestInFlightRangeBeyondSize(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 100)
	s, _ := inFlight(t, data, int64(len(data)))
	rec, done := serveAsync(s, "bytes=100-")
	waitDone(t, done)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */100" {
		t.Fatalf("answer %d %v", rec.Code, rec.Header())
	}
}

func TestInFlightRangeFlightFails(t *testing.T) {
	data := bytes.Repeat([]byte("y"), 100)
	s, pw := inFlight(t, data, int64(len(data)))
	rec, done := serveAsync(s, "bytes=50-")
	if _, err := pw.Write(data[:10]); err != nil {
		t.Fatal(err)
	}
	_ = pw.CloseWithError(errors.New("connection reset"))
	waitDone(t, done)
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Content-Range") != "" || rec.Body.Len() == 0 {
		t.Fatalf("answer %d %v %q", rec.Code, rec.Header(), rec.Body.Bytes())
	}
}

func TestInFlightOtherRangesServedWhole(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 10)
	for _, tc := range []struct {
		rng  string
		size int64
	}{
		{"bytes=0-9,20-", 100}, // multiple ranges
		{"bytes=5-9", 100},     // closed
		{"bytes=-10", 100},     // suffix
		{"bytes=40-", -1},      // unknown size
		{"items=40-", 100},
	} {
		s, pw := inFlight(t, data, tc.size)
		rec, done := serveAsync(s, tc.rng)
		if _, err := pw.Write(data); err != nil {
			t.Fatal(err)
		}
		_ = pw.Close()
		waitDone(t, done)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Range") != "" || !bytes.Equal(rec.Body.Bytes(), data) {
			t.Errorf("%s (size %d): %d %v", tc.rng, tc.size, rec.Code, rec.Header())
		}
	}
}

func TestResumeRangeParsing(t *testing.T) {
	for _, tc := range []struct {
		rng, ifRange string
		size, n      int64
		ok           bool
	}{
		{"bytes=0-", "", 10, 0, true},
		{" bytes=7- ", "", 10, 7, true},
		{"bytes=7-", `"etag"`, 10, 0, false},
		{"bytes=7-", "", -1, 0, false},
		{"bytes=-", "", 10, 0, false},
		{"bytes=+7-", "", 10, 0, false},
		{"bytes=99999999999999999999-", "", 10, 0, false},
		{"", "", 10, 0, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Range", tc.rng)
		if tc.ifRange != "" {
			r.Header.Set("If-Range", tc.ifRange)
		}
		n, ok := resumeRange(r, tc.size)
		if n != tc.n || ok != tc.ok {
			t.Errorf("%q/%q size %d: %d %v, want %d %v", tc.rng, tc.ifRange, tc.size, n, ok, tc.n, tc.ok)
		}
	}
}

// TestStatusErrorOffBase: a non-200 answer of the base host is the
// upstream's own; one of a redirect target is marked OffBase.
func TestStatusErrorOffBase(t *testing.T) {
	const direct, viaCDN = "https://hub.example/a", "https://hub.example/b"
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case viaCDN:
			return redirectTo(r, "https://cdn.hub.example/signed?sig=x"), nil
		case "https://cdn.hub.example/signed?sig=x":
			return respond(r, 403, ""), nil
		}
		return respond(r, 403, "", "X-Error-Code", "GatedRepo"), nil
	})
	for _, tc := range []struct {
		url     string
		offBase bool
	}{{direct, false}, {viaCDN, true}} {
		_, err := e.cache.Artifact(context.Background(), testSource(), "k"+tc.url, tc.url, sum([]byte("x")), store.OriginOnDemand)
		var se *StatusError
		if !errors.As(err, &se) || se.Status != 403 || se.OffBase != tc.offBase {
			t.Errorf("%s: err %v (%+v), want 403 OffBase=%v", tc.url, err, se, tc.offBase)
		}
	}
	_, _, err := metaEnv(e.cache, testSource()).Meta(context.Background(), "m", viaCDN, nil, time.Minute, nil)
	if se := (*StatusError)(nil); !errors.As(err, &se) || !se.OffBase {
		t.Errorf("meta via a redirect host: %v", err)
	}
}

// TestInFlightResumeKeepsTheDownload: a resuming client that is the
// flight's only reference and gives up before its range start arrived does
// not cancel the download; it commits, and a retry gets its range from the
// stored file.
func TestInFlightResumeKeepsTheDownload(t *testing.T) {
	data := bytes.Repeat([]byte("klmnopqrst"), 10) // 100 bytes
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	t.Cleanup(func() { _ = pw.CloseWithError(errors.New("test over")) })
	ctx, cancel := context.WithCancel(context.Background())
	s, err := e.cache.Artifact(ctx, testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	rec, done := serveAsync(s, "bytes=60-")
	if _, err := pw.Write(data[:10]); err != nil {
		t.Fatal(err)
	}
	cancel() // the client's read timeout, before byte 60
	waitDone(t, done)
	if rec.Code < 400 {
		t.Fatalf("the abandoned resume answered %d", rec.Code)
	}
	if _, err := pw.Write(data[10:]); err != nil {
		t.Fatalf("the download was cancelled with its last stream: %v", err)
	}
	_ = pw.Close()
	waitFor(t, "the download to be stored", func() bool {
		_, ok := e.st.Lookup("pypi", "k")
		return ok
	})
	s2, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	rec2, done2 := serveAsync(s2, "bytes=60-")
	waitDone(t, done2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), data[60:]) {
		t.Fatalf("retry: %d %v %q", rec2.Code, rec2.Header(), rec2.Body.Bytes())
	}
}

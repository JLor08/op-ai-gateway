// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror/store"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clock is a settable time source shared by the store and the cache.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type cacheEnv struct {
	st     *store.Store
	cache  *Cache
	ft     *fakeTransport
	online atomic.Bool
	clk    *clock
}

func newCacheEnv(t *testing.T, h func(*http.Request) (*http.Response, error)) *cacheEnv {
	t.Helper()
	e := &cacheEnv{clk: &clock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}}
	e.online.Store(true)
	st, err := store.Open(t.TempDir(), store.Options{Now: e.clk.now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	e.ft = &fakeTransport{h: h}
	f := NewFetcher(FetcherOptions{Internet: e.online.Load, Transport: e.ft, Getenv: func(string) string { return "" }, Logger: slog.New(slog.DiscardHandler)})
	e.cache = NewCache(st, f)
	e.cache.now = e.clk.now
	return e
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// pipeResponse answers with a body the test writes into pw.
func pipeResponse(size int64) (func(*http.Request) (*http.Response, error), *io.PipeWriter) {
	pr, pw := io.Pipe()
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200, Request: r, Body: pr, ContentLength: size,
			Header: http.Header{"Content-Type": {"application/octet-stream"}},
		}, nil
	}, pw
}

func writeAsync(t *testing.T, pw *io.PipeWriter, b []byte) {
	t.Helper()
	go func() { _, _ = pw.Write(b) }()
}

func readFullTimeout(t *testing.T, r io.Reader, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(r, buf); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("read %d bytes: %v", n, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out reading %d bytes", n)
	}
	return buf
}

const fileURL = "https://files.example/pkg/a-1.0.whl"

func TestCacheSingleFlightStreamsToJoiners(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	ctx := context.Background()
	src := testSource()

	a, err := e.cache.Artifact(ctx, src, "files/a-1.0.whl", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Size() != int64(len(data)) || a.ContentType() != "application/octet-stream" {
		t.Fatalf("Size = %d, ContentType = %q", a.Size(), a.ContentType())
	}
	half := len(data) / 2
	writeAsync(t, pw, data[:half])
	gotA := readFullTimeout(t, a, half)

	b, err := e.cache.Artifact(ctx, src, "files/a-1.0.whl", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// The joiner sees the bytes written so far while the upstream is still
	// sending.
	gotB := readFullTimeout(t, b, half)

	go func() {
		_, _ = pw.Write(data[half:])
		_ = pw.Close()
	}()
	restA, err := io.ReadAll(a)
	if err != nil {
		t.Fatal(err)
	}
	restB, err := io.ReadAll(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(gotA, restA...), data) || !bytes.Equal(append(gotB, restB...), data) {
		t.Fatal("readers got different bytes than the upstream sent")
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d upstream requests, want 1", n)
	}
	ent, ok := e.st.Lookup("pypi", "files/a-1.0.whl")
	if !ok || ent.SHA256 != sum(data) || ent.Meta["content-type"] != "application/octet-stream" {
		t.Fatalf("entry = %+v, %v", ent, ok)
	}

	// A hit is served from the store, with its size, and no request.
	c, err := e.cache.Artifact(ctx, src, "files/a-1.0.whl", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	_ = c.Close()
	if err != nil || !bytes.Equal(got, data) || c.Size() != int64(len(data)) {
		t.Fatalf("hit: err = %v, size = %d, equal = %v", err, c.Size(), bytes.Equal(got, data))
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d upstream requests after a hit, want 1", n)
	}
}

func TestCacheIntegrityAbortsJoiners(t *testing.T) {
	data := []byte("not the published content")
	var calls atomic.Int32
	pr, pw := io.Pipe()
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{StatusCode: 200, Request: r, Body: pr, ContentLength: -1, Header: http.Header{}}, nil
		}
		return respond(r, 200, string(data)), nil
	})
	ctx := context.Background()
	wrong := sum([]byte("published content"))
	a, err := e.cache.Artifact(ctx, testSource(), "k", fileURL, wrong, store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Size() != -1 {
		t.Fatalf("Size = %d, want -1 without a Content-Length", a.Size())
	}
	b, err := e.cache.Artifact(ctx, testSource(), "k", fileURL, wrong, store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	go func() {
		_, _ = pw.Write(data)
		_ = pw.Close()
	}()
	for name, s := range map[string]Stream{"leader": a, "joiner": b} {
		if _, err := io.ReadAll(s); !errors.Is(err, store.ErrIntegrity) {
			t.Fatalf("%s: final read err = %v, want ErrIntegrity", name, err)
		}
	}
	if _, ok := e.st.Lookup("pypi", "k"); ok {
		t.Fatal("an entry exists after a failed check")
	}
	// The retry may fail its check before Artifact returns (then Artifact
	// itself reports it) or while the stream is read.
	c, err := e.cache.Artifact(ctx, testSource(), "k", fileURL, wrong, store.OriginOnDemand)
	if err == nil {
		_, err = io.ReadAll(c)
		_ = c.Close()
	}
	if !errors.Is(err, store.ErrIntegrity) {
		t.Fatalf("retry: err = %v, want ErrIntegrity", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d upstream requests, want 2 (a later call fetches again)", n)
	}
}

func TestCacheMissOffline(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, "x"), nil })
	e.online.Store(false)
	_, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum([]byte("x")), store.OriginOnDemand)
	if !errors.Is(err, ErrMissOffline) {
		t.Fatalf("err = %v, want ErrMissOffline", err)
	}
	if n := len(e.ft.requests()); n != 0 {
		t.Fatalf("%d requests made offline", n)
	}
}

func TestCacheArtifactUpstreamStatus(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 404, "gone"), nil })
	_, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum([]byte("gone")), store.OriginOnDemand)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 404 || !errors.Is(err, ErrUpstream) {
		t.Fatalf("err = %v, want a StatusError 404 that is ErrUpstream", err)
	}
}

func TestCacheMetaTTLAndStaleOffline(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		switch status.Load() {
		case 304:
			return respond(r, 304, "", "ETag", `"v1"`), nil
		case 500:
			return respond(r, 500, "boom"), nil
		}
		return respond(r, 200, "page v1", "ETag", `"v1"`, "Content-Type", "text/html"), nil
	})
	ctx := context.Background()
	src := testSource()
	upper := func(body []byte, resp *http.Response) ([]byte, map[string]string, error) {
		return bytes.ToUpper(body), map[string]string{"content-type": "application/vnd.test"}, nil
	}
	const ttl = 10 * time.Minute
	page := "https://hub.example/simple/a/"
	meta := func(key string) (store.Entry, []byte, error) {
		t.Helper()
		return metaEnv(e.cache, src).Meta(ctx, key, page, http.Header{"Accept": {"text/html"}}, ttl, upper)
	}
	nreq := func() int { return len(e.ft.requests()) }

	ent, body, err := meta("simple/a/")
	if err != nil || string(body) != "PAGE V1" {
		t.Fatalf("miss: %q, %v", body, err)
	}
	if ent.Meta["etag"] != `"v1"` || ent.Meta["content-type"] != "application/vnd.test" {
		t.Fatalf("stored meta = %v", ent.Meta)
	}
	if got := e.ft.requests()[0].Header.Get("Accept"); got != "text/html" {
		t.Fatalf("Accept = %q", got)
	}

	e.clk.advance(5 * time.Minute)
	if _, body, err = meta("simple/a/"); err != nil || string(body) != "PAGE V1" || nreq() != 1 {
		t.Fatalf("fresh: %q, %v, %d requests", body, err, nreq())
	}

	e.clk.advance(6 * time.Minute)
	status.Store(304)
	ent, body, err = meta("simple/a/")
	if err != nil || string(body) != "PAGE V1" || nreq() != 2 {
		t.Fatalf("stale 304: %q, %v, %d requests", body, err, nreq())
	}
	if got := e.ft.requests()[1].Header.Get("If-None-Match"); got != `"v1"` {
		t.Fatalf("If-None-Match = %q", got)
	}
	if !ent.FetchedAt.Equal(e.clk.now()) {
		t.Fatalf("FetchedAt = %v, want refreshed to %v", ent.FetchedAt, e.clk.now())
	}
	if _, _, err = meta("simple/a/"); err != nil || nreq() != 2 {
		t.Fatalf("after 304 the entry is fresh again: %v, %d requests", err, nreq())
	}

	e.clk.advance(11 * time.Minute)
	status.Store(500)
	if _, body, err = meta("simple/a/"); err != nil || string(body) != "PAGE V1" || nreq() != 3 {
		t.Fatalf("stale, upstream failing: %q, %v, %d requests", body, err, nreq())
	}

	e.online.Store(false)
	if _, body, err = meta("simple/a/"); err != nil || string(body) != "PAGE V1" || nreq() != 3 {
		t.Fatalf("stale offline: %q, %v, %d requests", body, err, nreq())
	}
	if _, _, err = meta("simple/b/"); !errors.Is(err, ErrMissOffline) {
		t.Fatalf("miss offline: err = %v, want ErrMissOffline", err)
	}

	e.online.Store(true)
	status.Store(200)
	e.clk.advance(11 * time.Minute)
	if _, body, err = meta("simple/a/"); err != nil || string(body) != "PAGE V1" || nreq() != 4 {
		t.Fatalf("stale refetched: %q, %v, %d requests", body, err, nreq())
	}
}

func TestCacheLeaderSurvivesFirstReaderCancel(t *testing.T) {
	data := []byte(strings.Repeat("payload ", 1000))
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	ctx1, cancel1 := context.WithCancel(context.Background())
	a, err := e.cache.Artifact(ctx1, testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	cancel1()
	if _, err := a.Read(make([]byte, 10)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled reader: err = %v", err)
	}
	_ = a.Close()

	go func() {
		_, _ = pw.Write(data)
		_ = pw.Close()
	}()
	got, err := io.ReadAll(b)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("second reader: err = %v, equal = %v", err, bytes.Equal(got, data))
	}
	if _, ok := e.st.Lookup("pypi", "k"); !ok {
		t.Fatal("no entry after the download completed")
	}
}

func TestCacheLeaderCancelledWhenNoStreamRemains(t *testing.T) {
	reqCtx := make(chan context.Context, 1)
	pr, _ := io.Pipe()
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		reqCtx <- r.Context()
		return &http.Response{StatusCode: 200, Request: r, Body: pr, ContentLength: -1, Header: http.Header{}}, nil
	})
	a, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum([]byte("x")), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	rc := <-reqCtx
	_ = a.Close()
	select {
	case <-rc.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream request survived its last stream")
	}
}

// metaWaiters returns how many callers wait on the shared fetch of key.
func (c *Cache) metaWaiters(source, key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if mf := c.metaFlights[flightKey{source, key}]; mf != nil {
		return mf.refs
	}
	return 0
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCacheMetaSingleFlight(t *testing.T) {
	const n = 8
	const ttl = 10 * time.Minute
	page := "https://hub.example/simple/a/"
	type result struct {
		body []byte
		err  error
	}
	run := func(t *testing.T, e *cacheEnv, gate chan struct{}, ctxs []context.Context) []result {
		t.Helper()
		out := make([]result, len(ctxs))
		var wg sync.WaitGroup
		for i, ctx := range ctxs {
			wg.Go(func() {
				_, body, err := metaEnv(e.cache, testSource()).Meta(ctx, "simple/a/", page, nil, ttl, nil)
				out[i] = result{body, err}
			})
		}
		waitFor(t, "all callers to join", func() bool { return e.cache.metaWaiters("pypi", "simple/a/") == len(ctxs) })
		close(gate)
		wg.Wait()
		return out
	}
	newEnv := func(t *testing.T, gate *chan struct{}, body *atomic.Value) *cacheEnv {
		return newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
			<-*gate
			return respond(r, 200, body.Load().(string), "ETag", `"`+body.Load().(string)+`"`), nil
		})
	}
	ctxs := func(k int) []context.Context {
		out := make([]context.Context, k)
		for i := range out {
			out[i] = context.Background()
		}
		return out
	}

	for _, tc := range []struct {
		name  string
		stale bool
	}{{"missing", false}, {"stale", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var body atomic.Value
			body.Store("v1")
			gate := make(chan struct{})
			e := newEnv(t, &gate, &body)
			want := 0
			if tc.stale {
				close(gate)
				if _, _, err := metaEnv(e.cache, testSource()).Meta(context.Background(), "simple/a/", page, nil, ttl, nil); err != nil {
					t.Fatal(err)
				}
				want = 1
				e.clk.advance(ttl + time.Minute)
				body.Store("v2")
				gate = make(chan struct{})
			}
			for i, r := range run(t, e, gate, ctxs(n)) {
				if r.err != nil || string(r.body) != body.Load().(string) {
					t.Fatalf("caller %d: %q, %v; want %q", i, r.body, r.err, body.Load())
				}
			}
			if got := len(e.ft.requests()); got != want+1 {
				t.Fatalf("%d upstream requests, want %d", got, want+1)
			}
			if got := len(e.ft.requests()[want].Header.Values("If-None-Match")); tc.stale != (got == 1) {
				t.Fatalf("If-None-Match sent %d times on the shared refresh (stale=%v)", got, tc.stale)
			}
		})
	}

	t.Run("first caller cancelled", func(t *testing.T) {
		var body atomic.Value
		body.Store("v1")
		gate := make(chan struct{})
		e := newEnv(t, &gate, &body)
		first, cancel := context.WithCancel(context.Background())
		cs := append([]context.Context{first}, ctxs(n-1)...)
		out := make([]result, len(cs))
		var wg sync.WaitGroup
		for i, ctx := range cs {
			wg.Go(func() {
				_, b, err := metaEnv(e.cache, testSource()).Meta(ctx, "simple/a/", page, nil, ttl, nil)
				out[i] = result{b, err}
			})
		}
		waitFor(t, "all callers to join", func() bool { return e.cache.metaWaiters("pypi", "simple/a/") == len(cs) })
		cancel()
		waitFor(t, "the cancelled caller to leave", func() bool { return e.cache.metaWaiters("pypi", "simple/a/") == len(cs)-1 })
		close(gate)
		wg.Wait()
		if !errors.Is(out[0].err, context.Canceled) {
			t.Fatalf("cancelled caller: err = %v", out[0].err)
		}
		for i, r := range out[1:] {
			if r.err != nil || string(r.body) != "v1" {
				t.Fatalf("caller %d: %q, %v", i+1, r.body, r.err)
			}
		}
		if got := len(e.ft.requests()); got != 1 {
			t.Fatalf("%d upstream requests, want 1", got)
		}
	})
}

// artifactWaiters returns the references on the flight of key, or -1 while
// the cache lock is held (so a cache frozen by a held lock fails the test
// instead of hanging it).
func (c *Cache) artifactWaiters(source, key string) int {
	if !c.mu.TryLock() {
		return -1
	}
	defer c.mu.Unlock()
	if fl := c.flights[flightKey{source, key}]; fl != nil {
		return fl.refs
	}
	return 0
}

// within fails the test unless fn returns within d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not complete within %v", what, d)
	}
}

func TestCacheCommitDoesNotBlockTheCache(t *testing.T) {
	data := []byte("artifact being committed")
	other := []byte("another artifact")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/slow.whl":
			return respond(r, 200, string(data)), nil
		case "/other.whl":
			return respond(r, 200, string(other)), nil
		}
		return respond(r, 200, "page"), nil
	})
	inCommit, unblock := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	release := func() { unblockOnce.Do(func() { close(unblock) }) }
	t.Cleanup(release)
	e.cache.commitHook = func(key string) {
		if key == "slow" {
			close(inCommit)
			<-unblock
		}
	}
	ctx := context.Background()
	src := testSource()
	type result struct {
		s   Stream
		err error
	}
	artifact := func(ctx context.Context, key, path string, want []byte) chan result {
		ch := make(chan result, 1)
		go func() {
			s, err := e.cache.Artifact(ctx, src, key, "https://files.example"+path, sum(want), store.OriginOnDemand)
			ch <- result{s, err}
		}()
		return ch
	}

	aCh := artifact(ctx, "slow", "/slow.whl", data)
	select {
	case <-inCommit:
	case <-time.After(5 * time.Second):
		t.Fatal("the commit never started")
	}
	// A joiner of the committing artifact waits for it ...
	bctx, bcancel := context.WithCancel(ctx)
	bCh := artifact(bctx, "slow", "/slow.whl", data)
	waitFor(t, "the joiner to join", func() bool { return e.cache.artifactWaiters("pypi", "slow") == 2 })

	// ... while every other key is served promptly.
	within(t, 2*time.Second, "an artifact of another key", func() {
		r := <-artifact(ctx, "other", "/other.whl", other)
		if r.err != nil {
			t.Error(r.err)
			return
		}
		got, err := io.ReadAll(r.s)
		_ = r.s.Close()
		if err != nil || !bytes.Equal(got, other) {
			t.Errorf("other artifact: %q, %v", got, err)
		}
	})
	within(t, 2*time.Second, "a metadata fetch", func() {
		if _, body, err := metaEnv(e.cache, src).Meta(ctx, "simple/", "https://hub.example/simple/", nil, time.Hour, nil); err != nil || string(body) != "page" {
			t.Errorf("meta: %q, %v", body, err)
		}
	})
	// A caller leaving during the commit does not block either.
	within(t, 2*time.Second, "a cancelled joiner", func() {
		bcancel()
		if r := <-bCh; !errors.Is(r.err, context.Canceled) {
			t.Errorf("cancelled joiner: err = %v", r.err)
		}
	})

	release()
	r := <-aCh
	if r.err != nil {
		t.Fatal(r.err)
	}
	got, err := io.ReadAll(r.s)
	_ = r.s.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("committed artifact: %q, %v", got, err)
	}
	if _, ok := e.st.Lookup("pypi", "slow"); !ok {
		t.Fatal("no entry after the commit")
	}
}

func TestCacheHeadOnMissWarmsCache(t *testing.T) {
	data := []byte(strings.Repeat("wheel ", 500))
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	s, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	ServeStream(rec, httptest.NewRequest(http.MethodHead, "/k", nil), s)
	if rec.Code != 200 || rec.Header().Get("Content-Length") != strconv.Itoa(len(data)) || rec.Body.Len() != 0 {
		t.Fatalf("HEAD: status = %d, headers = %v, body = %q", rec.Code, rec.Header(), rec.Body)
	}
	// The HEAD's stream is closed; the download still completes and is stored.
	go func() {
		_, _ = pw.Write(data)
		_ = pw.Close()
	}()
	waitFor(t, "the download to be stored", func() bool {
		_, ok := e.st.Lookup("pypi", "k")
		return ok
	})
}

func TestCacheRequestDuringCommitJoinsIt(t *testing.T) {
	data := []byte(strings.Repeat("committed ", 300))
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	inCommit, unblock := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	release := func() { unblockOnce.Do(func() { close(unblock) }) }
	t.Cleanup(release)
	e.cache.commitHook = func(string) {
		close(inCommit)
		<-unblock
	}
	ctx := context.Background()
	a, err := e.cache.Artifact(ctx, testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = pw.Write(data)
		_ = pw.Close()
	}()
	select {
	case <-inCommit:
	case <-time.After(5 * time.Second):
		t.Fatal("the commit never started")
	}
	// The only stream leaves while the commit runs ...
	_ = a.Close()
	// ... and a new request arrives before it finished.
	type result struct {
		s   Stream
		err error
	}
	bCh := make(chan result, 1)
	go func() {
		s, err := e.cache.Artifact(ctx, testSource(), "k", fileURL, sum(data), store.OriginOnDemand)
		bCh <- result{s, err}
	}()
	waitFor(t, "the new request to join the committing flight", func() bool { return e.cache.artifactWaiters("pypi", "k") == 1 })
	release()
	r := <-bCh
	if r.err != nil {
		t.Fatal(r.err)
	}
	got, err := io.ReadAll(r.s)
	_ = r.s.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("second caller: err = %v, equal = %v", err, bytes.Equal(got, data))
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d upstream requests, want 1", n)
	}
}

func TestCacheMetaTransformPanicIsAnError(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 200, "page", "Content-Type", "text/html"), nil
	})
	ctx := context.Background()
	src := testSource()
	const page = "https://hub.example/simple/a/"
	boom := func([]byte, *http.Response) ([]byte, map[string]string, error) {
		var s []byte
		_ = s[5] // index out of range
		return nil, nil, nil
	}
	const n = 4
	errs := make(chan error, n)
	for range n {
		go func() {
			_, _, err := metaEnv(e.cache, src).Meta(ctx, "simple/a/", page, nil, time.Hour, boom)
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; !errors.Is(err, errTransformFailed) {
			t.Fatalf("err = %v, want errTransformFailed", err)
		}
	}
	if _, ok := e.st.Lookup(src.Name, "simple/a/"); ok {
		t.Fatal("a page whose transform panicked was stored")
	}
	rec := httptest.NewRecorder()
	WriteError(rec, errTransformFailed)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("WriteError status = %d, want 500", rec.Code)
	}
	upper := func(b []byte, _ *http.Response) ([]byte, map[string]string, error) { return bytes.ToUpper(b), nil, nil }
	if _, body, err := metaEnv(e.cache, src).Meta(ctx, "simple/a/", page, nil, time.Hour, upper); err != nil || string(body) != "PAGE" {
		t.Fatalf("after the panic: %q, %v", body, err)
	}
}

func TestCacheMetaFreshHasNoStaleFallback(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		if s := int(status.Load()); s != 200 {
			return respond(r, s, "err"), nil
		}
		return respond(r, 200, "page", "Content-Type", "text/html"), nil
	})
	ctx := context.Background()
	src := testSource()
	const ttl = 10 * time.Minute
	const page = "https://hub.example/simple/a/"
	fresh := func() (store.Entry, []byte, error) {
		return metaEnv(e.cache, src).MetaFresh(ctx, "simple/a/", page, nil, ttl, nil)
	}
	ent, body, err := fresh()
	if err != nil || string(body) != "page" || !e.cache.Fresh(ent, ttl) {
		t.Fatalf("miss: %q, %v", body, err)
	}
	e.clk.advance(11 * time.Minute)
	if e.cache.Fresh(ent, ttl) {
		t.Fatal("an 11 minute old entry is fresh under a 10 minute TTL")
	}

	status.Store(503)
	var se *StatusError
	if _, _, err := fresh(); !errors.As(err, &se) || se.Status != 503 {
		t.Fatalf("stale, upstream failing: err = %v, want StatusError 503", err)
	}
	status.Store(404)
	if _, _, err := fresh(); !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("stale, upstream 404: err = %v, want StatusError 404", err)
	}
	e.online.Store(false)
	if _, _, err := fresh(); !errors.Is(err, ErrMissOffline) {
		t.Fatalf("stale offline: err = %v, want ErrMissOffline", err)
	}
	// Meta still serves the stale copy in the same situation.
	if _, body, err := metaEnv(e.cache, src).Meta(ctx, "simple/a/", page, nil, ttl, nil); err != nil || string(body) != "page" {
		t.Fatalf("Meta stale offline: %q, %v", body, err)
	}
	e.online.Store(true)
	status.Store(200)
	ent, _, err = fresh()
	if err != nil || !e.cache.Fresh(ent, ttl) {
		t.Fatalf("refreshed: %v, fresh %v", err, e.cache.Fresh(ent, ttl))
	}
}

// TestPeerCacheTakesKeysFromThePeer: a peer cache asks the peer for the key
// (never the upstream URL, internet off), verifies artifacts against the
// adapter's hash, stores metadata as served without the transform, and maps
// a peer's 5xx and transport errors to ErrUpstream.
func TestPeerCacheTakesKeysFromThePeer(t *testing.T) {
	data := []byte("wheel bytes from the holder")
	page := []byte(`{"files":[{"url":"../../files/a/files.example/a-1.0.whl"}]}`)
	var (
		mu   sync.Mutex
		keys []string
		fail error
	)
	get := func(_ context.Context, src Source, key string, h http.Header) (*http.Response, error) {
		mu.Lock()
		keys = append(keys, src.Name+" "+key+" "+h.Get("Accept"))
		err := fail
		mu.Unlock()
		if err != nil {
			return nil, err
		}
		switch key {
		case "files/a-1.0.whl", "files/bad.whl":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Header: http.Header{}}, nil
		case "simple/a/":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(page)), Header: http.Header{"Content-Type": {"application/vnd.pypi.simple.v1+json"}}}, nil
		case "files/broken.whl":
			return &http.Response{StatusCode: 503, Body: http.NoBody, Header: http.Header{}}, nil
		case "files/offline.whl":
			return &http.Response{StatusCode: 404, Body: http.NoBody, Header: http.Header{http.CanonicalHeaderKey(HeaderMirror): {MissOffline}}}, nil
		}
		return &http.Response{StatusCode: 404, Body: http.NoBody, Header: http.Header{}}, nil
	}
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := NewPeerCache(st, get, false)
	ctx := context.Background()
	src := testSource()

	s, err := c.Artifact(ctx, src, "files/a-1.0.whl", "https://not.used/x", sum(data), store.OriginPrefill)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(s)
	_ = s.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("artifact = %q, %v", got, err)
	}
	if e, ok := st.Lookup("pypi", "files/a-1.0.whl"); !ok || e.Origin != store.OriginPrefill {
		t.Fatalf("stored entry = %+v, %v", e, ok)
	}

	// A hash mismatch is the store's integrity error; nothing is stored.
	if s, err := c.Artifact(ctx, src, "files/bad.whl", "", sum([]byte("other")), store.OriginPrefill); err == nil {
		_, err = io.ReadAll(s)
		_ = s.Close()
		if !errors.Is(err, store.ErrIntegrity) {
			t.Fatalf("mismatch read error = %v", err)
		}
	} else if !errors.Is(err, store.ErrIntegrity) {
		t.Fatalf("mismatch = %v", err)
	}
	if _, ok := st.Lookup("pypi", "files/bad.whl"); ok {
		t.Fatal("a mismatching artifact was stored")
	}

	transformed := false
	tr := func([]byte, *http.Response) ([]byte, map[string]string, error) {
		transformed = true
		return []byte("rewritten"), nil, nil
	}
	e, body, err := metaEnv(c, src).Meta(ctx, "simple/a/", "https://not.used/simple/a/", http.Header{"Accept": {"x/y"}}, time.Minute, tr)
	if err != nil || !bytes.Equal(body, page) || transformed || e.Meta["content-type"] != "application/vnd.pypi.simple.v1+json" {
		t.Fatalf("meta = %q %+v, transformed %v, %v", body, e.Meta, transformed, err)
	}

	if _, err := c.Artifact(ctx, src, "files/broken.whl", "", sum(data), store.OriginPrefill); !errors.Is(err, ErrUpstream) {
		t.Fatalf("peer 503 = %v, want ErrUpstream", err)
	}
	if _, err := c.Artifact(ctx, src, "files/offline.whl", "", sum(data), store.OriginPrefill); !errors.Is(err, ErrMissOffline) {
		t.Fatalf("peer miss offline = %v, want ErrMissOffline", err)
	}
	mu.Lock()
	fail = errors.New("connection refused")
	mu.Unlock()
	if _, err := c.Artifact(ctx, src, "files/gone.whl", "", sum(data), store.OriginPrefill); !errors.Is(err, ErrUpstream) {
		t.Fatalf("peer transport error = %v, want ErrUpstream", err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"pypi files/a-1.0.whl ", "pypi files/bad.whl ", "pypi simple/a/ x/y", "pypi files/broken.whl ", "pypi files/offline.whl ", "pypi files/gone.whl "}
	if strings.Join(keys, "|") != strings.Join(want, "|") {
		t.Fatalf("peer requests = %q, want %q", keys, want)
	}
}

// TestPeerCacheRefusesUnverifiedArtifacts: a peer cache never takes an
// artifact without a hash to check it against; the peer is not asked.
func TestPeerCacheRefusesUnverifiedArtifacts(t *testing.T) {
	var asked atomic.Int32
	get := func(context.Context, Source, string, http.Header) (*http.Response, error) {
		asked.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("x")), Header: http.Header{}}, nil
	}
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	_, err = NewPeerCache(st, get, false).Artifact(context.Background(), testSource(), "files/a.whl", "", "", store.OriginPrefill)
	if !errors.Is(err, ErrIntegrityUnknown) || asked.Load() != 0 {
		t.Fatalf("err = %v, peer asked %d times", err, asked.Load())
	}
	if _, ok := st.Lookup("pypi", "files/a.whl"); ok {
		t.Fatal("stored")
	}
}

// TestPeerCacheRefetchMeta: a fresh stored page is read locally by a plain
// peer cache and re-taken from the peer by a refetching one.
func TestPeerCacheRefetchMeta(t *testing.T) {
	var asked atomic.Int32
	get := func(context.Context, Source, string, http.Header) (*http.Response, error) {
		n := asked.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("page " + strconv.Itoa(int(n)))), Header: http.Header{}}, nil
	}
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx, src := context.Background(), testSource()
	plain := NewPeerCache(st, get, false)
	for range 2 {
		if _, body, err := metaEnv(plain, src).Meta(ctx, "simple/a/", "", nil, time.Hour, nil); err != nil || string(body) != "page 1" {
			t.Fatalf("plain: %q %v", body, err)
		}
	}
	refetch := NewPeerCache(st, get, true)
	if _, body, err := metaEnv(refetch, src).Meta(ctx, "simple/a/", "", nil, time.Hour, nil); err != nil || string(body) != "page 2" {
		t.Fatalf("refetch: %q %v", body, err)
	}
	if _, body, _ := metaEnv(plain, src).Meta(ctx, "simple/a/", "", nil, time.Hour, nil); string(body) != "page 2" || asked.Load() != 2 {
		t.Fatalf("stored after refetch: %q, asked %d", body, asked.Load())
	}
}

func readAll(t *testing.T, s Stream, err error) ([]byte, error) {
	t.Helper()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return io.ReadAll(s)
}

func TestArtifactRefusesEmptyHash(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, "x"), nil })
	_, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, "", store.OriginOnDemand)
	if !errors.Is(err, ErrIntegrityUnknown) {
		t.Fatalf("err = %v, want ErrIntegrityUnknown", err)
	}
	if n := len(e.ft.requests()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}
}

func TestArtifactGitBlobSHA1(t *testing.T) {
	const digest = "ce013625030ba8dba906f756967f9e9ca394464a" // git hash-object of "hello\n"
	body := "hello\n"
	newEnv := func(t *testing.T) *cacheEnv {
		return newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, body), nil })
	}
	get := func(e *cacheEnv, chk Check) ([]byte, error) {
		s, err := e.cache.ArtifactChecked(context.Background(), testSource(), "blob", fileURL, chk, store.OriginOnDemand)
		return readAll(t, s, err)
	}
	t.Run("match", func(t *testing.T) {
		e := newEnv(t)
		got, err := get(e, Check{GitBlobSHA1: digest, Size: 6})
		if err != nil || string(got) != body {
			t.Fatalf("got %q, %v", got, err)
		}
		if _, ok := e.st.Lookup("pypi", "blob"); !ok {
			t.Fatal("not stored")
		}
	})
	// The digest a 7-byte body would have: only the byte count (6 arrive)
	// tells the body is not the published one.
	h7 := newGitBlobHash(7)
	_, _ = h7.Write([]byte(body))
	for name, chk := range map[string]Check{
		"size guard":   {GitBlobSHA1: hex.EncodeToString(h7.Sum(nil)), Size: 7},
		"wrong size":   {GitBlobSHA1: digest, Size: 7},
		"wrong digest": {GitBlobSHA1: strings.Repeat("0", 40), Size: 6},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := get(e, chk); !errors.Is(err, store.ErrIntegrity) {
				t.Fatalf("err = %v, want store.ErrIntegrity", err)
			}
			if _, ok := e.st.Lookup("pypi", "blob"); ok {
				t.Fatal("a mismatching blob was stored")
			}
		})
	}
}

func unverifiedSource(allow bool) Source {
	s := testSource()
	s.AllowUnverified = allow
	return s
}

func TestArtifactUnverifiedNeedsAllow(t *testing.T) {
	body := []byte("unpublished bytes")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, string(body)), nil })
	ctx := context.Background()
	if _, err := e.cache.ArtifactUnverified(ctx, unverifiedSource(false), "f", fileURL, store.OriginOnDemand); !errors.Is(err, ErrIntegrityUnknown) {
		t.Fatalf("err = %v, want ErrIntegrityUnknown", err)
	}
	if n := len(e.ft.requests()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}
	s, err := e.cache.ArtifactUnverified(ctx, unverifiedSource(true), "f", fileURL, store.OriginOnDemand)
	if got, err := readAll(t, s, err); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("got %q, %v", got, err)
	}
	ent, ok := e.st.Lookup("pypi", "f")
	if !ok || !ent.Unverified || ent.SHA256 != sum(body) {
		t.Fatalf("entry = %+v, %v", ent, ok)
	}
}

func TestCheckedHitOfUnverifiedEntry(t *testing.T) {
	body := []byte("unpublished bytes")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, string(body)), nil })
	ctx := context.Background()
	src := unverifiedSource(true)
	s, err := e.cache.ArtifactUnverified(ctx, src, "f", fileURL, store.OriginOnDemand)
	if _, err := readAll(t, s, err); err != nil {
		t.Fatal(err)
	}
	_, err = e.cache.ArtifactChecked(ctx, src, "f", fileURL, Check{SHA256: sum([]byte("other"))}, store.OriginOnDemand)
	if !errors.Is(err, ErrUnverifiedMismatch) || !errors.Is(err, store.ErrIntegrity) {
		t.Fatalf("err = %v, want ErrUnverifiedMismatch (an integrity error)", err)
	}
	if ent, _ := e.st.Lookup("pypi", "f"); !ent.Unverified {
		t.Fatal("a mismatch marked the entry verified")
	}
	s, err = e.cache.ArtifactChecked(ctx, src, "f", fileURL, Check{SHA256: sum(body)}, store.OriginOnDemand)
	if got, err := readAll(t, s, err); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("got %q, %v", got, err)
	}
	if ent, _ := e.st.Lookup("pypi", "f"); ent.Unverified {
		t.Fatal("entry still unverified after a matching checked hit")
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

func peerHeader(sha, unverified string) http.Header {
	h := http.Header{}
	if sha != "" {
		h.Set(HeaderSHA256, sha)
	}
	if unverified != "" {
		h.Set(HeaderUnverified, unverified)
	}
	return h
}

func TestPeerUnverifiedUsesHolderHash(t *testing.T) {
	body := []byte("holder bytes")
	var hdr http.Header
	get := func(context.Context, Source, string, http.Header) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Header: hdr.Clone()}, nil
	}
	newPeer := func(t *testing.T) (*Cache, *store.Store) {
		st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return NewPeerCache(st, get, false), st
	}
	ask := func(c *Cache) error {
		s, err := c.ArtifactUnverified(context.Background(), unverifiedSource(true), "f", "", store.OriginSync)
		_, err = readAll(t, s, err)
		return err
	}
	t.Run("stored unverified", func(t *testing.T) {
		hdr = peerHeader(sum(body), "1")
		c, st := newPeer(t)
		if err := ask(c); err != nil {
			t.Fatal(err)
		}
		if ent, ok := st.Lookup("pypi", "f"); !ok || !ent.Unverified || ent.SHA256 != sum(body) {
			t.Fatalf("entry = %+v, %v", ent, ok)
		}
	})
	t.Run("verified holder", func(t *testing.T) {
		hdr = peerHeader(sum(body), "")
		c, st := newPeer(t)
		if err := ask(c); err != nil {
			t.Fatal(err)
		}
		if ent, ok := st.Lookup("pypi", "f"); !ok || ent.Unverified {
			t.Fatalf("entry = %+v, %v", ent, ok)
		}
	})
	t.Run("no hash header", func(t *testing.T) {
		hdr = peerHeader("", "1")
		c, st := newPeer(t)
		if err := ask(c); !errors.Is(err, ErrIntegrityUnknown) {
			t.Fatalf("err = %v, want ErrIntegrityUnknown", err)
		}
		if _, ok := st.Lookup("pypi", "f"); ok {
			t.Fatal("stored")
		}
	})
	t.Run("wrong hash header", func(t *testing.T) {
		hdr = peerHeader(sum([]byte("other")), "1")
		c, st := newPeer(t)
		if err := ask(c); !errors.Is(err, store.ErrIntegrity) {
			t.Fatalf("err = %v, want store.ErrIntegrity", err)
		}
		if _, ok := st.Lookup("pypi", "f"); ok {
			t.Fatal("stored")
		}
	})
}

func TestMetaKeepsLinkHeader(t *testing.T) {
	const link = `<https://hub.example/p2>; rel="next"`
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 200, "{}", "Link", link), nil
	})
	ent, _, err := metaEnv(e.cache, testSource()).Meta(context.Background(), "m", "https://hub.example/m", nil, time.Minute, nil)
	if err != nil || ent.Meta[MetaLink] != link {
		t.Fatalf("entry meta = %v, %v", ent.Meta, err)
	}
	if st, _ := e.st.Lookup("pypi", "m"); st.Meta["link"] != link {
		t.Fatalf("stored meta = %v", st.Meta)
	}
}

func TestStatusErrorCarriesErrorHeaders(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 404, "", "X-Error-Code", "EntryNotFound", "X-Error-Message", "Entry not found", "X-Other", "x"), nil
	})
	_, err := e.cache.Artifact(context.Background(), testSource(), "k", fileURL, sum([]byte("x")), store.OriginOnDemand)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("err = %v, want StatusError 404", err)
	}
	if len(se.Header) != 2 || se.Header.Get("X-Error-Code") != "EntryNotFound" || se.Header.Get("X-Error-Message") != "Entry not found" {
		t.Fatalf("Header = %v", se.Header)
	}
}

func TestCheckValid(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    Check
		ok   bool
	}{
		{"empty", Check{}, false},
		{"sha256", Check{SHA256: "ab"}, true},
		{"git", Check{GitBlobSHA1: "ab", Size: 0}, true},
		{"git negative size", Check{GitBlobSHA1: "ab", Size: -1}, false},
		{"sha256 ignores size", Check{SHA256: "ab", Size: -1}, true},
	} {
		if got := tc.c.valid(); got != tc.ok {
			t.Errorf("%s: valid() = %v, want %v", tc.name, got, tc.ok)
		}
	}
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, "x"), nil })
	_, err := e.cache.ArtifactChecked(context.Background(), testSource(), "k", fileURL, Check{GitBlobSHA1: "ab", Size: -1}, store.OriginOnDemand)
	if !errors.Is(err, ErrIntegrityUnknown) || len(e.ft.requests()) != 0 {
		t.Fatalf("err = %v, requests = %d", err, len(e.ft.requests()))
	}
}

func TestCheckedHitOfUnverifiedEntryGitOnly(t *testing.T) {
	const digest = "ce013625030ba8dba906f756967f9e9ca394464a"
	body := "hello\n"
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, body), nil })
	ctx := context.Background()
	src := unverifiedSource(true)
	s, err := e.cache.ArtifactUnverified(ctx, src, "f", fileURL, store.OriginOnDemand)
	if _, err := readAll(t, s, err); err != nil {
		t.Fatal(err)
	}
	for name, chk := range map[string]Check{
		"wrong digest": {GitBlobSHA1: strings.Repeat("0", 40), Size: 6},
		"wrong size":   {GitBlobSHA1: digest, Size: 7},
	} {
		_, err := e.cache.ArtifactChecked(ctx, src, "f", fileURL, chk, store.OriginOnDemand)
		if !errors.Is(err, ErrUnverifiedMismatch) {
			t.Fatalf("%s: err = %v, want ErrUnverifiedMismatch", name, err)
		}
		if ent, _ := e.st.Lookup("pypi", "f"); !ent.Unverified {
			t.Fatalf("%s: entry marked verified", name)
		}
	}
	s, err = e.cache.ArtifactChecked(ctx, src, "f", fileURL, Check{GitBlobSHA1: digest, Size: 6}, store.OriginOnDemand)
	if got, err := readAll(t, s, err); err != nil || string(got) != body {
		t.Fatalf("got %q, %v", got, err)
	}
	if ent, _ := e.st.Lookup("pypi", "f"); ent.Unverified {
		t.Fatal("still unverified after a matching git-only hit")
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

// TestCheckedCallNeverJoinsUnverifiedFlight: a checked call that starts while
// an unverified download runs gets no bytes from it; it waits for the flight
// to commit, then meets the unverified entry and compares its hash.
func TestCheckedCallNeverJoinsUnverifiedFlight(t *testing.T) {
	body := []byte("unpublished bytes")
	h, pw := pipeResponse(int64(len(body)))
	e := newCacheEnv(t, h)
	ctx := context.Background()
	src := unverifiedSource(true)

	lax, err := e.cache.ArtifactUnverified(ctx, src, "f", fileURL, store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer lax.Close()

	type result struct {
		s   Stream
		err error
	}
	res := make(chan result, 1)
	go func() {
		s, err := e.cache.ArtifactChecked(ctx, src, "f", fileURL, Check{SHA256: sum([]byte("other"))}, store.OriginOnDemand)
		res <- result{s, err}
	}()
	select {
	case r := <-res:
		t.Fatalf("the checked call returned while the unverified flight was open: %v", r.err)
	case <-time.After(200 * time.Millisecond):
	}

	go func() {
		_, _ = pw.Write(body)
		_ = pw.Close()
	}()
	if got, err := io.ReadAll(lax); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("unverified stream = %q, %v", got, err)
	}
	select {
	case r := <-res:
		if r.s != nil {
			_ = r.s.Close()
		}
		if !errors.Is(r.err, ErrUnverifiedMismatch) {
			t.Fatalf("err = %v, want ErrUnverifiedMismatch", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the checked call did not finish after the flight committed")
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d upstream requests, want 1", n)
	}
}

// TestCheckedCallsJoinOnlyTheirOwnCheck: a checked call whose Check differs
// from the running flight's gets no bytes from it; it waits for the flight and
// answers from what is stored then.
func TestCheckedCallsJoinOnlyTheirOwnCheck(t *testing.T) {
	data := []byte("the published bytes")
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	ctx := context.Background()
	s1, err := e.cache.ArtifactChecked(ctx, testSource(), "k", fileURL, Check{SHA256: sum(data)}, store.OriginPrefill)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		s   Stream
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := e.cache.ArtifactChecked(ctx, testSource(), "k", fileURL, Check{SHA256: sum([]byte("other"))}, store.OriginPrefill)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("the second call returned while the first flight ran: %v", r.err)
	case <-time.After(100 * time.Millisecond):
	}
	go func() { _, _ = pw.Write(data); _ = pw.Close() }()
	if got, err := readAll(t, s1, nil); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("first stream %q, %v", got, err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("second call: %v", r.err)
	}
	defer r.s.Close()
	ent, ok := StreamEntry(r.s)
	if !ok || ent.SHA256 != sum(data) {
		t.Fatalf("second stream is not the stored entry: %+v %v", ent, ok)
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d upstream requests, want 1", n)
	}
}

// TestEnvMetaRecordsOrigin: a metadata document an env fetches is stored
// with the env's origin, as artifacts are; a refresh by an on-demand
// request keeps a prefill document prefill, and a refresh by a prefill
// request marks an on-demand document prefill.
func TestEnvMetaRecordsOrigin(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 200, "page", "Content-Type", "text/html"), nil
	})
	ctx := context.Background()
	src := testSource()
	prefill := Env{Source: src, Cache: e.cache, Origin: store.OriginPrefill}
	onDemand := Env{Source: src, Cache: e.cache, Origin: store.OriginOnDemand}
	origin := func(key string) store.Origin {
		t.Helper()
		ent, ok := e.st.Lookup(src.Name, key)
		if !ok {
			t.Fatalf("%s not stored", key)
		}
		return ent.Origin
	}
	if ent, _, err := prefill.Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, time.Minute, nil); err != nil || ent.Origin != store.OriginPrefill {
		t.Fatalf("prefill fetch: %+v %v", ent, err)
	}
	if _, _, err := metaEnv(e.cache, src).Meta(ctx, "simple/b/", "https://hub.example/simple/b/", nil, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if origin("simple/a/") != store.OriginPrefill || origin("simple/b/") != store.OriginOnDemand {
		t.Fatalf("origins a=%v b=%v", origin("simple/a/"), origin("simple/b/"))
	}
	e.clk.advance(2 * time.Minute)
	if _, _, err := onDemand.Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prefill.MetaFresh(ctx, "simple/b/", "https://hub.example/simple/b/", nil, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if origin("simple/a/") != store.OriginPrefill || origin("simple/b/") != store.OriginPrefill {
		t.Fatalf("after refresh origins a=%v b=%v", origin("simple/a/"), origin("simple/b/"))
	}
	if n := len(e.ft.requests()); n != 4 {
		t.Fatalf("upstream requests = %d, want 4 (two fetches, two refreshes)", n)
	}
}

// TestPrefillHitMarksOrigin: a prefill request served from an on-demand
// copy (an artifact, verified or unverified, or a metadata document) marks
// it prefill without asking the upstream; an on-demand hit changes nothing.
func TestPrefillHitMarksOrigin(t *testing.T) {
	data := []byte("wheel bytes")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 200, string(data), "Content-Type", "application/octet-stream"), nil
	})
	ctx := context.Background()
	src := testSource()
	src.AllowUnverified = true
	origin := func(key string) store.Origin {
		t.Helper()
		ent, ok := e.st.Lookup(src.Name, key)
		if !ok {
			t.Fatalf("%s not stored", key)
		}
		return ent.Origin
	}
	read := func(s Stream, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := io.ReadAll(s); err != nil {
			t.Fatal(err)
		}
	}
	read(e.cache.Artifact(ctx, src, "files/v.whl", fileURL, sum(data), store.OriginOnDemand))
	read(e.cache.ArtifactUnverified(ctx, src, "files/u.bin", fileURL, store.OriginOnDemand))
	if _, _, err := metaEnv(e.cache, src).Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	asked := len(e.ft.requests())

	// On-demand hits stay on-demand.
	read(e.cache.Artifact(ctx, src, "files/v.whl", fileURL, sum(data), store.OriginOnDemand))
	read(e.cache.ArtifactUnverified(ctx, src, "files/u.bin", fileURL, store.OriginOnDemand))
	if _, _, err := (Env{Source: src, Cache: e.cache, Origin: store.OriginOnDemand}).Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"files/v.whl", "files/u.bin", "simple/a/"} {
		if o := origin(k); o != store.OriginOnDemand {
			t.Fatalf("%s after an on-demand hit: origin %v", k, o)
		}
	}

	// Prefill hits mark them prefill.
	read(e.cache.Artifact(ctx, src, "files/v.whl", fileURL, sum(data), store.OriginPrefill))
	read(e.cache.ArtifactUnverified(ctx, src, "files/u.bin", fileURL, store.OriginPrefill))
	if _, _, err := (Env{Source: src, Cache: e.cache, Origin: store.OriginPrefill}).Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"files/v.whl", "files/u.bin", "simple/a/"} {
		if o := origin(k); o != store.OriginPrefill {
			t.Errorf("%s after a prefill hit: origin %v", k, o)
		}
	}
	if n := len(e.ft.requests()); n != asked {
		t.Fatalf("upstream requests %d, want %d (hits only)", n, asked)
	}
}

// TestPrefillJoinerMarksFlightOrigin: a prefill request that joins a
// download an on-demand request started leaves the entry prefill.
func TestPrefillJoinerMarksFlightOrigin(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 1024)
	h, pw := pipeResponse(int64(len(data)))
	e := newCacheEnv(t, h)
	ctx := context.Background()
	src := testSource()
	a, err := e.cache.Artifact(ctx, src, "files/a-1.0.whl", fileURL, sum(data), store.OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	writeAsync(t, pw, data[:16])
	readFullTimeout(t, a, 16)
	b, err := e.cache.Artifact(ctx, src, "files/a-1.0.whl", fileURL, sum(data), store.OriginPrefill)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	go func() {
		_, _ = pw.Write(data[16:])
		_ = pw.Close()
	}()
	for _, s := range []Stream{a, b} {
		if _, err := io.ReadAll(s); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ent, ok := e.st.Lookup(src.Name, "files/a-1.0.whl")
		if ok && ent.Origin == store.OriginPrefill {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("entry %+v %v, want origin prefill", ent, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("upstream requests %d, want 1", n)
	}
}

// metaEnv is an on-demand env of src over c, the env tests read metadata
// documents through.
func metaEnv(c *Cache, src Source) Env {
	return Env{Source: src, Cache: c, Origin: store.OriginOnDemand}
}

func TestCacheGetIsUncached(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, "body"), nil })
	for range 2 {
		resp, err := e.cache.Get(context.Background(), testSource(), "https://hub.example/simple/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if n := len(e.ft.requests()); n != 2 {
		t.Fatalf("upstream requests = %d, want 2", n)
	}
	if got, _, matched := e.st.List("pypi", "", "", 10); len(got) != 0 || matched != 0 {
		t.Fatalf("store holds %d entries, want none", matched)
	}
}

func TestCacheGetOnPeerCache(t *testing.T) {
	calls := 0
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := NewPeerCache(st, func(context.Context, Source, string, http.Header) (*http.Response, error) {
		calls++
		return nil, errors.New("unexpected")
	}, false)
	_, err = c.Get(context.Background(), testSource(), "https://hub.example/x", nil)
	if !errors.Is(err, ErrNoUpstream) || calls != 0 {
		t.Fatalf("err = %v, peer calls = %d; want ErrNoUpstream and 0", err, calls)
	}
}

func TestPutArtifact(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 404, ""), nil })
	env := Env{Source: testSource(), Cache: e.cache, Origin: store.OriginPrefill}
	body := []byte("manifest")
	ent, err := env.PutArtifact("k/manifest", body, sum(body), map[string]string{MetaContentType: "application/json"})
	if err != nil {
		t.Fatal(err)
	}
	if ent.Kind != store.KindArtifact || ent.Meta["content-type"] != "application/json" || ent.Origin != store.OriginPrefill {
		t.Fatalf("entry = %+v", ent)
	}
	if _, err := env.PutArtifact("k/bad", body, sum([]byte("other")), nil); !errors.Is(err, store.ErrIntegrity) {
		t.Fatalf("wrong hash: err = %v, want ErrIntegrity", err)
	}
	if _, ok := e.st.Lookup("pypi", "k/bad"); ok {
		t.Fatal("a mismatching put stored an entry")
	}
	for _, bad := range []string{"", "abc", strings.Repeat("z", 64)} {
		if _, err := env.PutArtifact("k/nohash", body, bad, nil); !errors.Is(err, ErrIntegrityUnknown) {
			t.Fatalf("hash %q: err = %v, want ErrIntegrityUnknown", bad, err)
		}
	}
	if _, ok := e.st.Lookup("pypi", "k/nohash"); ok {
		t.Fatal("an unverifiable put stored an entry")
	}
	up, err := env.PutArtifact("k/upper", body, strings.ToUpper(sum(body)), nil)
	if err != nil || up.SHA256 != sum(body) {
		t.Fatalf("upper-case hash: %+v, %v", up, err)
	}
	other := []byte("other bytes")
	again, err := env.PutArtifact("k/manifest", other, sum(other), nil)
	if err != nil || again.SHA256 != sum(body) {
		t.Fatalf("second put = %+v, %v; want the first entry", again, err)
	}
}

func TestPeerCache401CarriesNoChallenge(t *testing.T) {
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := NewPeerCache(st, func(context.Context, Source, string, http.Header) (*http.Response, error) {
		return respond(nil, 401, "", "WWW-Authenticate", `Bearer realm="x"`), nil
	}, false)
	_, err = c.Artifact(context.Background(), testSource(), "k", "https://hub.example/x", sum([]byte("a")), store.OriginOnDemand)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 401 || se.Challenge != "" {
		t.Fatalf("err = %v (%+v), want a 401 StatusError without Challenge", err, se)
	}
}

// TestArtifactMaxSize: a body over Check.MaxSize -- by Content-Length or,
// without one, by the bytes that arrive -- fails with ErrUpstream and is not
// stored; a body within the bound is stored; a negative bound is refused.
func TestArtifactMaxSize(t *testing.T) {
	body := strings.Repeat("x", 100)
	for name, length := range map[string]int64{"content-length": int64(len(body)), "unknown length": -1} {
		t.Run(name, func(t *testing.T) {
			e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
				resp := respond(r, 200, body)
				resp.ContentLength = length
				return resp, nil
			})
			get := func(key string, limit int64) ([]byte, error) {
				s, err := e.cache.ArtifactChecked(context.Background(), testSource(), key, fileURL, Check{SHA256: sum([]byte(body)), MaxSize: limit}, store.OriginOnDemand)
				return readAll(t, s, err)
			}
			if _, err := get("big", 99); !errors.Is(err, ErrUpstream) {
				t.Fatalf("over the bound: err = %v, want ErrUpstream", err)
			}
			if _, ok := e.st.Lookup("pypi", "big"); ok {
				t.Fatal("a body over the bound was stored")
			}
			if got, err := get("fits", 100); err != nil || string(got) != body {
				t.Fatalf("within the bound: %q, %v", got, err)
			}
			if _, ok := e.st.Lookup("pypi", "fits"); !ok {
				t.Fatal("a body within the bound was not stored")
			}
		})
	}
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, body), nil })
	if _, err := e.cache.ArtifactChecked(context.Background(), testSource(), "k", fileURL, Check{SHA256: sum([]byte(body)), MaxSize: -1}, store.OriginOnDemand); !errors.Is(err, ErrIntegrityUnknown) {
		t.Fatalf("negative bound: err = %v", err)
	}
}

// TestResponseError: the base host's 401 keeps its challenge; a redirect
// host's answer is OffBase and keeps none.
func TestResponseError(t *testing.T) {
	src := testSource()
	mk := func(rawURL string) *http.Response {
		req := httptest.NewRequest(http.MethodGet, rawURL, http.NoBody)
		return respond(req, http.StatusUnauthorized, "", "WWW-Authenticate", "Bearer realm=\"https://hub.example/token\"\x01")
	}
	se := ResponseError(src, mk("https://HUB.example:443/simple/x/"))
	if se.Status != 401 || se.OffBase || se.Challenge != `Bearer realm="https://hub.example/token"` {
		t.Fatalf("base host: %+v", se)
	}
	se = ResponseError(src, mk("https://cdn.hub.example/x"))
	if !se.OffBase || se.Challenge != "" {
		t.Fatalf("redirect host: %+v", se)
	}
}

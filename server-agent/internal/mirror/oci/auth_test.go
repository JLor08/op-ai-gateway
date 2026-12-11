// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package oci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTransport struct {
	mu   sync.Mutex
	reqs []*http.Request
	h    func(r *http.Request) (int, string)
}

func (f *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	code, body := f.h(r)
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (f *fakeTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

type testRig struct {
	a      *auth
	env    mirror.Env
	ft     *fakeTransport
	logs   *logBuf
	getenv int
	now    time.Time
}

func newRig(t *testing.T, peer bool, h func(r *http.Request) (int, string)) *testRig {
	t.Helper()
	r := &testRig{ft: &fakeTransport{h: h}, logs: &logBuf{}, now: time.Unix(1_700_000_000, 0)}
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: func() bool { return true }, Transport: r.ft, Logger: slog.New(slog.DiscardHandler),
		Getenv: func(k string) string {
			r.getenv++
			if k == "OP_MIRROR_CRED_HUB" {
				return "u:p"
			}
			return ""
		},
	})
	cache := mirror.NewCache(st, f)
	if peer {
		cache = mirror.NewPeerCache(st, func(context.Context, mirror.Source, string, http.Header) (*http.Response, error) {
			return nil, errors.New("unused")
		}, false)
	}
	r.env = mirror.Env{Cache: cache, Source: mirror.Source{
		Name: "hub", Type: "oci", BaseURLField: "base_url", CredentialEnv: "OP_MIRROR_CRED_HUB",
		Config: map[string]string{"base_url": "https://registry-1.docker.io", AuthHostField: "auth.docker.io"},
	}}
	r.a = newAuth(func() time.Time { return r.now })
	r.a.log = slog.New(slog.NewTextHandler(r.logs, nil))
	return r
}

func okToken(body string) func(*http.Request) (int, string) {
	return func(*http.Request) (int, string) { return 200, body }
}

const dockerChallenge = `Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/ubuntu:pull"`

func TestParseChallenge(t *testing.T) {
	cases := []struct {
		in, realm, service string
		ok                 bool
	}{
		{dockerChallenge, "https://auth.docker.io/token", "registry.docker.io", true},
		{`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:user/image:pull"`, "https://ghcr.io/token", "ghcr.io", true},
		{`Bearer realm="https://quay.io/v2/auth",service="quay.io"`, "https://quay.io/v2/auth", "quay.io", true},
		{`Basic realm="x"`, "", "", false},
		{`Bearer service="s"`, "", "", false},
		{`Bearer realm="https://a/t,b",service="s"`, "https://a/t,b", "s", true},
	}
	for _, c := range cases {
		got, ok := parseChallenge(c.in)
		if ok != c.ok {
			t.Fatalf("%q: ok = %v", c.in, ok)
		}
		if ok && (got.realm.String() != c.realm || got.service != c.service) {
			t.Fatalf("%q: got %v %q", c.in, got.realm, got.service)
		}
	}
}

func TestRealmOnForeignHostRefused(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t"}`))
	for _, realm := range []string{
		"https://evil.example/token", "http://auth.docker.io/token",
		"https://production.cloudfront.docker.com/token", "https://user@auth.docker.io/token",
		"https://auth.docker.io:8443/token",
	} {
		_, err := r.a.refresh(context.Background(), r.env, "library/ubuntu", fmt.Sprintf(`Bearer realm=%q,service="s"`, realm))
		if !errors.Is(err, mirror.ErrHostNotAllowed) {
			t.Fatalf("%s: err = %v", realm, err)
		}
	}
	_, _ = r.a.refresh(context.Background(), r.env, "x", `Bearer realm="https://evil.example/other",service="s"`)
	if n := r.ft.count(); n != 0 {
		t.Fatalf("%d requests reached the transport", n)
	}
	if r.getenv != 0 {
		t.Fatal("credential env was read")
	}
	if n := strings.Count(r.logs.b.String(), "evil.example"); n != 1 {
		t.Fatalf("warnings for the same host = %d, want 1", n)
	}
	if strings.Contains(r.logs.b.String(), "/token") {
		t.Fatal("warning carries the URL")
	}
}

func TestRealmAllowedBaseHost(t *testing.T) {
	u, _ := url.Parse("https://Registry.Example:443/token")
	if !realmAllowed(u, "registry.example", "") {
		t.Fatal("base host with :443 refused")
	}
	u, _ = url.Parse("https://other.example/token")
	if realmAllowed(u, "registry.example", "") {
		t.Fatal("foreign host allowed")
	}
}

func TestTokenFetchedWithScopeAndBasic(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"tok1"}`))
	tok, err := r.a.refresh(context.Background(), r.env, "library/ubuntu", dockerChallenge)
	if err != nil || tok != "tok1" {
		t.Fatalf("tok=%q err=%v", tok, err)
	}
	if r.ft.count() != 1 {
		t.Fatalf("requests = %d", r.ft.count())
	}
	req := r.ft.reqs[0]
	if req.URL.Host != "auth.docker.io" || req.URL.Path != "/token" {
		t.Fatalf("request to %s%s", req.URL.Host, req.URL.Path)
	}
	if req.URL.RawQuery != "scope=repository%3Alibrary%2Fubuntu%3Apull&service=registry.docker.io" {
		t.Fatalf("query = %q", req.URL.RawQuery)
	}
	if got := req.Header.Get("Authorization"); got != "Basic dTpw" {
		t.Fatalf("Authorization = %q", got)
	}
	if req.Header.Get("Accept") != "application/json" {
		t.Fatal("no Accept")
	}
	if r.a.bearer(r.env, "library/ubuntu") != "tok1" {
		t.Fatal("not cached")
	}
}

func TestTokenCacheExpiry(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t","expires_in":300}`))
	if _, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); err != nil {
		t.Fatal(err)
	}
	start := r.now
	r.now = start.Add(289 * time.Second)
	if r.a.bearer(r.env, "a") != "t" {
		t.Fatal("expired too early")
	}
	r.now = start.Add(291 * time.Second)
	if r.a.bearer(r.env, "a") != "" {
		t.Fatal("not expired")
	}

	r = newRig(t, false, okToken(`{"token":"t"}`))
	_, _ = r.a.refresh(context.Background(), r.env, "a", dockerChallenge)
	start = r.now
	r.now = start.Add(49 * time.Second)
	if r.a.bearer(r.env, "a") == "" {
		t.Fatal("default lifetime too short")
	}
	r.now = start.Add(51 * time.Second)
	if r.a.bearer(r.env, "a") != "" {
		t.Fatal("default lifetime too long")
	}

	r = newRig(t, false, okToken(`{"access_token":"at"}`))
	if tok, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); err != nil || tok != "at" {
		t.Fatalf("access_token: %q %v", tok, err)
	}

	r = newRig(t, false, okToken(`{"token":"`+strings.Repeat("x", 9000)+`"}`))
	if _, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); !errors.Is(err, mirror.ErrUpstream) {
		t.Fatalf("long token: %v", err)
	}
	if r.a.bearer(r.env, "a") != "" {
		t.Fatal("long token cached")
	}
}

func TestTokenCacheBound(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t","expires_in":3600}`))
	for i := range 1025 {
		// Later repos expire later, so repo 0 is the soonest-expiring.
		r.now = time.Unix(1_700_000_000, 0).Add(time.Duration(i) * time.Second)
		r.a.store("hub", fmt.Sprintf("repo%d", i), "t", 3600)
	}
	r.now = time.Unix(1_700_000_000, 0).Add(1025 * time.Second)
	if len(r.a.tokens) != 1024 {
		t.Fatalf("cached = %d", len(r.a.tokens))
	}
	if r.a.bearer(r.env, "repo0") != "" {
		t.Fatal("soonest-expiring repo0 kept")
	}
	for _, i := range []int{1, 500, 1024} {
		if r.a.bearer(r.env, fmt.Sprintf("repo%d", i)) == "" {
			t.Fatalf("repo%d evicted", i)
		}
	}
}

func TestTokenDenied(t *testing.T) {
	for _, code := range []int{401, 403} {
		r := newRig(t, false, func(*http.Request) (int, string) { return code, "{}" })
		if _, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); !errors.Is(err, errAuthDenied) {
			t.Fatalf("%d: %v", code, err)
		}
	}
	r := newRig(t, false, func(*http.Request) (int, string) { return 404, "" })
	if _, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); !errors.Is(err, mirror.ErrUpstream) {
		t.Fatalf("404: %v", err)
	}
}

func TestAuthOnPeerCache(t *testing.T) {
	r := newRig(t, true, okToken(`{"token":"t"}`))
	tok, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge)
	if tok != "" || err != nil {
		t.Fatalf("tok=%q err=%v", tok, err)
	}
	if r.ft.count() != 0 {
		t.Fatal("peer cache made a request")
	}
}

func TestPrefetchUsesLearnedChallenge(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t"}`))
	if tok := r.a.prefetch(context.Background(), r.env, "b"); tok != "" || r.ft.count() != 0 {
		t.Fatalf("prefetch without a challenge: %q, %d requests", tok, r.ft.count())
	}
	if _, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); err != nil {
		t.Fatal(err)
	}
	if tok := r.a.prefetch(context.Background(), r.env, "b/c"); tok != "t" {
		t.Fatalf("prefetch = %q", tok)
	}
	if got := r.ft.reqs[1].URL.Query().Get("scope"); got != "repository:b/c:pull" {
		t.Fatalf("scope = %q", got)
	}
	if r.a.bearer(r.env, "b/c") != "t" {
		t.Fatal("prefetched token not cached")
	}
}

func TestRealmWithPortOnBaseHost(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t"}`))
	r.env.Source.Config = map[string]string{"base_url": "https://registry.example:5000", AuthHostField: "auth.example:5001"}
	for realm, want := range map[string]bool{
		"https://registry.example:5000/auth": true,
		"https://registry.example:5001/auth": false,
		"https://registry.example/auth":      false,
		"https://auth.example:5001/token":    true,
		"https://auth.example:5002/token":    false,
		"https://auth.example/token":         false,
	} {
		_, err := r.a.refresh(context.Background(), r.env, "a", fmt.Sprintf(`Bearer realm=%q,service="s"`, realm))
		if got := !errors.Is(err, mirror.ErrHostNotAllowed); got != want {
			t.Fatalf("%s: allowed = %v, want %v (%v)", realm, got, want, err)
		}
	}
}

func TestRealmQueryKept(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t"}`))
	_, err := r.a.refresh(context.Background(), r.env, "a/b", `Bearer realm="https://auth.docker.io/token?account=acct",service="s"`)
	if err != nil {
		t.Fatal(err)
	}
	q := r.ft.reqs[0].URL.Query()
	if q.Get("account") != "acct" || q.Get("service") != "s" || q.Get("scope") != "repository:a/b:pull" {
		t.Fatalf("query = %v", q)
	}
}

func TestTokenBodyTooLarge(t *testing.T) {
	r := newRig(t, false, okToken(`{"token":"t","pad":"`+strings.Repeat("x", 70<<10)+`"}`))
	if _, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); !errors.Is(err, mirror.ErrUpstream) {
		t.Fatalf("err = %v", err)
	}
	if r.a.bearer(r.env, "a") != "" {
		t.Fatal("cached")
	}
}

type redirectTransport struct{ loc string }

func (rt *redirectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h := http.Header{"Location": {rt.loc}}
	return &http.Response{StatusCode: 302, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

func TestTokenRedirectNotFollowed(t *testing.T) {
	for _, loc := range []string{"https://auth.docker.io/other", "https://evil.example/t"} {
		r := newRig(t, false, okToken(""))
		rt := &redirectTransport{loc: loc}
		st, _ := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
		t.Cleanup(func() { _ = st.Close() })
		f := mirror.NewFetcher(mirror.FetcherOptions{Internet: func() bool { return true }, Transport: rt, Logger: slog.New(slog.DiscardHandler)})
		r.env.Cache = mirror.NewCache(st, f)
		_, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge)
		if !errors.Is(err, mirror.ErrUpstream) || errors.Is(err, mirror.ErrHostNotAllowed) {
			t.Fatalf("%s: err = %v", loc, err)
		}
	}
}

// recvTimeout bounds every wait of the single-flight tests: a regression
// fails fast and names the signal instead of hanging until go test's
// timeout.
const recvTimeout = 5 * time.Second

// recv receives one value from ch, failing the test when none arrives
// within recvTimeout.
func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(recvTimeout):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// waitGroup waits for wg within recvTimeout.
func waitGroup(t *testing.T, wg *sync.WaitGroup, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	recv(t, done, what)
}

// blockingRig answers token requests only after release is called and
// signals each request on started; onJoin signals on joined. release runs
// at cleanup too, so a failed test never leaves the transport blocked.
func blockingRig(t *testing.T) (r *testRig, started, joined chan struct{}, release func()) {
	t.Helper()
	started, joined = make(chan struct{}, 16), make(chan struct{}, 16)
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	r = newRig(t, false, func(*http.Request) (int, string) {
		started <- struct{}{}
		<-gate
		return 200, `{"token":"t"}`
	})
	r.a.onJoin = func() { joined <- struct{}{} }
	return r, started, joined, release
}

func TestTokenSingleFlight(t *testing.T) {
	r, started, joined, release := blockingRig(t)
	var wg sync.WaitGroup
	call := func() {
		defer wg.Done()
		if tok, err := r.a.refresh(context.Background(), r.env, "a", dockerChallenge); err != nil || tok != "t" {
			t.Errorf("tok=%q err=%v", tok, err)
		}
	}
	wg.Add(1)
	go call()
	recv(t, started, "the leader's token request")
	for range 4 {
		wg.Add(1)
		go call()
	}
	for range 4 {
		recv(t, joined, "a caller joining the flight")
	}
	release()
	waitGroup(t, &wg, "the callers to return")
	if n := r.ft.count(); n != 1 {
		t.Fatalf("token requests = %d, want 1", n)
	}
}

func TestTokenSingleFlightLeaderCancelled(t *testing.T) {
	r, started, joined, release := blockingRig(t)
	lctx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := r.a.refresh(lctx, r.env, "a", dockerChallenge)
		leaderErr <- err
	}()
	recv(t, started, "the leader's token request")
	waiter := make(chan string, 1)
	go func() {
		tok, _ := r.a.refresh(context.Background(), r.env, "a", dockerChallenge)
		waiter <- tok
	}()
	recv(t, joined, "the waiter joining the flight")
	cancel()
	if err := recv(t, leaderErr, "the cancelled leader"); !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v", err)
	}
	release()
	if tok := recv(t, waiter, "the waiter's token"); tok != "t" {
		t.Fatalf("waiter token = %q", tok)
	}
	if n := r.ft.count(); n != 1 {
		t.Fatalf("requests = %d", n)
	}
}

func TestWarnedSetBounded(t *testing.T) {
	r := newRig(t, false, okToken(`{}`))
	for i := range maxWarned + 50 {
		r.a.warnRefused("hub", &url.URL{Host: fmt.Sprintf("h%d.example", i)})
	}
	if len(r.a.warnedOn) > maxWarned {
		t.Fatalf("warnedOn = %d", len(r.a.warnedOn))
	}
}

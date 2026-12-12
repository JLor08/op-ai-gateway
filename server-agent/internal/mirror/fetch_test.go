// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// fakeTransport answers requests from a handler and records them.
type fakeTransport struct {
	mu   sync.Mutex
	reqs []*http.Request
	h    func(*http.Request) (*http.Response, error)
}

func (f *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	return f.h(r)
}

func (f *fakeTransport) requests() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.reqs...)
}

func respond(r *http.Request, status int, body string, hdr ...string) *http.Response {
	h := http.Header{}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Set(hdr[i], hdr[i+1])
	}
	return &http.Response{
		StatusCode: status, Header: h, Request: r,
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
	}
}

func redirectTo(r *http.Request, loc string) *http.Response {
	return respond(r, http.StatusFound, "", "Location", loc)
}

func testSource() Source {
	return Source{
		Name: "pypi", Type: "pypi", BaseURLField: "index_url",
		Config:        map[string]string{"index_url": "https://hub.example/simple"},
		RedirectHosts: []string{"files.example", "cdn.hub.example"},
	}
}

func newTestFetcher(rt http.RoundTripper, online bool, env map[string]string) *Fetcher {
	return NewFetcher(FetcherOptions{
		Internet:  func() bool { return online },
		Transport: rt,
		Getenv:    func(k string) string { return env[k] },
		Logger:    slog.New(slog.DiscardHandler),
	})
}

func TestFetcherRefusesHTTP(t *testing.T) {
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) { return respond(r, 200, "ok"), nil }}
	f := newTestFetcher(ft, true, nil)
	_, err := f.Get(context.Background(), testSource(), "http://hub.example/simple/x/", nil)
	if !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("plain http: err = %v, want ErrHostNotAllowed", err)
	}
	src := testSource()
	src.Config = map[string]string{"index_url": "http://hub.example/simple"}
	if _, err := src.BaseHost(); err == nil {
		t.Fatal("BaseHost accepted an http base URL")
	}
	if _, err := f.Get(context.Background(), src, "https://hub.example/simple/x/", nil); err == nil {
		t.Fatal("Get accepted a source with an http base URL")
	}
	if n := len(ft.requests()); n != 0 {
		t.Fatalf("%d requests made, want 0", n)
	}
}

func TestFetcherRedirectAllowlist(t *testing.T) {
	get := func(t *testing.T, h func(*http.Request) (*http.Response, error)) (*fakeTransport, *http.Response, error) {
		t.Helper()
		ft := &fakeTransport{h: h}
		resp, err := newTestFetcher(ft, true, nil).Get(context.Background(), testSource(), "https://hub.example/simple/a", nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return ft, resp, err
	}
	t.Run("listed host followed", func(t *testing.T) {
		ft, resp, err := get(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "hub.example" {
				return redirectTo(r, "https://files.example/a.whl"), nil
			}
			return respond(r, 200, "wheel"), nil
		})
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("err = %v, resp = %v", err, resp)
		}
		if reqs := ft.requests(); len(reqs) != 2 || reqs[1].URL.Host != "files.example" {
			t.Fatalf("requests = %v", reqs)
		}
	})
	t.Run("other host refused", func(t *testing.T) {
		ft, _, err := get(t, func(r *http.Request) (*http.Response, error) {
			return redirectTo(r, "https://evil.example/a.whl"), nil
		})
		if !errors.Is(err, ErrHostNotAllowed) {
			t.Fatalf("err = %v, want ErrHostNotAllowed", err)
		}
		if n := len(ft.requests()); n != 1 {
			t.Fatalf("%d requests, want 1 (the refused host is never contacted)", n)
		}
	})
	t.Run("https to http refused", func(t *testing.T) {
		_, _, err := get(t, func(r *http.Request) (*http.Response, error) {
			return redirectTo(r, "http://hub.example/simple/b"), nil
		})
		if !errors.Is(err, ErrHostNotAllowed) {
			t.Fatalf("err = %v, want ErrHostNotAllowed", err)
		}
	})
	chain := func(hops int) func(*http.Request) (*http.Response, error) {
		return func(r *http.Request) (*http.Response, error) {
			n := strings.Count(r.URL.Path, "/r")
			if n < hops {
				return redirectTo(r, r.URL.Path+"/r"), nil
			}
			return respond(r, 200, "done"), nil
		}
	}
	t.Run("five hops followed", func(t *testing.T) {
		ft, resp, err := get(t, chain(5))
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("err = %v", err)
		}
		if n := len(ft.requests()); n != 6 {
			t.Fatalf("%d requests, want 6", n)
		}
	})
	t.Run("sixth hop refused", func(t *testing.T) {
		ft, _, err := get(t, chain(6))
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
		if n := len(ft.requests()); n != 6 {
			t.Fatalf("%d requests, want 6", n)
		}
	})
}

func TestFetcherCredentialOnlyToBaseHost(t *testing.T) {
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "hub.example" {
			// cdn.hub.example is a subdomain: net/http alone would keep the
			// header on this redirect.
			return redirectTo(r, "https://cdn.hub.example/blob"), nil
		}
		return respond(r, 200, "blob"), nil
	}}
	src := testSource()
	src.CredentialEnv = "OP_MIRROR_CRED_HUB"
	f := newTestFetcher(ft, true, map[string]string{"OP_MIRROR_CRED_HUB": "s3cret"})
	hdr := http.Header{"Authorization": {"Bearer caller-supplied"}}
	resp, err := f.Get(context.Background(), src, "https://hub.example/simple/a", hdr)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reqs := ft.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want 2", len(reqs))
	}
	if got := reqs[0].Header.Get("Authorization"); got != "Bearer s3cret" {
		t.Fatalf("base host Authorization = %q", got)
	}
	if got := reqs[1].Header.Get("Authorization"); got != "" {
		t.Fatalf("redirect host Authorization = %q, want none", got)
	}

	// A direct request to a redirect host carries no credential either.
	resp, err = f.Get(context.Background(), src, "https://files.example/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := ft.requests()[2].Header.Get("Authorization"); got != "" {
		t.Fatalf("direct redirect-host Authorization = %q, want none", got)
	}
}

// TestFetcherRefusesCredentialOutsideNamespace: the gateway names the
// variable, so the agent reads only OP_MIRROR_CRED_*; any other name (the
// agent's own key, storage_hf_token_env's variable) sends no credential and
// logs one warning naming the variable, never its value.
func TestFetcherRefusesCredentialOutsideNamespace(t *testing.T) {
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) { return respond(r, 200, "ok"), nil }}
	var logs strings.Builder
	f := NewFetcher(FetcherOptions{
		Internet:  func() bool { return true },
		Transport: ft,
		Getenv:    func(string) string { return "agent-secret" },
		Logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	})
	for _, name := range []string{"OP_AGENT_TOKEN", "HF_TOKEN", "OP_MIRROR_CRED_", "op_mirror_cred_x"} {
		src := testSource()
		src.CredentialEnv = name
		for range 2 {
			resp, err := f.Get(context.Background(), src, "https://hub.example/simple/a", nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
		}
		if strings.Count(logs.String(), "variable="+name+"\n") != 1 {
			t.Fatalf("%s: want one warning naming it, logs:\n%s", name, logs.String())
		}
	}
	for _, r := range ft.requests() {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q sent for a refused variable", got)
		}
	}
	if strings.Contains(logs.String(), "agent-secret") {
		t.Fatalf("a value reached the log: %s", logs.String())
	}
}

func TestFetcherOffline(t *testing.T) {
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) { return respond(r, 200, "ok"), nil }}
	_, err := newTestFetcher(ft, false, nil).Get(context.Background(), testSource(), "https://hub.example/simple/", nil)
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("err = %v, want ErrOffline", err)
	}
	if n := len(ft.requests()); n != 0 {
		t.Fatalf("%d requests made offline", n)
	}
}

func TestFetcherIgnoresEnvProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	f := NewFetcher(FetcherOptions{Internet: func() bool { return true }, Logger: slog.New(slog.DiscardHandler)})
	tr, ok := f.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("default transport is %T", f.client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("default transport has a Proxy function")
	}
	if !tr.DisableCompression {
		t.Fatal("default transport may transparently decompress")
	}
}

func TestFetcherUpstreamFailures(t *testing.T) {
	t.Run("5xx", func(t *testing.T) {
		ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) { return respond(r, 503, "down"), nil }}
		_, err := newTestFetcher(ft, true, nil).Get(context.Background(), testSource(), "https://hub.example/simple/", nil)
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		ft := &fakeTransport{h: func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }}
		_, err := newTestFetcher(ft, true, nil).Get(context.Background(), testSource(), "https://hub.example/simple/", nil)
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
	})
	t.Run("4xx is returned", func(t *testing.T) {
		ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) { return respond(r, 404, "nope"), nil }}
		resp, err := newTestFetcher(ft, true, nil).Get(context.Background(), testSource(), "https://hub.example/simple/", nil)
		if err != nil || resp.StatusCode != 404 {
			t.Fatalf("err = %v, resp = %v", err, resp)
		}
		_ = resp.Body.Close()
	})
}

func TestSourceBaseHost(t *testing.T) {
	for _, tc := range []struct {
		field, url, want string
		ok               bool
	}{
		{"index_url", "https://Hub.Example/simple", "hub.example", true},
		{"index_url", "https://hub.example:443/simple", "hub.example", true},
		{"index_url", "https://127.0.0.1:8443/simple", "127.0.0.1:8443", true},
		{"index_url", "http://hub.example/simple", "", false},
		{"index_url", "https:///simple", "", false},
		{"other", "https://hub.example/simple", "", false},
		{"", "https://hub.example/simple", "", false},
	} {
		src := Source{Name: "s", BaseURLField: tc.field, Config: map[string]string{"index_url": tc.url}}
		got, err := src.BaseHost()
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("BaseHost(%s=%q) = %q, %v; want %q, ok=%v", tc.field, tc.url, got, err, tc.want, tc.ok)
		}
	}
}

func TestFetcherErrorsCarryNoQuery(t *testing.T) {
	for name, h := range map[string]func(*http.Request) (*http.Response, error){
		"transport error": func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") },
		"refused redirect": func(r *http.Request) (*http.Response, error) {
			return redirectTo(r, "https://evil.example/x?sig=SECRET-REDIRECT"), nil
		},
		"redirect loop": func(r *http.Request) (*http.Response, error) {
			return redirectTo(r, r.URL.Path+"/r?sig=SECRET-LOOP"), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newTestFetcher(&fakeTransport{h: h}, true, nil).Get(context.Background(), testSource(), "https://hub.example/simple/a?sig=SECRET-QUERY", nil)
			if err == nil {
				t.Fatal("no error")
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "sig=") {
				t.Fatalf("error text carries the query: %q", err)
			}
		})
	}
}

func TestFetcherWildcardRedirectHost(t *testing.T) {
	run := func(t *testing.T, pattern, target string) error {
		t.Helper()
		src := testSource()
		src.RedirectHosts = []string{pattern}
		ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "hub.example" {
				return redirectTo(r, "https://"+target+"/a"), nil
			}
			return respond(r, 200, "ok"), nil
		}}
		resp, err := newTestFetcher(ft, true, nil).Get(context.Background(), src, "https://hub.example/simple/a", nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	for _, host := range []string{"us.aws.cdn.hf.co", "cas-bridge.xethub.hf.co"} {
		if err := run(t, "*.hf.co", host); err != nil {
			t.Errorf("redirect to %s: %v", host, err)
		}
	}
	for _, host := range []string{"hf.co", "evilhf.co", "hf.co.evil.example"} {
		if err := run(t, "*.hf.co", host); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("redirect to %s: err = %v, want ErrHostNotAllowed", host, err)
		}
	}
	if err := run(t, "*.co", "hf.co"); !errors.Is(err, ErrHostNotAllowed) {
		t.Errorf("*.co matched hf.co: %v", err)
	}
	if err := run(t, "*.co", "a.hf.co"); !errors.Is(err, ErrHostNotAllowed) {
		t.Errorf("*.co matched a.hf.co: %v", err)
	}
}

func TestStatusErrorHeaderSanitized(t *testing.T) {
	resp := &http.Response{StatusCode: 404, Header: http.Header{}}
	resp.Header.Set("X-Error-Code", "Entry\x00Not\x7fFound\xc3\xa9\r")
	resp.Header.Set("X-Error-Message", strings.Repeat("m", 600))
	resp.Header.Set("X-Other", "x")
	se := newStatusError(resp)
	if got := se.Header.Get("X-Error-Code"); got != "EntryNotFound" {
		t.Errorf("X-Error-Code = %q", got)
	}
	if got := se.Header.Get("X-Error-Message"); got != strings.Repeat("m", 256) {
		t.Errorf("X-Error-Message length = %d, want 256", len(got))
	}
	if len(se.Header) != 2 {
		t.Errorf("Header = %v", se.Header)
	}
	if empty := newStatusError(&http.Response{StatusCode: 404, Header: http.Header{"X-Error-Code": {"\x01\x02"}}}); len(empty.Header) != 0 {
		t.Errorf("a value without printable bytes was kept: %v", empty.Header)
	}
}

func TestUpstreamHeadersOnlyToBaseHost(t *testing.T) {
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "hub.example" {
			return redirectTo(r, "https://files.example/blob"), nil
		}
		return respond(r, 200, "ok"), nil
	}}
	f := newTestFetcher(ft, true, nil)
	src := testSource()
	calls := 0
	src.UpstreamHeaders = func(h http.Header) {
		calls++
		h.Set("Accept", "a/b")
		h.Set("Authorization", "Bearer t1")
	}
	resp, err := f.Get(context.Background(), src, "https://hub.example/simple/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reqs := ft.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if reqs[0].Header.Get("Accept") != "a/b" || reqs[0].Header.Get("Authorization") != "Bearer t1" {
		t.Fatalf("base request headers = %v", reqs[0].Header)
	}
	if reqs[1].Header.Get("Accept") != "a/b" || reqs[1].Header.Get("Authorization") != "" {
		t.Fatalf("redirect request headers = %v", reqs[1].Header)
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}
}

func TestCredentialBasicScheme(t *testing.T) {
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) { return respond(r, 200, "ok"), nil }}
	var logs strings.Builder
	env := map[string]string{"OP_MIRROR_CRED_X": "u:p"}
	f := NewFetcher(FetcherOptions{
		Internet: func() bool { return true }, Transport: ft,
		Getenv: func(k string) string { return env[k] },
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	src := testSource()
	src.CredentialEnv, src.CredentialScheme = "OP_MIRROR_CRED_X", CredentialBasic
	get := func() {
		resp, err := f.Get(context.Background(), src, "https://hub.example/simple/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	get()
	if got := ft.requests()[0].Header.Get("Authorization"); got != "Basic dTpw" {
		t.Fatalf("Authorization = %q, want Basic dTpw", got)
	}
	env["OP_MIRROR_CRED_X"] = "nocolon"
	get()
	get()
	reqs := ft.requests()
	for _, r := range reqs[1:] {
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("a value without a colon sent %q", r.Header.Get("Authorization"))
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Fatalf("warnings = %d, want 1: %s", n, logs.String())
	}
	if strings.Contains(logs.String(), "nocolon") {
		t.Fatal("the credential value was logged")
	}
}

func TestStatusErrorChallenge(t *testing.T) {
	const ch = `Bearer realm="https://auth.example/token",service="s"`
	long := strings.Repeat("a", 2000)
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/plain":
			return respond(r, 401, "", "WWW-Authenticate", ch), nil
		case "/long":
			return respond(r, 401, "", "WWW-Authenticate", long), nil
		case "/off":
			if r.URL.Host == "hub.example" {
				return redirectTo(r, "https://files.example/off"), nil
			}
			return respond(r, 401, "", "WWW-Authenticate", ch), nil
		}
		return respond(r, 404, ""), nil
	}}
	f := newTestFetcher(ft, true, nil)
	src := testSource()
	statusOf := func(path string) *StatusError {
		t.Helper()
		resp, err := f.Get(context.Background(), src, "https://hub.example"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return (&Cache{}).statusError(src, resp)
	}
	if got := statusOf("/plain").Challenge; got != ch {
		t.Fatalf("Challenge = %q, want %q", got, ch)
	}
	if got := statusOf("/off").Challenge; got != "" {
		t.Fatalf("redirect-host 401 Challenge = %q, want empty", got)
	}
	if got := statusOf("/long").Challenge; got != long[:1024] {
		t.Fatalf("long Challenge has %d bytes, want 1024", len(got))
	}
}

func TestUpstreamHeadersOnRedirectBackToBase(t *testing.T) {
	hop := 0
	ft := &fakeTransport{h: func(r *http.Request) (*http.Response, error) {
		hop++
		switch hop {
		case 1:
			return redirectTo(r, "https://files.example/mid"), nil
		case 2:
			return redirectTo(r, "https://hub.example/back"), nil
		}
		return respond(r, 200, "ok"), nil
	}}
	f := newTestFetcher(ft, true, nil)
	src := testSource()
	n := 0
	src.UpstreamHeaders = func(h http.Header) {
		n++
		h.Set("X-Hop", strings.Repeat("b", n))
		h.Set("Authorization", "Bearer t")
	}
	resp, err := f.Get(context.Background(), src, "https://hub.example/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reqs := ft.requests()
	if len(reqs) != 3 || n != 2 {
		t.Fatalf("requests = %d, hook calls = %d; want 3 and 2", len(reqs), n)
	}
	if reqs[1].Header.Get("Authorization") != "" {
		t.Fatal("the foreign hop carried Authorization")
	}
	if reqs[2].Header.Get("Authorization") != "Bearer t" || reqs[2].Header.Get("X-Hop") != "bb" {
		t.Fatalf("back-to-base hop headers = %v", reqs[2].Header)
	}
}

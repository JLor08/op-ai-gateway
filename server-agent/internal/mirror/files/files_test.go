// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	githubPreset = "*/*/releases/latest,*/*/archive/refs/heads"
	tarPath      = "cli/cli/releases/download/v2.60.0/gh.tgz"
)

// fakeUpstream answers the fetcher in memory (any host, no TLS) and counts
// the requests per host+path.
type fakeUpstream struct {
	mu   sync.Mutex
	hits map[string]int
	// pages maps host+path to its body; redirects maps host+path to a
	// Location.
	pages     map[string][]byte
	redirects map[string]string
	statuses  map[string]int
}

func newFakeUpstream() *fakeUpstream {
	return &fakeUpstream{hits: map[string]int{}, pages: map[string][]byte{}, redirects: map[string]string{}, statuses: map[string]int{}}
}

func (u *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	k := r.URL.Host + r.URL.EscapedPath()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hits[k]++
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	switch {
	case u.redirects[k] != "":
		resp.StatusCode = http.StatusFound
		resp.Header.Set("Location", u.redirects[k])
	case u.statuses[k] != 0:
		resp.StatusCode = u.statuses[k]
	default:
		if b, ok := u.pages[k]; ok {
			resp.StatusCode, resp.Body, resp.ContentLength = http.StatusOK, io.NopCloser(bytes.NewReader(b)), int64(len(b))
			resp.Header.Set("Content-Type", "application/gzip")
		}
	}
	return resp, nil
}

func (u *fakeUpstream) total() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.hits {
		n += c
	}
	return n
}

func (u *fakeUpstream) set(k string, b []byte) {
	u.mu.Lock()
	u.pages[k] = b
	u.mu.Unlock()
}

func testSource() mirror.Source {
	return mirror.Source{
		Name: "gh", Type: "files", BaseURLField: BaseURLField, AllowUnverified: true,
		Config:        map[string]string{BaseURLField: "https://github.com", MutablePathsField: githubPreset},
		RedirectHosts: []string{"objects.githubusercontent.com", "release-assets.githubusercontent.com"},
	}
}

type env struct {
	up     *fakeUpstream
	online atomic.Bool
	st     *store.Store
	cache  *mirror.Cache
	src    mirror.Source
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{up: newFakeUpstream(), src: testSource()}
	e.online.Store(true)
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: e.online.Load, Transport: e.up,
		Getenv: func(string) string { return "" }, Logger: slog.New(slog.DiscardHandler),
	})
	e.cache = mirror.NewCache(st, f)
	return e
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool // the handler aborted the connection (a failed stream)
}

func (e *env) get(t *testing.T, origin store.Origin, target string, h http.Header) answer {
	t.Helper()
	return e.getWith(t, New().Handler(mirror.Env{Source: e.src, Cache: e.cache, Origin: origin}), target, h)
}

func (e *env) getWith(t *testing.T, handler http.Handler, target string, h http.Header) answer {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/"+target, http.NoBody)
	for k, v := range h {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	aborted := false
	func() {
		defer func() {
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					panic(p)
				}
				aborted = true
			}
		}()
		handler.ServeHTTP(rec, req)
	}()
	res := rec.Result()
	b, _ := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header, b, aborted}
}

func (a answer) code() string {
	var v struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(a.body, &v)
	return v.Code
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func expect(sum string) http.Header {
	h := http.Header{}
	h.Set(mirror.HeaderExpectSHA256, sum)
	return h
}

func TestFilesOnDemandStoredUnverified(t *testing.T) {
	e := newEnv(t)
	body := []byte("tarball bytes")
	e.up.set("github.com/"+tarPath, body)
	a := e.get(t, store.OriginOnDemand, tarPath, nil)
	if a.status != 200 || !bytes.Equal(a.body, body) {
		t.Fatalf("first GET = %d %q", a.status, a.body)
	}
	ent, ok := e.st.Lookup("gh", tarPath)
	if !ok || !ent.Unverified || ent.SHA256 != sha(body) {
		t.Fatalf("entry %+v %v", ent, ok)
	}
	before := e.up.total()
	a = e.get(t, store.OriginOnDemand, tarPath, nil)
	if a.status != 200 || !bytes.Equal(a.body, body) {
		t.Fatalf("second GET = %d %q", a.status, a.body)
	}
	if e.up.total() != before {
		t.Error("second GET hit the upstream")
	}
	if a.header.Get(mirror.HeaderUnverified) != "1" || a.header.Get(mirror.HeaderSHA256) != sha(body) {
		t.Errorf("headers %v", a.header)
	}
}

func TestFilesRedirectToReleaseAssets(t *testing.T) {
	e := newEnv(t)
	body := []byte("asset")
	e.up.redirects["github.com/o/r/releases/download/v1/a"] = "https://release-assets.githubusercontent.com/x/a"
	e.up.set("release-assets.githubusercontent.com/x/a", body)
	if a := e.get(t, store.OriginOnDemand, "o/r/releases/download/v1/a", nil); a.status != 200 || !bytes.Equal(a.body, body) {
		t.Fatalf("redirect to release-assets = %d %q", a.status, a.body)
	}
	e.up.redirects["github.com/o/r/releases/download/v1/b"] = "https://example.org/b"
	a := e.get(t, store.OriginOnDemand, "o/r/releases/download/v1/b", nil)
	if a.status != 502 || a.code() != "mirror.host_not_allowed" {
		t.Fatalf("redirect to example.org = %d %s", a.status, a.body)
	}
}

func TestMutablePathRefused(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"cli/cli/releases/latest/download/gh.tgz", "o/r/archive/refs/heads/main.tar.gz"} {
		a := e.get(t, store.OriginOnDemand, p, nil)
		if a.status != 409 || a.code() != "mirror.mutable_path" {
			t.Errorf("%s = %d %s", p, a.status, a.body)
		}
	}
	if e.up.total() != 0 {
		t.Errorf("upstream requests = %d", e.up.total())
	}
	e.up.set("github.com/o/r/releases/download/latest/x", []byte("x"))
	if a := e.get(t, store.OriginOnDemand, "o/r/releases/download/latest/x", nil); a.status != 200 {
		t.Errorf("tag named latest = %d %s", a.status, a.body)
	}
}

func TestMutablePath(t *testing.T) {
	for _, tc := range []struct {
		patterns, path string
		want           bool
	}{
		{"", "a/b", false},
		{"a/b", "a/b/c", true},
		{"a/b", "a", false},
		{"*/*/releases/latest", "o/r/releases/latest/download/x", true},
		{"*/*/releases/latest", "o/r/releases/download/latest/x", false},
		{"x/y, a/*", "a/b", false}, // a space makes the pattern not match
		{"x/y,a/*", "a/b", true},
		{"[", "a", false},
	} {
		if got := MutablePath(tc.patterns, tc.path); got != tc.want {
			t.Errorf("MutablePath(%q, %q) = %v, want %v", tc.patterns, tc.path, got, tc.want)
		}
	}
}

func TestFilesBadRequests(t *testing.T) {
	e := newEnv(t)
	for _, target := range []string{"a/b?x=1", "a/b?", "", "a//b", "a/./b", "a/../b", "a/b/", "a/%3F", "a/%01", strings.Repeat("a/", 600)} {
		a := e.get(t, store.OriginOnDemand, target, nil)
		if a.status != 400 || a.code() != "mirror.bad_request" {
			t.Errorf("%q = %d %s", target, a.status, a.body)
		}
	}
	if e.up.total() != 0 {
		t.Errorf("upstream requests = %d", e.up.total())
	}
}

func TestFilesQueryRefused(t *testing.T) {
	e := newEnv(t)
	if a := e.get(t, store.OriginOnDemand, "a/b?x=1", nil); a.status != 400 || a.code() != "mirror.bad_request" {
		t.Fatalf("= %d %s", a.status, a.body)
	}
}

func TestFilesPathEscapedUpstream(t *testing.T) {
	e := newEnv(t)
	e.up.set("github.com/o/r/releases/download/v1/a%20b+.txt", []byte("x"))
	a := e.get(t, store.OriginOnDemand, "o/r/releases/download/v1/a%20b+.txt", nil)
	if a.status != 200 {
		t.Fatalf("= %d %s", a.status, a.body)
	}
	if _, ok := e.st.Lookup("gh", "o/r/releases/download/v1/a b+.txt"); !ok {
		t.Error("key is not the decoded path")
	}
}

func TestFilesPrefillHashVerifies(t *testing.T) {
	e := newEnv(t)
	body := []byte("good bytes")
	e.up.set("github.com/"+tarPath, body)
	a := e.get(t, store.OriginPrefill, tarPath, expect(sha(body)))
	if a.status != 200 || !bytes.Equal(a.body, body) {
		t.Fatalf("= %d %q", a.status, a.body)
	}
	ent, ok := e.st.Lookup("gh", tarPath)
	if !ok || ent.Unverified || ent.SHA256 != sha(body) {
		t.Fatalf("entry %+v %v", ent, ok)
	}

	e2 := newEnv(t)
	e2.up.set("github.com/"+tarPath, body)
	a = e2.get(t, store.OriginPrefill, tarPath, expect(sha([]byte("other"))))
	if !a.aborted && (a.status != 502 || a.code() != "mirror.integrity_failed") {
		t.Fatalf("a wrong hash: aborted=%v status=%d %s", a.aborted, a.status, a.body)
	}
	if _, ok := e2.st.Lookup("gh", tarPath); ok {
		t.Error("a wrong hash left an entry")
	}
}

func TestFilesPrefillHashReplacesMismatchingEntry(t *testing.T) {
	e := newEnv(t)
	a1, b1 := []byte("body A"), []byte("body B!")
	e.up.set("github.com/"+tarPath, a1)
	if a := e.get(t, store.OriginOnDemand, tarPath, nil); a.status != 200 {
		t.Fatalf("seed = %d", a.status)
	}
	e.up.set("github.com/"+tarPath, b1)
	a := e.get(t, store.OriginPrefill, tarPath, expect(sha(b1)))
	if a.status != 200 || !bytes.Equal(a.body, b1) {
		t.Fatalf("= %d %q", a.status, a.body)
	}
	ent, ok := e.st.Lookup("gh", tarPath)
	if !ok || ent.Unverified || ent.SHA256 != sha(b1) {
		t.Fatalf("entry %+v %v", ent, ok)
	}
}

func TestFilesPrefillHashReplacesVerifiedEntryWithOtherHash(t *testing.T) {
	e := newEnv(t)
	a1, b1 := []byte("body A"), []byte("body B!")
	e.up.set("github.com/"+tarPath, a1)
	if a := e.get(t, store.OriginPrefill, tarPath, expect(sha(a1))); a.status != 200 {
		t.Fatalf("seed = %d", a.status)
	}
	e.up.set("github.com/"+tarPath, b1)
	a := e.get(t, store.OriginPrefill, tarPath, expect(sha(b1)))
	if a.status != 200 || !bytes.Equal(a.body, b1) {
		t.Fatalf("= %d %q", a.status, a.body)
	}
	ent, ok := e.st.Lookup("gh", tarPath)
	if !ok || ent.Unverified || ent.SHA256 != sha(b1) {
		t.Fatalf("entry %+v %v", ent, ok)
	}
}

func TestFilesExpectHeaderIgnoredOnDemand(t *testing.T) {
	e := newEnv(t)
	body := []byte("bytes")
	e.up.set("github.com/"+tarPath, body)
	a := e.get(t, store.OriginOnDemand, tarPath, expect(sha(body)))
	if a.status != 200 {
		t.Fatalf("= %d", a.status)
	}
	if ent, ok := e.st.Lookup("gh", tarPath); !ok || !ent.Unverified {
		t.Fatalf("entry %+v %v", ent, ok)
	}
}

func TestFilesMissOffline(t *testing.T) {
	e := newEnv(t)
	e.online.Store(false)
	a := e.get(t, store.OriginOnDemand, tarPath, nil)
	if a.status != 404 || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("= %d %v", a.status, a.header)
	}
	if e.up.total() != 0 {
		t.Error("upstream request while offline")
	}
	if _, ok := e.st.Lookup("gh", tarPath); ok {
		t.Error("something stored")
	}
}

func TestFilesUpstreamNotFoundIsNativeNotFound(t *testing.T) {
	e := newEnv(t)
	for _, st := range []int{404, 410} {
		e.up.statuses["github.com/o/r/releases/download/v1/n"] = st
		a := e.get(t, store.OriginOnDemand, "o/r/releases/download/v1/n", nil)
		if a.status != 404 || a.header.Get(mirror.HeaderMirror) != "" {
			t.Errorf("upstream %d -> %d %v", st, a.status, a.header)
		}
	}
	e.up.statuses["github.com/o/r/releases/download/v1/s"] = 500
	if a := e.get(t, store.OriginOnDemand, "o/r/releases/download/v1/s", nil); a.status != 502 || a.code() != "mirror.upstream_failed" {
		t.Errorf("500 -> %d %s", a.status, a.body)
	}
}

func TestFilesPrefillRefusesAnEntryThatComesBackWithAnotherHash(t *testing.T) {
	e := newEnv(t)
	a1, c1, want := []byte("body A"), []byte("body C"), []byte("body B")
	e.up.set("github.com/"+tarPath, want)
	if a := e.get(t, store.OriginOnDemand, tarPath, nil); a.status != 200 {
		t.Fatalf("seed = %d", a.status)
	}
	_ = a1
	h := New().Handler(mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginPrefill})
	h.(*handler).remove = func(src mirror.Source, key string) error {
		if err := e.cache.Remove(src, key); err != nil {
			return err
		}
		// Another writer stores a verified entry of a third hash meanwhile.
		w, err := e.st.Begin(src.Name, key, store.KindArtifact)
		if err != nil {
			return err
		}
		if _, err := w.Write(c1); err != nil {
			return err
		}
		_, err = w.Commit(nil, store.OriginOnDemand, sha(c1))
		return err
	}
	a := e.getWith(t, h, tarPath, expect(sha([]byte("wanted"))))
	if a.status != 502 || a.code() != "mirror.integrity_failed" || a.header.Get(mirror.HeaderSHA256) != "" {
		t.Fatalf("= %d %s %v", a.status, a.body, a.header)
	}
}

func TestFilesTypeDescriptor(t *testing.T) {
	typ := New().Type()
	if typ.Type != "files" || typ.AdapterVersion != 1 || !typ.Primary || !typ.Unverified || len(typ.TargetFields) != 0 {
		t.Fatalf("type %+v", typ)
	}
	if len(typ.ConfigFields) != 2 {
		t.Fatalf("config fields %+v", typ.ConfigFields)
	}
	if f := typ.ConfigFields[0]; f.Name != "base_url" || f.Kind != "url" || !f.Required {
		t.Errorf("field 0 %+v", f)
	}
	if f := typ.ConfigFields[1]; f.Name != "mutable_paths" || f.Kind != "pattern" || f.Required || f.Pattern != "[A-Za-z0-9._*/,-]{0,1024}" {
		t.Errorf("field 1 %+v", f)
	}
	if len(typ.Presets) != 1 {
		t.Fatalf("presets %+v", typ.Presets)
	}
	p := typ.Presets[0]
	if p.Name != "github" || p.Config["base_url"] != "https://github.com" ||
		p.Config["mutable_paths"] != "*/*/releases/latest,*/*/archive/refs/heads" ||
		len(p.Config) != 2 || len(p.RedirectHosts) != 2 ||
		p.RedirectHosts[0] != "objects.githubusercontent.com" || p.RedirectHosts[1] != "release-assets.githubusercontent.com" {
		t.Errorf("preset %+v", p)
	}
	if New().BaseURLField() != "base_url" {
		t.Error("BaseURLField")
	}
}

func TestFilesBadBaseURL(t *testing.T) {
	e := newEnv(t)
	for _, base := range []string{"", "http://github.com", "not a url"} {
		e.src.Config[BaseURLField] = base
		a := e.get(t, store.OriginOnDemand, tarPath, nil)
		if a.status != 502 || a.code() != "mirror.host_not_allowed" {
			t.Errorf("base %q = %d %s", base, a.status, a.body)
		}
	}
	if e.up.total() != 0 {
		t.Error("upstream request")
	}
}

func TestFilesMalformedExpectHeaderStoresUnverified(t *testing.T) {
	e := newEnv(t)
	e.up.set("github.com/"+tarPath, []byte("x"))
	if a := e.get(t, store.OriginPrefill, tarPath, expect("zz")); a.status != 200 {
		t.Fatalf("= %d", a.status)
	}
	if ent, ok := e.st.Lookup("gh", tarPath); !ok || !ent.Unverified {
		t.Fatalf("entry %+v %v", ent, ok)
	}
}

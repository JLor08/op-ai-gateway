// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package oci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	regHost  = "registry-1.docker.io"
	authHost = "auth.docker.io"
	cdnHost  = "production.cloudfront.docker.com"
	credEnv  = "OP_MIRROR_CRED_HUB"
	credVal  = "user:s3cret-value"

	typeIndex = "application/vnd.oci.image.index.v1+json"
	typeV2    = "application/vnd.docker.distribution.manifest.v2+json"
)

var (
	indexBody = []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	blobBody  = []byte("layer bytes of the test image")
)

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// doc is a manifest the fake registry serves.
type doc struct {
	ctype  string
	body   []byte
	digest string // Docker-Content-Digest sent ("" = none)
}

type seen struct{ host, path, auth string }

// fakeRegistry is Docker Hub behind the fetcher's transport: the token
// endpoint issues t1, t2, ...; manifests and blobs need a valid bearer
// token, else 401 with the challenge; a blob GET answers 307 to the CDN.
type fakeRegistry struct {
	mu        sync.Mutex
	log       []seen
	issued    int
	manifests map[string]doc    // path below /v2/
	blobs     map[string][]byte // digest -> body the CDN serves
	redirect  string            // CDN host of the blob redirect
	// valid reports whether a bearer token is accepted (nil: any t<n>).
	valid func(tok string) bool
	// basic makes the registry challenge with Basic.
	basic bool
	// realm, when set, replaces the challenge's token realm.
	realm string
	// forbid makes the registry answer 403 to an accepted token.
	forbid bool
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{
		manifests: map[string]doc{
			"library/ubuntu/manifests/24.04":                  {typeIndex, indexBody, digestOf(indexBody)},
			"library/ubuntu/manifests/22.04":                  {typeIndex, indexBody, ""},
			"library/ubuntu/manifests/" + digestOf(indexBody): {typeIndex, indexBody, digestOf(indexBody)},
		},
		blobs:    map[string][]byte{digestOf(blobBody): blobBody},
		redirect: cdnHost,
	}
}

func reply(r *http.Request, code int, body []byte, h http.Header) *http.Response {
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{
		StatusCode: code, Header: h, Body: io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)), Request: r,
	}
}

func (f *fakeRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, seen{r.URL.Host, r.URL.Path, r.Header.Get("Authorization")})
	switch r.URL.Host {
	case authHost:
		f.issued++
		return reply(r, 200, fmt.Appendf(nil, `{"token":"t%d","expires_in":300}`, f.issued), nil), nil
	case regHost:
		return f.registry(r), nil
	case cdnHost, "evil.example":
		if b, ok := f.blobs[strings.TrimPrefix(r.URL.Path, "/")]; ok {
			return reply(r, 200, b, http.Header{"Content-Type": {"application/octet-stream"}}), nil
		}
	}
	return reply(r, 404, nil, nil), nil
}

func (f *fakeRegistry) registry(r *http.Request) *http.Response {
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	tok, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ok := bearer && strings.HasPrefix(tok, "t")
	if f.valid != nil {
		ok = bearer && f.valid(tok)
	}
	if !ok || p == "" {
		realm := "https://auth.docker.io/token"
		if f.realm != "" {
			realm = f.realm
		}
		ch := `Bearer realm="` + realm + `",service="registry.docker.io"`
		if f.basic {
			ch = `Basic realm="registry"`
		}
		return reply(r, 401, []byte(`{"errors":[{"code":"UNAUTHORIZED","message":"upstream secret text"}]}`), http.Header{"Www-Authenticate": {ch}})
	}
	if f.forbid {
		return reply(r, 403, []byte(`{"errors":[{"code":"DENIED"}]}`), nil)
	}
	if d, found := f.manifests[p]; found {
		h := http.Header{"Content-Type": {d.ctype}}
		if d.digest != "" {
			h.Set("Docker-Content-Digest", d.digest)
		}
		return reply(r, 200, d.body, h)
	}
	if _, dg, found := strings.Cut(p, "/blobs/"); found {
		if _, have := f.blobs[dg]; have {
			return reply(r, 307, nil, http.Header{"Location": {"https://" + f.redirect + "/" + dg}})
		}
	}
	return reply(r, 404, []byte(`{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`), nil)
}

func (f *fakeRegistry) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeRegistry) count(host, pathPart string) int {
	n := 0
	for _, s := range f.requests() {
		if s.host == host && strings.Contains(s.path, pathPart) {
			n++
		}
	}
	return n
}

func (f *fakeRegistry) set(fn func(f *fakeRegistry)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// regRig is an oci adapter serving the "hub" source from the fake registry.
type regRig struct {
	t      *testing.T
	reg    *fakeRegistry
	st     *store.Store
	cache  *mirror.Cache
	h      http.Handler
	online atomic.Bool
	shift  atomic.Int64
	src    mirror.Source
}

func hubSource() mirror.Source {
	return mirror.Source{
		Name: "hub", Type: "oci", BaseURLField: BaseURLField,
		Config: map[string]string{
			BaseURLField: "https://" + regHost, AuthHostField: authHost, LibraryPrefixField: "true",
		},
		RedirectHosts: []string{cdnHost},
	}
}

func newRegRig(t *testing.T, mod func(*mirror.Source)) *regRig {
	t.Helper()
	r := &regRig{t: t, reg: newFakeRegistry(), src: hubSource()}
	if mod != nil {
		mod(&r.src)
	}
	r.online.Store(true)
	now := func() time.Time { return time.Now().Add(time.Duration(r.shift.Load())) }
	st, err := store.Open(t.TempDir(), store.Options{Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r.st = st
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: r.online.Load, Transport: r.reg, Logger: slog.New(slog.DiscardHandler),
		Getenv: func(k string) string {
			if k == credEnv {
				return credVal
			}
			return ""
		},
	})
	r.cache = mirror.NewCache(st, f)
	r.h = New().Handler(mirror.Env{Source: r.src, Cache: r.cache, Origin: store.OriginOnDemand})
	return r
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool
}

// errorBody is an OCI error answer.
type errorBody struct {
	Errors []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Detail  struct {
			MirrorCode string `json:"mirror_code"`
		} `json:"detail"`
	} `json:"errors"`
}

func (a answer) code() string {
	var e errorBody
	if json.Unmarshal(a.body, &e) != nil || len(e.Errors) == 0 {
		return ""
	}
	return e.Errors[0].Code
}

func (a answer) mirrorCode() string {
	var e errorBody
	if json.Unmarshal(a.body, &e) != nil || len(e.Errors) == 0 {
		return ""
	}
	return e.Errors[0].Detail.MirrorCode
}

func (r *regRig) do(method, target string, accept ...string) answer {
	r.t.Helper()
	req := httptest.NewRequest(method, "/"+target, http.NoBody)
	for _, a := range accept {
		req.Header.Add("Accept", a)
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
		r.h.ServeHTTP(rec, req)
	}()
	return answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes(), aborted: aborted}
}

func (r *regRig) get(target string, accept ...string) answer {
	r.t.Helper()
	return r.do(http.MethodGet, target, accept...)
}

func (r *regRig) stored(key string) (store.Entry, bool) {
	return r.st.Lookup(r.src.Name, key)
}

// age re-stores the entry of key as if fetched d ago.
func (r *regRig) age(key string, d time.Duration) {
	r.t.Helper()
	ent, ok := r.stored(key)
	if !ok {
		r.t.Fatalf("age: %s not stored", key)
	}
	b, err := r.st.OpenBlob(ent)
	if err != nil {
		r.t.Fatal(err)
	}
	body, err := io.ReadAll(b)
	_ = b.Close()
	if err != nil {
		r.t.Fatal(err)
	}
	r.shift.Store(int64(-d))
	defer r.shift.Store(0)
	w, err := r.st.Begin(r.src.Name, key, ent.Kind)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		r.t.Fatal(err)
	}
	if _, err := w.Commit(ent.Meta, ent.Origin, ""); err != nil {
		r.t.Fatal(err)
	}
}

// noChallenge fails when an answer carries WWW-Authenticate or Location.
func noChallenge(t *testing.T, a answer) {
	t.Helper()
	if a.header.Get("WWW-Authenticate") != "" || a.header.Get("Location") != "" {
		t.Fatalf("answer carries WWW-Authenticate/Location: %v", a.header)
	}
}

func wantError(t *testing.T, a answer, status int, code, mirrorCode string) {
	t.Helper()
	if a.status != status || a.code() != code || a.mirrorCode() != mirrorCode {
		t.Fatalf("answer %d %s, want %d %s/%s", a.status, a.body, status, code, mirrorCode)
	}
	if ct := a.header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("error Content-Type %q", ct)
	}
	if bytes.Contains(a.body, []byte("upstream secret text")) {
		t.Fatalf("upstream text passed through: %s", a.body)
	}
	noChallenge(t, a)
}

func TestPingAnswersLocally(t *testing.T) {
	r := newRegRig(t, nil)
	for _, p := range []string{"v2/", "v2"} {
		a := r.get(p)
		if a.status != 200 || string(a.body) != "{}" || a.header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
			t.Fatalf("%s: %d %q %v", p, a.status, a.body, a.header)
		}
	}
	if n := len(r.reg.requests()); n != 0 {
		t.Fatalf("%d upstream requests", n)
	}
}

func TestTagManifestTokenFlowAndDigestCopy(t *testing.T) {
	r := newRegRig(t, nil)
	a := r.get("v2/ubuntu/manifests/24.04")
	if a.status != 200 || !bytes.Equal(a.body, indexBody) {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
	if a.header.Get("Content-Type") != typeIndex || a.header.Get("Docker-Content-Digest") != digestOf(indexBody) ||
		a.header.Get("Content-Length") != strconv.Itoa(len(indexBody)) {
		t.Fatalf("headers %v", a.header)
	}
	got := r.reg.requests()
	if len(got) != 3 ||
		got[0] != (seen{regHost, "/v2/library/ubuntu/manifests/24.04", ""}) ||
		got[1].host != authHost ||
		got[2] != (seen{regHost, "/v2/library/ubuntu/manifests/24.04", "Bearer t1"}) {
		t.Fatalf("upstream requests %+v", got)
	}
	tag, ok := r.stored("v2/library/ubuntu/manifests/24.04")
	if !ok || tag.Kind != store.KindMeta || "sha256:"+tag.SHA256 != digestOf(indexBody) || tag.Meta[mirror.MetaContentType] != typeIndex {
		t.Fatalf("tag entry %+v %v", tag, ok)
	}
	cp, ok := r.stored("v2/library/ubuntu/manifests/" + digestOf(indexBody))
	if !ok || cp.Kind != store.KindArtifact || cp.Unverified || cp.Meta[mirror.MetaContentType] != typeIndex {
		t.Fatalf("digest copy %+v %v", cp, ok)
	}
	// Another tag of the same repo: the cached token on the first request.
	if a := r.get("v2/ubuntu/manifests/22.04"); a.status != 200 {
		t.Fatalf("second tag %d %s", a.status, a.body)
	}
	got = r.reg.requests()
	if len(got) != 4 || got[3] != (seen{regHost, "/v2/library/ubuntu/manifests/22.04", "Bearer t1"}) {
		t.Fatalf("second tag requests %+v", got)
	}
	// The digest route is a hit now; HEAD sends headers only.
	wantManifestHead(t, r.do(http.MethodHead, "v2/ubuntu/manifests/"+digestOf(indexBody)))
	if n := len(r.reg.requests()); n != 4 {
		t.Fatalf("the stored digest copy went upstream: %+v", r.reg.requests())
	}
}

// wantManifestHead checks a HEAD answer of the index manifest.
func wantManifestHead(t *testing.T, h answer) {
	t.Helper()
	if h.status != 200 || len(h.body) != 0 || h.header.Get("Docker-Content-Digest") != digestOf(indexBody) ||
		h.header.Get("Content-Type") != typeIndex || h.header.Get("Content-Length") != strconv.Itoa(len(indexBody)) {
		t.Fatalf("digest HEAD %d %v", h.status, h.header)
	}
}

func TestManifestAcceptNegotiation(t *testing.T) {
	r := newRegRig(t, nil)
	if a := r.get("v2/ubuntu/manifests/24.04"); a.status != 200 {
		t.Fatalf("seed %d %s", a.status, a.body)
	}
	a := r.get("v2/ubuntu/manifests/24.04", typeV2)
	wantError(t, a, 404, "MANIFEST_UNKNOWN", "")
	for _, accept := range [][]string{
		{typeIndex + ";q=0.5, */*;q=0.1"},
		{"*/*"},
		nil,
		{"application/*"},
		{typeV2, typeIndex}, // several Accept lines, as docker sends them
	} {
		a := r.get("v2/ubuntu/manifests/24.04", accept...)
		if a.status != 200 || a.header.Get("Content-Type") != typeIndex || a.header.Get("Docker-Content-Digest") != digestOf(indexBody) {
			t.Fatalf("Accept %q: %d %v", accept, a.status, a.header)
		}
	}
	d := r.get("v2/ubuntu/manifests/"+digestOf(indexBody), typeV2)
	wantError(t, d, 404, "MANIFEST_UNKNOWN", "")
	if d := r.get("v2/ubuntu/manifests/"+digestOf(indexBody), "application/vnd.oci.image.index.v1+json; q=0.5"); d.status != 200 ||
		d.header.Get("Docker-Content-Digest") != digestOf(indexBody) || !bytes.Equal(d.body, indexBody) {
		t.Fatalf("digest route %d %v", d.status, d.header)
	}
}

func TestBlobRedirectAndIntegrity(t *testing.T) {
	r := newRegRig(t, nil)
	dg := digestOf(blobBody)
	a := r.get("v2/ubuntu/blobs/" + dg)
	if a.status != 200 || !bytes.Equal(a.body, blobBody) || a.header.Get("Docker-Content-Digest") != dg {
		t.Fatalf("blob %d %v %q", a.status, a.header, a.body)
	}
	noChallenge(t, a)
	for _, s := range r.reg.requests() {
		if s.host == cdnHost && s.auth != "" {
			t.Fatalf("the CDN got Authorization %q", s.auth)
		}
	}
	if r.reg.count(cdnHost, "") != 1 {
		t.Fatalf("CDN requests %+v", r.reg.requests())
	}
	if e, ok := r.stored(BlobKey("library/ubuntu", dg)); !ok || "sha256:"+e.SHA256 != dg || e.Unverified {
		t.Fatalf("blob entry %+v %v", e, ok)
	}

	// A tampered CDN body is not stored.
	other := []byte("another layer")
	odg := digestOf(other)
	r.reg.set(func(f *fakeRegistry) { f.blobs[odg] = []byte("tampered layer!") })
	a = r.get("v2/ubuntu/blobs/" + odg)
	if !a.aborted && (a.status != 502 || a.mirrorCode() != "mirror.integrity_failed") {
		t.Fatalf("tampered blob %d %s aborted=%v", a.status, a.body, a.aborted)
	}
	if _, ok := r.stored(BlobKey("library/ubuntu", odg)); ok {
		t.Fatal("tampered blob stored")
	}

	// A redirect to a host outside the source's hosts.
	third := []byte("third layer")
	tdg := digestOf(third)
	r.reg.set(func(f *fakeRegistry) { f.blobs[tdg] = third; f.redirect = "evil.example" })
	a = r.get("v2/ubuntu/blobs/" + tdg)
	wantError(t, a, 502, "UNKNOWN", "mirror.host_not_allowed")
	if r.reg.count("evil.example", "") != 0 {
		t.Fatal("the refused host was contacted")
	}
}

func TestBlobHeadStartsDownload(t *testing.T) {
	r := newRegRig(t, nil)
	dg := digestOf(blobBody)
	a := r.do(http.MethodHead, "v2/ubuntu/blobs/"+dg)
	if a.status != 200 || a.header.Get("Content-Length") != strconv.Itoa(len(blobBody)) || len(a.body) != 0 ||
		a.header.Get("Docker-Content-Digest") != dg {
		t.Fatalf("HEAD %d %v", a.status, a.header)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := r.stored(BlobKey("library/ubuntu", dg)); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the HEAD did not leave the blob stored")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestExpiredTokenRetriedOnce(t *testing.T) {
	r := newRegRig(t, nil)
	var t1Uses atomic.Int32
	r.reg.set(func(f *fakeRegistry) {
		f.valid = func(tok string) bool {
			if tok == "t1" {
				return t1Uses.Add(1) == 1
			}
			return strings.HasPrefix(tok, "t")
		}
	})
	if a := r.get("v2/ubuntu/manifests/24.04"); a.status != 200 {
		t.Fatalf("first %d %s", a.status, a.body)
	}
	before := len(r.reg.requests())
	if a := r.get("v2/ubuntu/manifests/22.04"); a.status != 200 {
		t.Fatalf("after expiry %d %s", a.status, a.body)
	}
	got := r.reg.requests()[before:]
	if len(got) != 3 || got[0].auth != "Bearer t1" || got[1].host != authHost || got[2].auth != "Bearer t2" {
		t.Fatalf("expiry requests %+v", got)
	}

	// A registry that rejects every token.
	r2 := newRegRig(t, nil)
	r2.reg.set(func(f *fakeRegistry) { f.valid = func(string) bool { return false } })
	a := r2.get("v2/ubuntu/manifests/24.04")
	wantError(t, a, 401, "UNAUTHORIZED", "")
	if n := r2.reg.count(regHost, "/manifests/"); n != 2 {
		t.Fatalf("%d manifest requests, want 2: %+v", n, r2.reg.requests())
	}
	// The same for a blob.
	b := r2.get("v2/ubuntu/blobs/" + digestOf(blobBody))
	wantError(t, b, 401, "UNAUTHORIZED", "")
}

func TestBasicChallengeIsUnauthorized(t *testing.T) {
	r := newRegRig(t, nil)
	r.reg.set(func(f *fakeRegistry) { f.basic = true })
	wantError(t, r.get("v2/ubuntu/manifests/24.04"), 401, "UNAUTHORIZED", "")
	if n := r.reg.count(authHost, ""); n != 0 {
		t.Fatalf("a token was requested for a Basic challenge")
	}
}

func TestTagStaleCopyNotHidingAuth(t *testing.T) {
	r := newRegRig(t, nil)
	if a := r.get("v2/ubuntu/manifests/24.04"); a.status != 200 {
		t.Fatalf("seed %d", a.status)
	}
	key := "v2/library/ubuntu/manifests/24.04"
	r.age(key, 11*time.Minute)
	// The registry now rejects t1: the refresh must happen, not the stale copy.
	r.reg.set(func(f *fakeRegistry) {
		f.valid = func(tok string) bool { return tok != "t1" && strings.HasPrefix(tok, "t") }
		f.manifests["library/ubuntu/manifests/24.04"] = doc{typeIndex, indexBody, ""}
	})
	before := len(r.reg.requests())
	a := r.get("v2/ubuntu/manifests/24.04")
	if a.status != 200 {
		t.Fatalf("refresh %d %s", a.status, a.body)
	}
	got := r.reg.requests()[before:]
	if len(got) != 3 || got[2].auth != "Bearer t2" {
		t.Fatalf("refresh requests %+v", got)
	}
	if e, _ := r.stored(key); time.Since(e.FetchedAt) > time.Minute {
		t.Fatalf("the stale copy was served, fetched at %v", e.FetchedAt)
	}

	// Offline: the stale copy, no request.
	r.age(key, 11*time.Minute)
	r.online.Store(false)
	before = len(r.reg.requests())
	a = r.get("v2/ubuntu/manifests/24.04")
	if a.status != 200 || !bytes.Equal(a.body, indexBody) || a.header.Get("Docker-Content-Digest") != digestOf(indexBody) {
		t.Fatalf("offline stale %d %v", a.status, a.header)
	}
	if n := len(r.reg.requests()) - before; n != 0 {
		t.Fatalf("%d requests offline", n)
	}

	// A registry or token realm that refuses the pull while a stale copy is
	// held: the refusal, never the stale copy, and the stored copy as it was.
	cases := []struct {
		name          string
		set           func(f *fakeRegistry)
		status        int
		code, mirror  string
		manifestCalls int
	}{
		// Every token rejected: one refresh and retry, then 401.
		{"tokens rejected", func(f *fakeRegistry) { f.valid = func(string) bool { return false } }, 401, "UNAUTHORIZED", "", 2},
		// The registry denies the repository to an accepted token.
		{"registry 403", func(f *fakeRegistry) { f.forbid = true }, 403, "DENIED", "", 1},
		// A Basic challenge: no token can be got.
		{"basic challenge", func(f *fakeRegistry) { f.valid = func(string) bool { return false }; f.basic = true }, 401, "UNAUTHORIZED", "", 1},
		// The challenge names a realm outside the source's hosts.
		{"realm refused", func(f *fakeRegistry) {
			f.valid = func(string) bool { return false }
			f.realm = "https://evil.example/token"
		}, 502, "UNKNOWN", "mirror.host_not_allowed", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRegRig(t, nil)
			if a := r.get("v2/ubuntu/manifests/24.04"); a.status != 200 {
				t.Fatalf("seed %d", a.status)
			}
			key := "v2/library/ubuntu/manifests/24.04"
			r.age(key, 11*time.Minute)
			held, _ := r.stored(key)
			r.reg.set(c.set)
			before := r.reg.count(regHost, "/manifests/")
			wantError(t, r.get("v2/ubuntu/manifests/24.04"), c.status, c.code, c.mirror)
			if n := r.reg.count(regHost, "/manifests/") - before; n != c.manifestCalls {
				t.Fatalf("%d manifest requests, want %d: %+v", n, c.manifestCalls, r.reg.requests())
			}
			if e, ok := r.stored(key); !ok || !e.FetchedAt.Equal(held.FetchedAt) {
				t.Fatalf("stored copy changed: %+v %v, held fetched at %v", e, ok, held.FetchedAt)
			}
			if n := r.reg.count("evil.example", ""); n != 0 {
				t.Fatalf("the refused realm was contacted %d times", n)
			}
		})
	}
}

func TestStaleTagServedWhenUpstreamFails(t *testing.T) {
	r := newRegRig(t, nil)
	if a := r.get("v2/ubuntu/manifests/24.04"); a.status != 200 {
		t.Fatalf("seed %d", a.status)
	}
	key := "v2/library/ubuntu/manifests/24.04"
	r.age(key, 11*time.Minute)
	r.reg.set(func(f *fakeRegistry) { delete(f.manifests, "library/ubuntu/manifests/24.04") })
	before := len(r.reg.requests())
	a := r.get("v2/ubuntu/manifests/24.04")
	if a.status != 200 || !bytes.Equal(a.body, indexBody) {
		t.Fatalf("stale fallback %d %s", a.status, a.body)
	}
	// Exactly one manifest request: the fallback reads the stored copy.
	if n := r.reg.count(regHost, "/manifests/") - countIn(r.reg.requests()[:before], regHost, "/manifests/"); n != 1 {
		t.Fatalf("%d manifest requests for the stale fallback", n)
	}
}

func countIn(s []seen, host, part string) int {
	n := 0
	for _, x := range s {
		if x.host == host && strings.Contains(x.path, part) {
			n++
		}
	}
	return n
}

// TestUnknownRepoIs401: Docker Hub answers a repository that does not exist
// with 401 even to a fresh token. On the digest route (the tag route's case
// is in TestExpiredTokenRetriedOnce) that is 401 UNAUTHORIZED after exactly
// one refresh and retry, and nothing is stored under the tag or the digest.
func TestUnknownRepoIs401(t *testing.T) {
	r := newRegRig(t, nil)
	r.reg.set(func(f *fakeRegistry) { f.valid = func(string) bool { return false } })
	dg := digestOf(indexBody)
	wantError(t, r.get("v2/nosuchorg/nosuchrepo/manifests/"+dg), 401, "UNAUTHORIZED", "")
	if n := r.reg.count(regHost, "/manifests/"); n != 2 {
		t.Fatalf("%d manifest requests, want 2: %+v", n, r.reg.requests())
	}
	if n := r.reg.count(authHost, ""); n != 1 {
		t.Fatalf("%d token requests, want 1", n)
	}
	if _, ok := r.stored(ManifestKey("nosuchorg/nosuchrepo", dg)); ok {
		t.Fatal("an answer to an unknown repository was stored")
	}
}

// TestUnusableStoredDigestManifestRemoved: a stored digest copy that is not
// a manifest type answers 502 once and is removed, so the next request
// fetches it again from the registry.
func TestUnusableStoredDigestManifestRemoved(t *testing.T) {
	r := newRegRig(t, nil)
	dg := digestOf(indexBody)
	key := ManifestKey("library/ubuntu", dg)
	env := mirror.Env{Source: r.src, Cache: r.cache, Origin: store.OriginOnDemand}
	if _, err := env.PutArtifact(key, indexBody, dg[len("sha256:"):], map[string]string{mirror.MetaContentType: "text/html"}); err != nil {
		t.Fatal(err)
	}
	wantError(t, r.get("v2/ubuntu/manifests/"+dg), 502, "UNKNOWN", "mirror.upstream_failed")
	if _, ok := r.stored(key); ok {
		t.Fatal("the unusable copy stayed stored")
	}
	a := r.get("v2/ubuntu/manifests/" + dg)
	if a.status != 200 || a.header.Get("Content-Type") != typeIndex || !bytes.Equal(a.body, indexBody) {
		t.Fatalf("refetch %d %v", a.status, a.header)
	}
	if e, ok := r.stored(key); !ok || e.Meta[mirror.MetaContentType] != typeIndex {
		t.Fatalf("refetched copy %+v %v", e, ok)
	}
}

// peerAnswer is a peer's answer to a digest manifest request.
type peerAnswer struct {
	ctype  string
	body   []byte
	length int64 // Content-Length, -1 = unknown
}

// peerHandler is the adapter on a peer cache whose peer answers every key
// with a.
func peerHandler(t *testing.T, a peerAnswer) (http.Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	get := func(_ context.Context, _ mirror.Source, _ string, _ http.Header) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200, Header: http.Header{"Content-Type": {a.ctype}},
			Body: io.NopCloser(bytes.NewReader(a.body)), ContentLength: a.length,
		}, nil
	}
	env := mirror.Env{Source: hubSource(), Cache: mirror.NewPeerCache(st, get, false), Origin: store.OriginPrefill}
	return New().Handler(env), st
}

// TestPeerDigestManifestBounded: a digest manifest from a peer is verified
// and bounded like one from the registry: over 4 MiB (with or without a
// Content-Length) or of another media type it answers 502 and is not kept;
// a good one is stored and served.
func TestPeerDigestManifestBounded(t *testing.T) {
	big := bytes.Repeat([]byte("a"), 5<<20)
	cases := map[string]peerAnswer{
		"big with length":    {typeIndex, big, int64(len(big))},
		"big without length": {typeIndex, big, -1},
		"wrong type":         {"text/html", indexBody, -1},
	}
	for name, pa := range cases {
		t.Run(name, func(t *testing.T) {
			h, st := peerHandler(t, pa)
			dg := digestOf(pa.body)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/ubuntu/manifests/"+dg, http.NoBody))
			wantError(t, answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}, 502, "UNKNOWN", "mirror.upstream_failed")
			if _, ok := st.Lookup("hub", ManifestKey("library/ubuntu", dg)); ok {
				t.Fatal("an unusable peer manifest was kept")
			}
		})
	}
	h, st := peerHandler(t, peerAnswer{typeIndex, indexBody, -1})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/ubuntu/manifests/"+digestOf(indexBody), http.NoBody))
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), indexBody) || rec.Header().Get("Docker-Content-Digest") != digestOf(indexBody) {
		t.Fatalf("good peer manifest %d %v", rec.Code, rec.Header())
	}
	if e, ok := st.Lookup("hub", ManifestKey("library/ubuntu", digestOf(indexBody))); !ok || e.Unverified {
		t.Fatalf("good peer manifest entry %+v %v", e, ok)
	}
}

func TestManifestMissOffline(t *testing.T) {
	r := newRegRig(t, nil)
	r.online.Store(false)
	a := r.get("v2/ubuntu/manifests/24.04")
	wantError(t, a, 404, "MANIFEST_UNKNOWN", "mirror.miss_offline")
	if a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("no miss-offline header: %v", a.header)
	}
	d := r.get("v2/ubuntu/manifests/" + digestOf(indexBody))
	wantError(t, d, 404, "MANIFEST_UNKNOWN", "mirror.miss_offline")
	b := r.get("v2/ubuntu/blobs/" + digestOf(blobBody))
	wantError(t, b, 404, "BLOB_UNKNOWN", "mirror.miss_offline")
	if b.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("no miss-offline header on the blob: %v", b.header)
	}
	if n := len(r.reg.requests()); n != 0 {
		t.Fatalf("%d requests offline", n)
	}
}

func TestUpstreamNotFoundNotStored(t *testing.T) {
	r := newRegRig(t, nil)
	wantError(t, r.get("v2/ubuntu/manifests/nope"), 404, "MANIFEST_UNKNOWN", "")
	if _, ok := r.stored("v2/library/ubuntu/manifests/nope"); ok {
		t.Fatal("a 404 was stored")
	}
	dg := digestOf([]byte("absent"))
	wantError(t, r.get("v2/ubuntu/manifests/"+dg), 404, "MANIFEST_UNKNOWN", "")
	wantError(t, r.get("v2/ubuntu/blobs/"+dg), 404, "BLOB_UNKNOWN", "")
}

func TestUnsupportedRoutes(t *testing.T) {
	r := newRegRig(t, nil)
	hex64 := strings.Repeat("ab", 32)
	for _, p := range []string{
		"v2/ubuntu/tags/list", "v2/_catalog", "v2/ubuntu/referrers/sha256:" + hex64,
		"v2/ubuntu/blobs/uploads/", "v2/ubuntu/blobs/uploads/some-uuid", "v2/ubuntu/blobs/uploads", "other",
	} {
		wantError(t, r.get(p), 404, "UNSUPPORTED", "")
	}
	a := r.do(http.MethodPut, "v2/ubuntu/manifests/latest")
	wantError(t, a, 405, "UNSUPPORTED", "")
	if a.header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("Allow %q", a.header.Get("Allow"))
	}
	wantError(t, r.get("v2/ubuntu/manifests/Bad%20Tag"), 400, "TAG_INVALID", "")
	wantError(t, r.get("v2/ubuntu/blobs/sha512:"+hex64+hex64), 400, "DIGEST_INVALID", "")
	wantError(t, r.get("v2/ubuntu/manifests/sha256:abc"), 400, "DIGEST_INVALID", "")
	wantError(t, r.get("v2/Ubuntu/manifests/latest"), 400, "NAME_INVALID", "")
	wantError(t, r.get("v2/a%2Fb/manifests/latest"), 400, "NAME_INVALID", "")
	if n := len(r.reg.requests()); n != 0 {
		t.Fatalf("%d upstream requests", n)
	}
}

func TestManifestTooLargeOrWrongType(t *testing.T) {
	big := bytes.Repeat([]byte("a"), 5<<20)
	html := []byte("<html>login</html>")
	r := newRegRig(t, nil)
	r.reg.set(func(f *fakeRegistry) {
		f.manifests["library/ubuntu/manifests/big"] = doc{typeIndex, big, ""}
		f.manifests["library/ubuntu/manifests/html"] = doc{"text/html; charset=utf-8", html, ""}
		f.manifests["library/ubuntu/manifests/liar"] = doc{typeIndex, indexBody, digestOf([]byte("other"))}
		f.manifests["library/ubuntu/manifests/"+digestOf(big)] = doc{typeIndex, big, ""}
		f.manifests["library/ubuntu/manifests/"+digestOf(html)] = doc{"text/html", html, ""}
	})
	for _, tag := range []string{"big", "html"} {
		wantError(t, r.get("v2/ubuntu/manifests/"+tag), 502, "UNKNOWN", "mirror.upstream_failed")
		if _, ok := r.stored("v2/library/ubuntu/manifests/" + tag); ok {
			t.Fatalf("%s stored", tag)
		}
	}
	wantError(t, r.get("v2/ubuntu/manifests/liar"), 502, "UNKNOWN", "mirror.integrity_failed")
	if _, ok := r.stored("v2/library/ubuntu/manifests/liar"); ok {
		t.Fatal("liar stored")
	}
	// Digest-addressed manifests get the same bound.
	for _, b := range [][]byte{big, html} {
		wantError(t, r.get("v2/ubuntu/manifests/"+digestOf(b)), 502, "UNKNOWN", "mirror.upstream_failed")
		if _, ok := r.stored("v2/library/ubuntu/manifests/" + digestOf(b)); ok {
			t.Fatalf("digest manifest %d bytes stored", len(b))
		}
	}
	if _, ok := r.stored("v2/library/ubuntu/manifests/" + digestOf(big)); ok {
		t.Fatal("big digest copy stored")
	}
}

func TestDigestManifestMismatchNotStored(t *testing.T) {
	r := newRegRig(t, nil)
	dg := digestOf([]byte("what was asked"))
	r.reg.set(func(f *fakeRegistry) {
		f.manifests["library/ubuntu/manifests/"+dg] = doc{typeIndex, indexBody, ""}
	})
	wantError(t, r.get("v2/ubuntu/manifests/"+dg), 502, "UNKNOWN", "mirror.integrity_failed")
	if _, ok := r.stored("v2/library/ubuntu/manifests/" + dg); ok {
		t.Fatal("mismatching digest manifest stored")
	}
}

func TestCredentialNeverReachesRegistry(t *testing.T) {
	r := newRegRig(t, func(s *mirror.Source) { s.CredentialEnv = credEnv })
	if a := r.get("v2/ubuntu/manifests/24.04"); a.status != 200 {
		t.Fatalf("tag %d %s", a.status, a.body)
	}
	if a := r.get("v2/ubuntu/manifests/" + digestOf(indexBody)); a.status != 200 {
		t.Fatalf("digest %d", a.status)
	}
	if a := r.get("v2/ubuntu/blobs/" + digestOf(blobBody)); a.status != 200 {
		t.Fatalf("blob %d", a.status)
	}
	if !credentialOnlyAtRealm(t, r.reg.requests()) {
		t.Fatalf("the token realm did not get the credential: %+v", r.reg.requests())
	}
	// The digest route with nothing stored fetches with the token only.
	r2 := newRegRig(t, func(s *mirror.Source) { s.CredentialEnv = credEnv })
	if a := r2.get("v2/ubuntu/manifests/" + digestOf(indexBody)); a.status != 200 {
		t.Fatalf("digest first %d %s", a.status, a.body)
	}
	if !credentialOnlyAtRealm(t, r2.reg.requests()) {
		t.Fatalf("digest first: the token realm did not get the credential: %+v", r2.reg.requests())
	}
}

// credentialOnlyAtRealm fails when a request to another host than the token
// realm carried the credential (Basic or Bearer); it reports whether the
// realm got it as Basic.
func credentialOnlyAtRealm(t *testing.T, reqs []seen) bool {
	t.Helper()
	basic := base64.StdEncoding.EncodeToString([]byte(credVal))
	sawRealm := false
	for _, s := range reqs {
		if s.host == authHost {
			sawRealm = sawRealm || s.auth == "Basic "+basic
			continue
		}
		if strings.Contains(s.auth, credVal) || strings.Contains(s.auth, basic) {
			t.Fatalf("%s got the credential", s.host)
		}
	}
	return sawRealm
}

func TestDescriptorPresets(t *testing.T) {
	d := New().Type()
	if d.Type != "oci" || d.AdapterVersion != 1 || !d.OwnPort || d.Tool != "" || New().BaseURLField() != BaseURLField {
		t.Fatalf("descriptor %+v", d)
	}
	want := map[string][2]string{
		"dockerhub": {"https://registry-1.docker.io", "auth.docker.io"},
		"ghcr":      {"https://ghcr.io", "ghcr.io"},
		"nvcr":      {"https://nvcr.io", "nvcr.io"},
	}
	hosts := map[string][]string{
		"dockerhub": {"production.cloudfront.docker.com", "docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com"},
		"ghcr":      {"pkg-containers.githubusercontent.com"},
		"nvcr":      {"layers.nvcr.io"},
	}
	if len(d.Presets) != 3 {
		t.Fatalf("presets %+v", d.Presets)
	}
	for _, p := range d.Presets {
		w, ok := want[p.Name]
		if !ok || p.Config[BaseURLField] != w[0] || p.Config[AuthHostField] != w[1] || !slices.Equal(p.RedirectHosts, hosts[p.Name]) {
			t.Fatalf("preset %+v", p)
		}
		lib := map[string]string{"dockerhub": "true", "ghcr": "false", "nvcr": "false"}[p.Name]
		if p.Config[LibraryPrefixField] != lib {
			t.Fatalf("preset %s library_prefix %q", p.Name, p.Config[LibraryPrefixField])
		}
	}
	wantFields(t, d.ConfigFields, []sample.MirrorField{
		{Name: BaseURLField, Kind: "url", Required: true},
		{Name: AuthHostField, Kind: "pattern", Pattern: `[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+`},
		{Name: LibraryPrefixField, Kind: "enum", Enum: []string{"true", "false"}, Default: "false"},
	})
	wantFields(t, d.TargetFields, []sample.MirrorField{
		{Name: TargetPlatform, Kind: "pattern", Pattern: "[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?", Default: "linux/amd64"},
	})
	if len(ManifestMediaTypes) != 4 || ManifestMediaTypes[0] != typeIndex || ManifestMediaTypes[3] != typeV2 {
		t.Fatalf("media types %v", ManifestMediaTypes)
	}
}

// wantFields compares descriptor fields with want, field by field.
func wantFields(t *testing.T, got, want []sample.MirrorField) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("fields %+v, want %+v", got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Name != w.Name || g.Kind != w.Kind || g.Required != w.Required || g.Pattern != w.Pattern || g.Default != w.Default || !slices.Equal(g.Enum, w.Enum) {
			t.Fatalf("field %d %+v, want %+v", i, g, w)
		}
	}
}

func TestBadBaseURL(t *testing.T) {
	src := hubSource()
	src.Config = map[string]string{BaseURLField: "http://" + regHost}
	h := New().Handler(mirror.Env{Source: src})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/ubuntu/manifests/latest", http.NoBody))
	a := answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	wantError(t, a, 502, "UNKNOWN", "mirror.host_not_allowed")
}

// TestAuthFailureClassification: the registry's own 401/403 and the auth
// flow's refusals are auth failures; outages, a redirect target's status and
// a manifest redirect to a host outside the source's hosts are not.
func TestAuthFailureClassification(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"unauthorized", errUnauthorized, true},
		{"realm denied", fmt.Errorf("x: %w", errAuthDenied), true},
		{"realm refused", &realmRefusedError{mirror.ErrHostNotAllowed}, true},
		{"registry 401", &mirror.StatusError{Status: 401}, true},
		{"registry 403", &mirror.StatusError{Status: 403}, true},
		{"cdn 403", &mirror.StatusError{Status: 403, OffBase: true}, false},
		{"registry 404", &mirror.StatusError{Status: 404}, false},
		{"registry 503", &mirror.StatusError{Status: 503}, false},
		{"redirect host", mirror.ErrHostNotAllowed, false},
		{"upstream", mirror.ErrUpstream, false},
		{"offline", mirror.ErrOffline, false},
	} {
		if got := authFailure(c.err); got != c.want {
			t.Errorf("%s: authFailure = %v, want %v", c.name, got, c.want)
		}
	}
}

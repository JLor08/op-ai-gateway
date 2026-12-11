// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ulikunitz/xz"
)

const (
	// testBase has no trailing slash: the adapter adds it.
	testBase   = "https://archive.example.org/ubuntu"
	upPrefix   = "archive.example.org/ubuntu/"
	helloPath  = "pool/main/h/hello/hello_2.10-3_amd64.deb"
	inRelease  = "dists/noble/InRelease"
	releaseKey = "dists/noble/Release"
	gpgKey     = "dists/noble/Release.gpg"
	xzPath     = "dists/noble/main/binary-amd64/Packages.xz"
	gzPath     = "dists/noble/main/binary-amd64/Packages.gz"
	binDir     = "main/binary-amd64"
)

var helloDeb = []byte("hello-deb-v1")

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeUpstream answers the fetcher in memory: pages by path below the base
// URL, every request logged in order.
type fakeUpstream struct {
	mu    sync.Mutex
	pages map[string][]byte
	log   []string
}

func (u *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	k := strings.TrimPrefix(r.URL.Host+r.URL.Path, upPrefix)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.log = append(u.log, k)
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	if b, ok := u.pages[k]; ok {
		resp.StatusCode, resp.Body, resp.ContentLength = http.StatusOK, io.NopCloser(bytes.NewReader(b)), int64(len(b))
	}
	return resp, nil
}

func (u *fakeUpstream) set(k string, b []byte) {
	u.mu.Lock()
	u.pages[k] = b
	u.mu.Unlock()
}

func (u *fakeUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.log)
}

func (u *fakeUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.log)
}

// fixture is a small archive: one Packages file (plain, .gz, .xz) listing
// hello, a Translation file, and the release listing them.
type fixture struct {
	packages, gz, xz, trans []byte
	release, inRelease, gpg []byte
}

const packagesText = `Package: hello
Version: 2.10-3
Architecture: amd64
Filename: pool/main/h/hello/hello_2.10-3_amd64.deb
Size: 12
SHA256: %s
Description: example
 a continuation line

Package: nohash
Filename: pool/main/n/nohash/nohash_1_amd64.deb
Size: 3
`

func buildFixture(t *testing.T, byHash bool) fixture {
	t.Helper()
	fx := fixture{packages: fmt.Appendf(nil, packagesText, sha(helloDeb)), gpg: []byte("fake signature")}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(fx.packages)
	_ = zw.Close()
	fx.gz = gz.Bytes()
	fx.xz = xzBytes(t, fx.packages)
	fx.trans = gzipBytes([]byte("Package: hello\nDescription-en: example\n"))
	fx.release = releaseText(byHash, map[string][]byte{
		binDir + "/Packages.xz":       fx.xz,
		binDir + "/Packages.gz":       fx.gz,
		"main/i18n/Translation-en.gz": fx.trans,
	})
	fx.inRelease = clearsign(fx.release)
	return fx
}

func xzBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

// releaseText is a Release listing files (path → content) in its SHA256
// section, in path order, plus a malformed two-field line.
func releaseText(byHash bool, files map[string][]byte) []byte {
	var b strings.Builder
	b.WriteString("Origin: Ubuntu\nSuite: noble\nCodename: noble\n")
	if byHash {
		b.WriteString("Acquire-By-Hash: yes\n")
	}
	b.WriteString("Components: main\nArchitectures: amd64\nMD5Sum:\n 0123 12 main/binary-amd64/Packages\nSHA256:\n")
	for _, p := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&b, " %s %d %s\n", sha(files[p]), len(files[p]), p)
	}
	b.WriteString(" abcdef 12\n")
	return []byte(b.String())
}

// clearsign wraps text as a cleartext-signed message (with a fake
// signature), dash-escaping lines that start with "-".
func clearsign(text []byte) []byte {
	var b bytes.Buffer
	b.WriteString("-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n")
	for line := range strings.SplitSeq(strings.TrimSuffix(string(text), "\n"), "\n") {
		if strings.HasPrefix(line, "-") {
			b.WriteString("- ")
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("-----BEGIN PGP SIGNATURE-----\n\niQIzBAEBCgAdFiEEfake\n=abcd\n-----END PGP SIGNATURE-----\n")
	return b.Bytes()
}

type aptEnv struct {
	t      *testing.T
	up     *fakeUpstream
	online atomic.Bool
	// shift moves the store's clock, which stamps FetchedAt: a negative
	// shift stores an entry already aged by that much (the cache judges
	// freshness by the real clock).
	shift atomic.Int64
	// frozen, when not 0, stops the store's clock at that Unix nano time,
	// so entries stored meanwhile carry equal FetchedAt stamps.
	frozen atomic.Int64
	dir    string
	st     *store.Store
	cache  *mirror.Cache
	a      adapter
	h      http.Handler
	src    mirror.Source
	fx     fixture
}

func testSource() mirror.Source {
	return mirror.Source{
		Name: "ubuntu", Type: "apt", BaseURLField: BaseURLField,
		Config: map[string]string{BaseURLField: testBase, SuiteSuffixesField: ",-updates", ComponentsField: "main"},
	}
}

// newAptEnv serves the fixture (with or without Acquire-By-Hash) from the
// fake upstream through a fresh store and adapter.
func newAptEnv(t *testing.T, byHash bool) *aptEnv {
	t.Helper()
	e := &aptEnv{t: t, up: &fakeUpstream{pages: map[string][]byte{}}, dir: t.TempDir(), src: testSource()}
	e.online.Store(true)
	e.fx = buildFixture(t, byHash)
	e.publish(e.fx)
	e.open()
	t.Cleanup(func() { _ = e.st.Close() })
	return e
}

// publish puts fx on the upstream: the release files, every listed file
// under its path and its by-hash URL, and the hello package.
func (e *aptEnv) publish(fx fixture) {
	e.up.set(inRelease, fx.inRelease)
	e.up.set(releaseKey, fx.release)
	e.up.set(gpgKey, fx.gpg)
	for name, b := range map[string][]byte{binDir + "/Packages.xz": fx.xz, binDir + "/Packages.gz": fx.gz, "main/i18n/Translation-en.gz": fx.trans} {
		dir := name[:strings.LastIndex(name, "/")]
		e.up.set("dists/noble/"+name, b)
		e.up.set(ByHashKey("noble", dir, sha(b)), b)
	}
	e.up.set(helloPath, helloDeb)
}

// open opens the store on the env's directory and a new adapter over it.
func (e *aptEnv) open() {
	e.t.Helper()
	now := func() time.Time {
		if f := e.frozen.Load(); f != 0 {
			return time.Unix(0, f)
		}
		return time.Now().Add(time.Duration(e.shift.Load()))
	}
	st, err := store.Open(e.dir, store.Options{Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		e.t.Fatal(err)
	}
	e.st = st
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: e.online.Load, Transport: e.up,
		Getenv: func(string) string { return "" }, Logger: slog.New(slog.DiscardHandler),
	})
	e.cache = mirror.NewCache(st, f)
	e.a = New().(adapter)
	e.h = e.a.Handler(e.env())
}

func (e *aptEnv) env() mirror.Env {
	return mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginOnDemand}
}

// reopen closes the store and opens it again with a new adapter (empty
// caches), as after an agent restart.
func (e *aptEnv) reopen() {
	e.t.Helper()
	if err := e.st.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.open()
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool // the handler aborted the connection (a failed stream)
}

func (e *aptEnv) get(target string) answer {
	e.t.Helper()
	return e.do(http.MethodGet, target)
}

func (e *aptEnv) do(method, target string) answer {
	e.t.Helper()
	req := httptest.NewRequest(method, "/"+target, http.NoBody)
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
		e.h.ServeHTTP(rec, req)
	}()
	return answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes(), aborted: aborted}
}

// age re-stores the meta entry key as if fetched d ago.
func (e *aptEnv) age(key string, d time.Duration) {
	e.t.Helper()
	ent, ok := e.st.Lookup(e.src.Name, key)
	if !ok {
		e.t.Fatalf("age: %s not stored", key)
	}
	b, err := e.st.OpenBlob(ent)
	if err != nil {
		e.t.Fatal(err)
	}
	body, err := io.ReadAll(b)
	_ = b.Close()
	if err != nil {
		e.t.Fatal(err)
	}
	e.shift.Store(int64(-d))
	defer e.shift.Store(0)
	w, err := e.st.Begin(e.src.Name, key, store.KindMeta)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		e.t.Fatal(err)
	}
	if _, err := w.Commit(ent.Meta, ent.Origin, ""); err != nil {
		e.t.Fatal(err)
	}
}

func (e *aptEnv) stored(key string) bool {
	_, ok := e.st.Lookup(e.src.Name, key)
	return ok
}

func (e *aptEnv) keys() []string {
	var out []string
	for _, ent := range e.st.Find(e.src.Name, "", "", 4096) {
		out = append(out, ent.Key)
	}
	return out
}

func errCode(t *testing.T, a answer) string {
	t.Helper()
	var v struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(a.body, &v); err != nil {
		t.Fatalf("error body %q: %v", a.body, err)
	}
	return v.Code
}

func wantStatus(t *testing.T, a answer, status int) {
	t.Helper()
	if a.status != status || a.aborted {
		t.Fatalf("status %d (aborted %v), want %d; body %q", a.status, a.aborted, status, a.body)
	}
}

// wantPlain404 checks a native 404 without the miss-offline header.
func wantPlain404(t *testing.T, a answer) {
	t.Helper()
	wantStatus(t, a, http.StatusNotFound)
	if v := a.header.Get(mirror.HeaderMirror); v != "" {
		t.Fatalf("%s = %q on a plain 404", mirror.HeaderMirror, v)
	}
}

func byHashXZ(fx fixture) string { return ByHashKey("noble", binDir, sha(fx.xz)) }

func TestAptReleaseByteExactAndTTL(t *testing.T) {
	e := newAptEnv(t, true)
	a := e.get(inRelease)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.fx.inRelease) {
		t.Fatalf("InRelease not byte-identical:\n%q\nwant\n%q", a.body, e.fx.inRelease)
	}
	if n := e.up.count(); n != 1 {
		t.Fatalf("upstream requests %d, want 1", n)
	}
	if a := e.get(inRelease); a.status != http.StatusOK || e.up.count() != 1 {
		t.Fatalf("second GET within 5 min: status %d, requests %d, want 200 and 1", a.status, e.up.count())
	}
	e.age(inRelease, 6*time.Minute)
	if a := e.get(inRelease); a.status != http.StatusOK || e.up.count() != 2 {
		t.Fatalf("GET after 5 min: status %d, requests %d, want 200 and 2", a.status, e.up.count())
	}
	e.age(inRelease, 11*time.Minute)
	e.online.Store(false)
	a = e.get(inRelease)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.fx.inRelease) || e.up.count() != 2 {
		t.Fatalf("offline: body identical %v, requests %d, want the stored copy and 2", bytes.Equal(a.body, e.fx.inRelease), e.up.count())
	}
	if h := e.do(http.MethodHead, inRelease); h.status != http.StatusOK || len(h.body) != 0 || h.header.Get("Content-Length") != fmt.Sprint(len(e.fx.inRelease)) {
		t.Fatalf("HEAD: status %d, body %d bytes, Content-Length %q", h.status, len(h.body), h.header.Get("Content-Length"))
	}
}

func TestAptReleaseMissOffline(t *testing.T) {
	e := newAptEnv(t, true)
	e.online.Store(false)
	a := e.get(inRelease)
	wantStatus(t, a, http.StatusNotFound)
	if a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("offline miss without %s: %v", mirror.HeaderMirror, a.header)
	}
	e.online.Store(true)
	wantPlain404(t, e.get("dists/jammy/InRelease")) // upstream 404: native, never stored
	if e.stored("dists/jammy/InRelease") {
		t.Fatal("an upstream 404 was stored")
	}
}

func TestAptReleasePairRefresh(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(releaseKey), http.StatusOK)
	if got := e.up.seen(); !slices.Equal(got, []string{releaseKey, gpgKey}) {
		t.Fatalf("first GET of Release: upstream saw %v", got)
	}
	e.age(releaseKey, 6*time.Minute)
	e.age(gpgKey, 6*time.Minute)
	a := e.get(gpgKey)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.fx.gpg) {
		t.Fatalf("Release.gpg body %q", a.body)
	}
	if got := e.up.seen()[2:]; !slices.Equal(got, []string{releaseKey, gpgKey}) {
		t.Fatalf("stale pair: upstream saw %v, want Release then Release.gpg", got)
	}
	// Both fresh: nothing is fetched.
	wantStatus(t, e.get(gpgKey), http.StatusOK)
	wantStatus(t, e.get(releaseKey), http.StatusOK)
	if n := e.up.count(); n != 4 {
		t.Fatalf("fresh pair fetched again: %d requests", n)
	}
	// Only Release renewed (a 5-minute boundary between the two): the
	// signature, now older than Release, is fetched with it.
	e.age(releaseKey, 6*time.Minute)
	wantStatus(t, e.get(releaseKey), http.StatusOK)
	if got := e.up.seen()[4:]; !slices.Equal(got, []string{releaseKey, gpgKey}) {
		t.Fatalf("renewed Release: upstream saw %v, want Release then Release.gpg", got)
	}
}

// TestAptReleasePairTieIsAPair: a Release and a signature stored with
// equal FetchedAt stamps (a coarse clock) are a matching pair: the
// signature is not fetched again while both are fresh.
func TestAptReleasePairTieIsAPair(t *testing.T) {
	e := newAptEnv(t, true)
	e.frozen.Store(time.Now().Add(-time.Minute).UnixNano())
	wantStatus(t, e.get(releaseKey), http.StatusOK)
	e.frozen.Store(0)
	r, _ := e.st.Lookup(e.src.Name, releaseKey)
	g, _ := e.st.Lookup(e.src.Name, gpgKey)
	if !r.FetchedAt.Equal(g.FetchedAt) {
		t.Fatalf("stamps differ: %v %v", r.FetchedAt, g.FetchedAt)
	}
	wantStatus(t, e.get(gpgKey), http.StatusOK)
	wantStatus(t, e.get(releaseKey), http.StatusOK)
	if n := e.up.count(); n != 2 {
		t.Fatalf("a tied pair was fetched again: upstream saw %v", e.up.seen())
	}
}

func TestAptIndexServedFromByHashKey(t *testing.T) {
	e := newAptEnv(t, true)
	a := e.get(xzPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.fx.xz) {
		t.Fatal("index body differs")
	}
	key := byHashXZ(e.fx)
	if got := e.up.seen(); !slices.Equal(got, []string{inRelease, key}) {
		t.Fatalf("upstream saw %v, want the InRelease and %s", got, key)
	}
	if got := a.header.Get(mirror.HeaderKey); got != key {
		t.Fatalf("%s = %q, want %q", mirror.HeaderKey, got, key)
	}
	if !e.stored(key) || e.stored(xzPath) {
		t.Fatalf("store keys %v: want the by-hash key and not the path", e.keys())
	}
	a = e.get(key)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.fx.xz) || e.up.count() != 2 {
		t.Fatalf("by-hash GET: body equal %v, requests %d, want a hit", bytes.Equal(a.body, e.fx.xz), e.up.count())
	}
}

func TestAptIndexWithoutAcquireByHash(t *testing.T) {
	e := newAptEnv(t, false)
	wantStatus(t, e.get(xzPath), http.StatusOK)
	if got := e.up.seen(); !slices.Equal(got, []string{inRelease, xzPath}) {
		t.Fatalf("upstream saw %v, want the InRelease and the path URL", got)
	}
	if !e.stored(byHashXZ(e.fx)) || e.stored(xzPath) {
		t.Fatalf("store keys %v: want the by-hash key only", e.keys())
	}
}

func TestAptIndexFromReleaseWithoutInRelease(t *testing.T) {
	e := newAptEnv(t, true)
	e.up.mu.Lock()
	delete(e.up.pages, inRelease)
	e.up.mu.Unlock()
	wantStatus(t, e.get(xzPath), http.StatusOK)
	if got := e.up.seen(); !slices.Equal(got, []string{inRelease, releaseKey, byHashXZ(e.fx)}) {
		t.Fatalf("upstream saw %v", got)
	}
	// The held Release now answers without asking for InRelease again.
	wantStatus(t, e.get(gzPath), http.StatusOK)
	if got := e.up.seen()[3:]; !slices.Equal(got, []string{ByHashKey("noble", binDir, sha(e.fx.gz))}) {
		t.Fatalf("second index: upstream saw %v", got)
	}
}

func TestAptIndexNotListedIs404WithoutUpstream(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(inRelease), http.StatusOK)
	before := e.keys()
	for _, p := range []string{
		"dists/noble/main/binary-i386/Packages.xz",
		"dists/noble/Contents-amd64.gz",
		"dists/noble/main/binary-amd64/Packages.zst",
		"dists/noble/main/binary-amd64/Packages", // in MD5Sum only
		"dists/noble/by-hash/MD5Sum/0123",
		"dists/noble/main/binary-amd64/by-hash/SHA256/" + strings.ToUpper(sha(e.fx.xz)),
	} {
		wantPlain404(t, e.get(p))
	}
	if n := e.up.count(); n != 1 {
		t.Fatalf("upstream requests %d after the release, want 0 (%v)", n-1, e.up.seen())
	}
	if after := e.keys(); !slices.Equal(after, before) {
		t.Fatalf("store changed: %v → %v", before, after)
	}
}

func TestAptByHashUnlistedIs404WithoutUpstream(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(inRelease), http.StatusOK)
	unlisted := strings.Repeat("ab", 32)
	e.up.set(ByHashKey("noble", binDir, unlisted), []byte("whatever"))
	wantPlain404(t, e.get(ByHashKey("noble", binDir, unlisted)))
	// Listed, but in another directory.
	wantPlain404(t, e.get(ByHashKey("noble", "main/binary-i386", sha(e.fx.xz))))
	if n := e.up.count(); n != 1 {
		t.Fatalf("upstream requests %d after the release, want 0 (%v)", n-1, e.up.seen())
	}
	// A listed hash is fetched under its by-hash URL.
	wantStatus(t, e.get(ByHashKey("noble", "main/i18n", sha(e.fx.trans))), http.StatusOK)
}

func TestAptIndexHashMismatch(t *testing.T) {
	e := newAptEnv(t, true)
	key := byHashXZ(e.fx)
	e.up.set(key, append(slices.Clone(e.fx.xz), 'x'))
	a := e.get(xzPath)
	if !a.aborted && (a.status != http.StatusBadGateway || errCode(t, a) != "mirror.integrity_failed") {
		t.Fatalf("tampered index: status %d, aborted %v, body %q", a.status, a.aborted, a.body)
	}
	if e.stored(key) || e.stored(xzPath) {
		t.Fatalf("tampered index stored: %v", e.keys())
	}
}

func TestAptPoolVerifiedAgainstPackages(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(xzPath), http.StatusOK)
	if n := e.a.st.pools.parsed.Load(); n != 1 {
		t.Fatalf("Packages files parsed after the index %d, want 1 (the hook)", n)
	}
	e.up.set(helloPath, []byte("hello-deb-v2"))
	a := e.get(helloPath)
	if !a.aborted && (a.status != http.StatusBadGateway || errCode(t, a) != "mirror.integrity_failed") {
		t.Fatalf("tampered pool file: status %d, aborted %v, body %q", a.status, a.aborted, a.body)
	}
	if e.stored(helloPath) {
		t.Fatal("tampered pool file stored")
	}
	e.up.set(helloPath, helloDeb)
	a = e.get(helloPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, helloDeb) || !e.stored(helloPath) {
		t.Fatalf("pool file: body %q, stored %v", a.body, e.stored(helloPath))
	}
	if n := e.a.st.pools.parsed.Load(); n != 1 {
		t.Fatalf("Packages files parsed %d, want 1 (cached)", n)
	}
}

func TestAptPoolFromGzIndex(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(gzPath), http.StatusOK)
	a := e.get(helloPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, helloDeb) {
		t.Fatalf("pool body %q", a.body)
	}
}

func TestAptPoolNotListed(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(inRelease), http.StatusOK)
	n := e.up.count()
	a := e.get("pool/main/x/x_1_amd64.deb")
	wantStatus(t, a, http.StatusNotFound)
	if a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("no Packages held: want %s: %s, got %v", mirror.HeaderMirror, mirror.MissOffline, a.header)
	}
	wantStatus(t, e.get(xzPath), http.StatusOK)
	n2 := e.up.count()
	wantPlain404(t, e.get("pool/main/x/x_1_amd64.deb"))
	wantPlain404(t, e.get("pool/main/n/nohash/nohash_1_amd64.deb")) // stanza without SHA256
	if e.up.count() != n2 || n2 != n+1 {
		t.Fatalf("upstream requests: %v", e.up.seen())
	}
}

func TestAptSourcePackagesNotServed(t *testing.T) {
	e := newAptEnv(t, true)
	for _, p := range []string{"pool/main/h/hello/hello_2.10-3.dsc", "pool/main/h/hello/hello_2.10.orig.tar.gz", "ls-lR.gz", "dists/noble"} {
		wantPlain404(t, e.get(p))
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("upstream requests %d, want 0", n)
	}
}

func TestAptOfflineAfterRestart(t *testing.T) {
	e := newAptEnv(t, true)
	// Everything is stored 30 days ago (the cache judges age by the real
	// clock), then the agent restarts offline.
	e.shift.Store(int64(-30 * 24 * time.Hour))
	wantStatus(t, e.get(inRelease), http.StatusOK)
	wantStatus(t, e.get(xzPath), http.StatusOK)
	wantStatus(t, e.get(helloPath), http.StatusOK)
	e.shift.Store(0)
	e.reopen()
	e.online.Store(false)
	n := e.up.count()
	a := e.get(inRelease)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.fx.inRelease) {
		t.Fatal("InRelease not byte-identical after restart")
	}
	if a := e.get(xzPath); a.status != http.StatusOK || !bytes.Equal(a.body, e.fx.xz) {
		t.Fatalf("index after restart: status %d", a.status)
	}
	if a := e.get(helloPath); a.status != http.StatusOK || !bytes.Equal(a.body, helloDeb) {
		t.Fatalf("pool file after restart: status %d", a.status)
	}
	if e.up.count() != n {
		t.Fatalf("upstream requests offline: %v", e.up.seen()[n:])
	}
}

func TestAptBadPaths(t *testing.T) {
	e := newAptEnv(t, true)
	for _, p := range []string{
		"dists/../x",
		"dists/noble/InRelease?x=1",
		"dists/noble/InRelease?",
		"dists/" + strings.Repeat("a", 1019),
		"dists/noble//InRelease",
		"dists/noble/./InRelease",
		"pool/main/h/he%3Allo.deb",
		"",
	} {
		req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
		req.URL.Path = "/" + p
		if before, after, ok := strings.Cut(p, "?"); ok {
			req.URL.Path, req.URL.RawQuery, req.URL.ForceQuery = "/"+before, after, after == ""
		} else if strings.Contains(p, "%") {
			req.URL.Path = "/pool/main/h/he:llo.deb"
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		a := answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
		if a.status != http.StatusBadRequest || errCode(t, a) != "mirror.bad_request" {
			t.Errorf("%q: status %d body %q, want 400 mirror.bad_request", p, a.status, a.body)
		}
	}
	if len("dists/"+strings.Repeat("a", 1019)) != 1025 {
		t.Fatal("long path is not 1025 bytes")
	}
	if a := e.do(http.MethodPost, inRelease); a.status != http.StatusMethodNotAllowed || a.header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST: status %d, Allow %q", a.status, a.header.Get("Allow"))
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("upstream requests %d, want 0", n)
	}
}

func TestAptBadBaseURL(t *testing.T) {
	src := testSource()
	src.Config[BaseURLField] = "http://archive.example.org/ubuntu/"
	h := New().Handler(mirror.Env{Source: src})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+inRelease, http.NoBody))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", rec.Code)
	}
}

func TestAptDescriptor(t *testing.T) {
	d := New().Type()
	if d.Type != "apt" || d.AdapterVersion != 1 || d.Tool != "apt-get" || d.Primary || d.OwnPort || d.Unverified {
		t.Fatalf("descriptor %+v", d)
	}
	if New().BaseURLField() != BaseURLField {
		t.Fatal("BaseURLField")
	}
	want := map[string][3]string{
		"ubuntu":          {"https://archive.ubuntu.com/ubuntu/", ",-updates,-backports", "main,restricted,universe,multiverse"},
		"ubuntu-security": {"https://security.ubuntu.com/ubuntu/", "-security", "main,restricted,universe,multiverse"},
		"debian":          {"https://deb.debian.org/debian/", ",-updates", "main,contrib,non-free,non-free-firmware"},
		"debian-security": {"https://security.debian.org/debian-security/", "-security", "main,contrib,non-free,non-free-firmware"},
	}
	if len(d.Presets) != len(want) {
		t.Fatalf("%d presets", len(d.Presets))
	}
	for _, p := range d.Presets {
		w, ok := want[p.Name]
		if !ok || p.Config[BaseURLField] != w[0] || p.Config[SuiteSuffixesField] != w[1] || p.Config[ComponentsField] != w[2] {
			t.Errorf("preset %s: %v", p.Name, p.Config)
		}
		if p.RedirectHosts == nil || len(p.RedirectHosts) != 0 {
			t.Errorf("preset %s: redirect hosts %#v, want empty", p.Name, p.RedirectHosts)
		}
	}
	if got := d.ConfigFields[1].Pattern; got != "(-[a-z][a-z0-9-]{0,30})?(,(-[a-z][a-z0-9-]{0,30})?){0,15}" {
		t.Errorf("suite_suffixes pattern %q", got)
	}
	if arch := d.TargetFields[1]; arch.Name != TargetArch || arch.Default != "amd64" || len(arch.Enum) != 7 {
		t.Errorf("arch field %+v", arch)
	}
	if got := Suites("noble", ",-updates,-backports"); !slices.Equal(got, []string{"noble", "noble-updates", "noble-backports"}) {
		t.Errorf("Suites = %v", got)
	}
	if got := Suites("bookworm", ""); !slices.Equal(got, []string{"bookworm"}) {
		t.Errorf("Suites = %v", got)
	}
	for _, s := range []string{"nvidia-driver-550=550.127.05-0ubuntu1", "libc6", "g++-13", "libstdc++6=14.2.0-4ubuntu2~24.04"} {
		if !ValidPackageSpec(s) {
			t.Errorf("ValidPackageSpec(%q) = false", s)
		}
	}
	for _, s := range []string{"-o", "a", "x;y", "foo=bar", "Libc6", strings.Repeat("a", 201)} {
		if ValidPackageSpec(s) {
			t.Errorf("ValidPackageSpec(%q) = true", s)
		}
	}
	if got := ByHashKey("noble", "", "ab"); got != "dists/noble/by-hash/SHA256/ab" {
		t.Errorf("ByHashKey = %q", got)
	}
}

// TestAptIndexUsesFresherRelease: with both an InRelease and a Release
// stored, indexes are checked against the one fetched last.
func TestAptIndexUsesFresherRelease(t *testing.T) {
	e := newAptEnv(t, true)
	wantStatus(t, e.get(inRelease), http.StatusOK)
	e.age(inRelease, time.Hour)
	de := gzipBytes([]byte("Package: hello\nDescription-de: Beispiel\n"))
	newer := releaseText(true, map[string][]byte{
		binDir + "/Packages.xz":       e.fx.xz,
		"main/i18n/Translation-de.gz": de,
	})
	e.up.set(releaseKey, newer)
	e.up.set(ByHashKey("noble", "main/i18n", sha(de)), de)
	wantStatus(t, e.get(releaseKey), http.StatusOK)
	a := e.get("dists/noble/main/i18n/Translation-de.gz")
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, de) {
		t.Fatal("Translation-de body differs")
	}
	// Listed only in the older InRelease: not listed any more.
	wantPlain404(t, e.get("dists/noble/main/i18n/Translation-en.gz"))
}

// peerAnswers is a mirror.PeerFunc serving pages by key (else a 404 with
// miss-offline, as a holder without the key answers), logging the keys.
type peerAnswers struct {
	mu    sync.Mutex
	pages map[string][]byte
	got   []string
}

func (p *peerAnswers) get(_ context.Context, _ mirror.Source, key string, _ http.Header) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, key)
	resp := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody}
	if b, ok := p.pages[key]; ok {
		resp.StatusCode, resp.Body, resp.ContentLength = http.StatusOK, io.NopCloser(bytes.NewReader(b)), int64(len(b))
		return resp, nil
	}
	resp.Header.Set(mirror.HeaderMirror, mirror.MissOffline)
	return resp, nil
}

func (p *peerAnswers) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// TestAptRefetchPoolLookupReadsLocalStore: on a fill's refetch handler (a
// peer cache whose Held is always false) the pool lookup still finds the
// Packages listing the store holds, and takes the package file from the
// holder, verified.
func TestAptRefetchPoolLookupReadsLocalStore(t *testing.T) {
	e := newAptEnv(t, true)
	peer := &peerAnswers{pages: map[string][]byte{inRelease: e.fx.inRelease, helloPath: []byte("hello-deb-v2")}}
	refetch := mirror.Env{Source: e.src, Cache: mirror.NewPeerCache(e.st, peer.get, true), Origin: store.OriginPrefill}
	h := e.a.Handler(refetch)
	serve := func(handler http.Handler) answer {
		rec := httptest.NewRecorder()
		aborted := false
		func() {
			defer func() {
				if p := recover(); p != nil {
					aborted = p == http.ErrAbortHandler
				}
			}()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+helloPath, http.NoBody))
		}()
		return answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes(), aborted: aborted}
	}
	// Nothing stored yet: no Packages file at all.
	if a := serve(h); a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("no Packages stored: status %d, header %v", a.status, a.header)
	}
	wantStatus(t, e.get(xzPath), http.StatusOK) // the release and the index are stored now
	if a := serve(h); !a.aborted && a.status != http.StatusBadGateway {
		t.Fatalf("tampered holder copy: status %d", a.status)
	}
	if e.stored(helloPath) {
		t.Fatal("tampered holder copy stored")
	}
	peer.mu.Lock()
	peer.pages[helloPath] = helloDeb
	peer.mu.Unlock()
	a := serve(h)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, helloDeb) || !e.stored(helloPath) {
		t.Fatalf("pool file from the holder: body %q, stored %v", a.body, e.stored(helloPath))
	}
	if got := peer.requests(); !slices.Equal(got, []string{helloPath, helloPath}) {
		t.Fatalf("holder requests %v, want the package file only (the release was parsed already)", got)
	}
	// A new adapter has nothing parsed: the release is re-taken from the
	// holder (a refetch), the Packages file read from the store.
	h2 := New().Handler(refetch)
	if _, _, err := e.st.Remove(e.src.Name, helloPath); err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	peer.got = nil
	peer.mu.Unlock()
	wantStatus(t, serve(h2), http.StatusOK)
	if got := peer.requests(); !slices.Equal(got, []string{inRelease, helloPath}) {
		t.Fatalf("holder requests with empty caches %v", got)
	}
}

func TestReleaseListsKeepNoStaleList(t *testing.T) {
	e := newAptEnv(t, true)
	l := newReleaseLists(time.Now)
	calls := 0
	l.find = func(env mirror.Env) []string {
		calls++
		// A release of a new suite is stored while the store is searched.
		l.noteStored(env.Source.Name, "dists/jammy/InRelease")
		return []string{"noble"}
	}
	if got := l.get(e.env()); !slices.Equal(got, []string{"noble"}) {
		t.Fatalf("first get %v", got)
	}
	l.find = func(mirror.Env) []string { calls++; return []string{"jammy", "noble"} }
	if got := l.get(e.env()); !slices.Equal(got, []string{"jammy", "noble"}) {
		t.Fatalf("second get %v: the stale list was kept", got)
	}
	l.noteStored(e.src.Name, "dists/noble/Release") // listed: the list stays
	l.get(e.env())
	if calls != 2 {
		t.Fatalf("store searched %d times, want 2", calls)
	}
	l.noteStored(e.src.Name, "dists/focal/InRelease")
	if got := l.get(e.env()); calls != 3 || !slices.Equal(got, []string{"jammy", "noble"}) {
		t.Fatalf("after a new suite: %d searches, %v", calls, got)
	}
}

func TestReleaseCacheBound(t *testing.T) {
	st := newState(maxCachedPackages)
	for i := range maxCachedReleases + 1 {
		st.releases.put("ubuntu", fmt.Sprintf("dists/s%03d/InRelease", i), "sha", &release{})
	}
	if _, ok := st.releases.get("ubuntu", "dists/s000/InRelease", "sha"); ok {
		t.Error("the least recently used release was kept past the bound")
	}
	for _, i := range []int{1, maxCachedReleases} {
		if _, ok := st.releases.get("ubuntu", fmt.Sprintf("dists/s%03d/InRelease", i), "sha"); !ok {
			t.Errorf("release %d evicted", i)
		}
	}
	if _, ok := st.releases.get("ubuntu", "dists/s001/InRelease", "other"); ok {
		t.Error("a release returned for another SHA-256")
	}
}

func TestFindSuitesBound(t *testing.T) {
	e := newAptEnv(t, true)
	for i := range maxFoundReleases + 44 {
		w, err := e.st.Begin(e.src.Name, fmt.Sprintf("dists/s%03d/InRelease", i), store.KindMeta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Commit(nil, store.OriginOnDemand, ""); err != nil {
			t.Fatal(err)
		}
	}
	got := findSuites(e.env())
	if len(got) != maxFoundReleases || got[0] != "s000" || got[len(got)-1] != fmt.Sprintf("s%03d", maxFoundReleases-1) {
		t.Fatalf("%d suites (%s..%s), want the first %d", len(got), got[0], got[len(got)-1], maxFoundReleases)
	}
}

// TestRunValueValidators: the exported validators apply the descriptor's
// rules whole, and every preset passes them.
func TestRunValueValidators(t *testing.T) {
	for _, p := range New().Type().Presets {
		if !ValidSuiteSuffixes(p.Config[SuiteSuffixesField]) || !ValidComponents(p.Config[ComponentsField]) {
			t.Errorf("preset %s refused", p.Name)
		}
	}
	for v, want := range map[string]bool{"": true, "-security": true, ",-updates,-proposed-updates": true, ",updates": false, "-x\n": false, "-security ": false} {
		if ValidSuiteSuffixes(v) != want {
			t.Errorf("ValidSuiteSuffixes(%q) != %v", v, want)
		}
	}
	for v, want := range map[string]bool{"main": true, "main,non-free/debian-installer": true, "": false, "main universe": false, "main,": false} {
		if ValidComponents(v) != want {
			t.Errorf("ValidComponents(%q) != %v", v, want)
		}
	}
	for v, want := range map[string]bool{"noble": true, "bookworm-backports": true, "n": false, "Noble": false, `noble"`: false, "noble\nx": false} {
		if ValidCodename(v) != want {
			t.Errorf("ValidCodename(%q) != %v", v, want)
		}
	}
	for v, want := range map[string]bool{"amd64": true, "riscv64": true, "": false, "amd64 ": false, "x86_64": false} {
		if ValidArch(v) != want {
			t.Errorf("ValidArch(%q) != %v", v, want)
		}
	}
}

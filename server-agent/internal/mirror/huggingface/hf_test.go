// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package huggingface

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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	shaA = "4b2c8f0e1d3a5b6c7d8e9f0a1b2c3d4e5f607182"
	shaB = "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432"

	// The file contents the testdata tree pages describe.
	configBody    = "{\"model_type\":\"demo\"}\n" // git blob dc309e4e...
	weightsBody   = "demo safetensors weights\n"  // sha256 5c02201d...
	tokenizerBody = "{\"version\":\"1.0\"}\n"     // git blob 3ea0a492...
	weightsSHA256 = "5c02201d86c87a0929d119ab917ca2358e65b7d9bd3508c55fbbbdadea700d2e"
	configOID     = "dc309e4e66c6cc0820fc24d3542435e0b94e9eb1"

	hub      = "huggingface.co"
	cdnHost  = "us.aws.cdn.hf.co"
	credEnv  = "OP_MIRROR_CRED_HF"
	credTok  = "hf_test_token"
	nextLink = `<https://huggingface.co/api/models/org/m/tree/%s?recursive=False&expand=False&cursor=abc>; rel="next"`
)

// reply is one canned upstream answer. With gate set, the body sends its
// first half at once and the rest only after gate is closed.
type reply struct {
	status int
	header http.Header
	body   []byte
	gate   chan struct{}
}

// gatedReader blocks until gate is closed, then reads r.
type gatedReader struct {
	gate chan struct{}
	r    io.Reader
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	return g.r.Read(p)
}

// seen is one request the fake upstream received.
type seen struct {
	key, auth string
}

// fakeUpstream answers the fetcher in memory (any host, no TLS), keyed by
// host + escaped path [+ "?" + raw query], and records every request.
type fakeUpstream struct {
	mu      sync.Mutex
	replies map[string]reply
	reqs    []seen
}

func (u *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	k := r.URL.Host + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		k += "?" + r.URL.RawQuery
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reqs = append(u.reqs, seen{k, r.Header.Get("Authorization")})
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	if rp, ok := u.replies[k]; ok {
		resp.StatusCode = rp.status
		for h, v := range rp.header {
			resp.Header[h] = v
		}
		resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(rp.body)), int64(len(rp.body))
		if rp.gate != nil {
			half := len(rp.body) / 2
			resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(rp.body[:half]), &gatedReader{rp.gate, bytes.NewReader(rp.body[half:])}))
		}
	}
	return resp, nil
}

func (u *fakeUpstream) set(k string, rp reply) {
	u.mu.Lock()
	u.replies[k] = rp
	u.mu.Unlock()
}

func (u *fakeUpstream) requests() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seen(nil), u.reqs...)
}

func (u *fakeUpstream) count() int { return len(u.requests()) }

// countPrefix counts the requests whose key starts with prefix.
func (u *fakeUpstream) countPrefix(prefix string) int {
	n := 0
	for _, r := range u.requests() {
		if strings.HasPrefix(r.key, prefix) {
			n++
		}
	}
	return n
}

func ok(body []byte, h ...string) reply {
	hdr := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	for i := 0; i+1 < len(h); i += 2 {
		hdr.Set(h[i], h[i+1])
	}
	return reply{status: http.StatusOK, header: hdr, body: body}
}

func redirect(status int, location string) reply {
	return reply{status: status, header: http.Header{"Location": {location}}}
}

func testdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSpace(b)
}

type hfEnv struct {
	up     *fakeUpstream
	online atomic.Bool
	// shift moves the store's clock, which stamps FetchedAt (see age).
	shift atomic.Int64
	st    *store.Store
	cache *mirror.Cache
	src   mirror.Source
}

func testSource() mirror.Source {
	return mirror.Source{
		Name: "hf", Type: "huggingface", BaseURLField: BaseURLField,
		Config:        map[string]string{BaseURLField: "https://huggingface.co"},
		RedirectHosts: []string{"*.hf.co", "cdn-lfs.huggingface.co"},
		CredentialEnv: credEnv,
	}
}

func newHFEnv(t *testing.T) *hfEnv {
	t.Helper()
	e := &hfEnv{up: &fakeUpstream{replies: map[string]reply{}}, src: testSource()}
	e.online.Store(true)
	now := func() time.Time { return time.Now().Add(time.Duration(e.shift.Load())) }
	st, err := store.Open(t.TempDir(), store.Options{Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: e.online.Load, Transport: e.up,
		Getenv: func(k string) string {
			if k == credEnv {
				return credTok
			}
			return ""
		},
		Logger: slog.New(slog.DiscardHandler),
	})
	e.cache = mirror.NewCache(st, f)
	return e
}

// repoAt makes the fake hub serve org/m with main at sha: the revision, the
// two root tree pages and the three files.
func (e *hfEnv) repoAt(t *testing.T, sha string) {
	t.Helper()
	rev := bytes.ReplaceAll(testdata(t, "revision.json"), []byte(shaA), []byte(sha))
	e.up.set(hub+"/api/models/org/m/revision/main", ok(rev))
	tree := hub + "/api/models/org/m/tree/" + sha
	e.up.set(tree+"?expand=false&recursive=false", ok(testdata(t, "tree-page1.json"), "Link", strings.ReplaceAll(nextLink, "%s", sha)))
	e.up.set(tree+"?cursor=abc&expand=false&recursive=false", ok(testdata(t, "tree-page2.json")))
	res := hub + "/org/m/resolve/" + sha
	e.up.set(res+"/config.json", redirect(http.StatusTemporaryRedirect, "/api/resolve-cache/models/org/m/"+sha+"/config.json"))
	e.up.set(hub+"/api/resolve-cache/models/org/m/"+sha+"/config.json", reply{status: 200, header: http.Header{"Content-Type": {"application/json"}}, body: []byte(configBody)})
	e.up.set(res+"/model.safetensors", redirect(http.StatusFound, "https://"+cdnHost+"/repos/ab/cd/"+weightsSHA256+"?X-Amz-Signature=sig"))
	e.up.set(cdnHost+"/repos/ab/cd/"+weightsSHA256+"?X-Amz-Signature=sig", reply{status: 200, header: http.Header{"X-Xet-Hash": {"x"}}, body: []byte(weightsBody)})
	e.up.set(res+"/tokenizer.json", reply{status: 200, body: []byte(tokenizerBody)})
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool
}

func (a answer) code() string {
	var v struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(a.body, &v)
	return v.Code
}

func (e *hfEnv) handler() http.Handler {
	return New().Handler(mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginOnDemand})
}

func (e *hfEnv) do(t *testing.T, method, target string, h http.Header) answer {
	t.Helper()
	req := httptest.NewRequest(method, "/"+target, http.NoBody)
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v) // canonicalizes the X-OP-Mirror-* names
		}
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
		e.handler().ServeHTTP(rec, req)
	}()
	res := rec.Result()
	b, _ := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header, b, aborted}
}

func (e *hfEnv) get(t *testing.T, target string) answer {
	t.Helper()
	return e.do(t, http.MethodGet, target, nil)
}

// age re-stores the meta entry key as if fetched d ago.
func (e *hfEnv) age(t *testing.T, key string, d time.Duration) {
	t.Helper()
	ent, found := e.st.Lookup("hf", key)
	if !found {
		t.Fatalf("age: %s not stored", key)
	}
	b, err := e.st.OpenBlob(ent)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(b)
	_ = b.Close()
	if err != nil {
		t.Fatal(err)
	}
	e.shift.Store(int64(-d))
	defer e.shift.Store(0)
	w, err := e.st.Begin("hf", key, store.KindMeta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ent.Meta, ent.Origin, ""); err != nil {
		t.Fatal(err)
	}
}

// noForbiddenHeaders fails when an answer carries a header the mirror must
// never send a Hugging Face client.
func noForbiddenHeaders(t *testing.T, a answer) {
	t.Helper()
	for k := range a.header {
		if k == "Location" || strings.HasPrefix(k, "X-Xet-") {
			t.Errorf("answer carries %s: %v", k, a.header)
		}
	}
}

func TestRevisionPassThroughAndQuery(t *testing.T) {
	e := newHFEnv(t)
	body := testdata(t, "revision.json")
	e.up.set(hub+"/api/models/org/m/revision/main?blobs=true", ok(body))
	a := e.get(t, "api/models/org/m/revision/main?blobs=True&foo=1")
	if a.status != 200 || !bytes.Equal(a.body, body) {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
	if reqs := e.up.requests(); len(reqs) != 1 || reqs[0].key != hub+"/api/models/org/m/revision/main?blobs=true" {
		t.Fatalf("upstream requests %+v", reqs)
	}
	if _, found := e.st.Lookup("hf", "api/models/org/m/revision/main?blobs=true"); !found {
		t.Error("the answer is not stored under its canonical query")
	}
	// expand values are sorted and repeated; other parameters dropped.
	e.up.set(hub+"/api/models/org/m?expand=author&expand=sha&securityStatus=false", ok([]byte(`{"sha":"`+shaA+`"}`)))
	if a := e.get(t, "api/models/org/m?expand=sha&expand=author&securityStatus=0&x=y"); a.status != 200 {
		t.Fatalf("info with expand: %d", a.status)
	}
	for _, bad := range []string{"api/models/org/m?blobs=maybe", "api/models/org/m?expand=a-b", "api/models/org/m?expand=" + strings.Repeat("&expand=a", 33)} {
		if a := e.get(t, bad); a.status != 400 || a.code() != "mirror.bad_request" {
			t.Errorf("%s: %d %s", bad, a.status, a.body)
		}
	}
}

func TestRevisionTTLAndOfflineLastGood(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	if a := e.get(t, "org/m/resolve/main/config.json"); a.status != 200 || a.header.Get("X-Repo-Commit") != shaA || string(a.body) != configBody {
		t.Fatalf("first answer %d %v %q", a.status, a.header, a.body)
	}
	e.repoAt(t, shaB)
	revKey := RevisionKey("models", "org/m", "main")

	e.age(t, revKey, 9*time.Minute)
	before := e.up.count()
	if a := e.do(t, http.MethodHead, "org/m/resolve/main/config.json", nil); a.status != 200 || a.header.Get("X-Repo-Commit") != shaA {
		t.Fatalf("within 10 min: %d commit %q", a.status, a.header.Get("X-Repo-Commit"))
	}
	if n := e.up.count() - before; n != 0 {
		t.Fatalf("within 10 min: %d upstream requests", n)
	}

	e.age(t, revKey, 11*time.Minute)
	if a := e.get(t, "org/m/resolve/main/config.json"); a.status != 200 || a.header.Get("X-Repo-Commit") != shaB {
		t.Fatalf("after 10 min: %d commit %q", a.status, a.header.Get("X-Repo-Commit"))
	}
	before = e.up.count()
	if a := e.get(t, "org/m/resolve/"+shaA+"/config.json"); a.status != 200 || string(a.body) != configBody {
		t.Fatalf("file of A: %d %q", a.status, a.body)
	}
	if n := e.up.count() - before; n != 0 {
		t.Fatalf("file of A: %d upstream requests", n)
	}

	e.online.Store(false)
	e.age(t, revKey, 21*time.Minute)
	before = e.up.count()
	if a := e.get(t, "org/m/resolve/main/config.json"); a.status != 200 || a.header.Get("X-Repo-Commit") != shaB {
		t.Fatalf("offline: %d commit %q", a.status, a.header.Get("X-Repo-Commit"))
	}
	if n := e.up.count() - before; n != 0 {
		t.Fatalf("offline: %d upstream requests", n)
	}
}

func TestTreeStripsXetHashAndRewritesLink(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	e.up.set(hub+"/api/models/org/m/tree/"+shaA+"?expand=false&recursive=true",
		ok(testdata(t, "tree-page1.json"), "Link", `<https://huggingface.co/api/models/org/m/tree/`+shaA+`?recursive=True&expand=False&cursor=abc>; rel="next"`))
	a := e.do(t, http.MethodGet, "api/models/org/m/tree/main?recursive=True", http.Header{mirror.HeaderBase: {"http://127.0.0.1:7480/hf/"}})
	if a.status != 200 {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
	if bytes.Contains(a.body, []byte("xetHash")) || !bytes.Contains(a.body, []byte(weightsSHA256)) {
		t.Fatalf("body %s", a.body)
	}
	want := `<http://127.0.0.1:7480/hf/api/models/org/m/tree/` + shaA + `?cursor=abc&expand=false&recursive=true>; rel="next"`
	if got := a.header.Get("Link"); got != want {
		t.Fatalf("Link = %q, want %q", got, want)
	}
	if _, found := e.st.Lookup("hf", TreeKey("models", "org/m", shaA, "", TreeQuery{Recursive: true})); !found {
		t.Error("the page is not stored under its TreeKey")
	}
	noForbiddenHeaders(t, a)
	// A sub-directory keeps its (escaped) path in the rewritten link.
	e.up.set(hub+"/api/models/org/m/tree/"+shaA+"/a%20dir/x?expand=false&recursive=false",
		ok([]byte(`[]`), "Link", `<https://huggingface.co/whatever?cursor=n2&limit=5&evil=1>; rel="next"`))
	a = e.do(t, http.MethodGet, "api/models/org/m/tree/"+shaA+"/a%20dir%2Fx", http.Header{mirror.HeaderBase: {"https://m.example/r/tok/hf/"}})
	want = `<https://m.example/r/tok/hf/api/models/org/m/tree/` + shaA + `/a%20dir/x?cursor=n2&expand=false&limit=5&recursive=false>; rel="next"`
	if got := a.header.Get("Link"); a.status != 200 || got != want {
		t.Fatalf("sub-directory: %d Link = %q, want %q", a.status, got, want)
	}
}

func TestTreeLinkUsesValidatedBase(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	e.up.set(hub+"/api/models/org/m/tree/"+shaA+"?expand=false&recursive=true",
		ok(testdata(t, "tree-page1.json"), "Link", `<https://huggingface.co/api/models/org/m/tree/`+shaA+`?recursive=True&expand=False&cursor=abc>; rel="next"`))
	for _, base := range []string{"http://h/hf/\r\nX: y", "", "http://h/other/", "ftp://h/hf/"} {
		a := e.do(t, http.MethodGet, "api/models/org/m/tree/"+shaA+"?recursive=true", http.Header{mirror.HeaderBase: {base}})
		if got := a.header.Get("Link"); a.status != 200 || got != `<?cursor=abc&expand=false&recursive=true>; rel="next"` {
			t.Errorf("base %q: %d Link = %q", base, a.status, got)
		}
	}
}

func TestResolveHeadHeadersLFS(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	a := e.do(t, http.MethodHead, "org/m/resolve/main/model.safetensors", nil)
	if a.status != 200 {
		t.Fatalf("status %d %s", a.status, a.body)
	}
	for h, want := range map[string]string{
		"X-Repo-Commit":  shaA,
		"X-Linked-Etag":  `"` + weightsSHA256 + `"`,
		"Etag":           `"` + weightsSHA256 + `"`,
		"X-Linked-Size":  "25",
		"Content-Length": "25",
	} {
		if got := a.header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
	noForbiddenHeaders(t, a)
	if n := e.up.countPrefix(hub+"/org/") + e.up.countPrefix(cdnHost); n != 0 {
		t.Errorf("HEAD made %d artifact requests", n)
	}
	// A non-LFS file: the git blob id is the ETag.
	a = e.do(t, http.MethodHead, "org/m/resolve/main/config.json", nil)
	if a.status != 200 || a.header.Get("X-Linked-Etag") != `"`+configOID+`"` || a.header.Get("X-Linked-Size") != "22" {
		t.Errorf("config.json HEAD %d %v", a.status, a.header)
	}
}

func TestResolveGetVerifiesLFSAndBlob(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	a := e.get(t, "org/m/resolve/main/model.safetensors")
	if a.status != 200 || string(a.body) != weightsBody || a.header.Get("X-Linked-Etag") != `"`+weightsSHA256+`"` {
		t.Fatalf("LFS GET %d %v %q", a.status, a.header, a.body)
	}
	noForbiddenHeaders(t, a)
	if ent, found := e.st.Lookup("hf", ResolveKey("models", "org/m", shaA, "model.safetensors")); !found || ent.Unverified || ent.SHA256 != weightsSHA256 {
		t.Fatalf("LFS entry %+v %v", ent, found)
	}
	a = e.get(t, "org/m/resolve/main/config.json")
	if a.status != 200 || string(a.body) != configBody {
		t.Fatalf("blob GET %d %q", a.status, a.body)
	}
	if ent, found := e.st.Lookup("hf", ResolveKey("models", "org/m", shaA, "config.json")); !found || ent.Unverified {
		t.Fatalf("blob entry %+v %v", ent, found)
	}
	// A stored blob answers ranges.
	a = e.do(t, http.MethodGet, "org/m/resolve/main/config.json", http.Header{"Range": {"bytes=0-3"}})
	if a.status != http.StatusPartialContent || string(a.body) != configBody[:4] || a.header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("range GET %d %v %q", a.status, a.header, a.body)
	}

	// Tampered bytes on the CDN and on the resolve-cache: nothing is stored.
	t2 := newHFEnv(t)
	t2.repoAt(t, shaA)
	t2.up.set(cdnHost+"/repos/ab/cd/"+weightsSHA256+"?X-Amz-Signature=sig", reply{status: 200, body: []byte("demo safetensors weightz\n")})
	t2.up.set(hub+"/api/resolve-cache/models/org/m/"+shaA+"/config.json", reply{status: 200, body: []byte("{\"model_type\":\"evil\"}\n")})
	for _, p := range []string{"model.safetensors", "config.json"} {
		a := t2.get(t, "org/m/resolve/main/"+p)
		if !a.aborted && (a.status != 502 || a.code() != "mirror.integrity_failed") {
			t.Errorf("tampered %s: %d %s", p, a.status, a.body)
		}
		if _, found := t2.st.Lookup("hf", ResolveKey("models", "org/m", shaA, p)); found {
			t.Errorf("tampered %s was stored", p)
		}
	}
}

func TestResolveFollowsTreePages(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	a := e.get(t, "org/m/resolve/main/tokenizer.json")
	if a.status != 200 || string(a.body) != tokenizerBody {
		t.Fatalf("page-2 file: %d %q", a.status, a.body)
	}
	if _, found := e.st.Lookup("hf", TreeKey("models", "org/m", shaA, "", TreeQuery{Cursor: "abc"})); !found {
		t.Error("the second page is not stored under its TreeKey")
	}
}

func TestResolveEntryNotFound(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	for _, p := range []string{"absent.bin", "onnx"} { // onnx is a directory
		for _, m := range []string{http.MethodGet, http.MethodHead} {
			a := e.do(t, m, "org/m/resolve/main/"+p, nil)
			if a.status != 404 || a.header.Get("X-Error-Code") != "EntryNotFound" || a.header.Get("X-Error-Message") != "Entry not found" {
				t.Errorf("%s %s: %d %v", m, p, a.status, a.header)
			}
		}
	}
}

func TestResolveMissOfflineHasNoErrorCode(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	e.online.Store(false)
	for _, target := range []string{"org/m/resolve/main/config.json", "org/m/resolve/" + shaA + "/config.json", "api/models/org/m/tree/main"} {
		a := e.get(t, target)
		if a.status != 404 || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline || a.header.Get("X-Error-Code") != "" {
			t.Errorf("%s: %d %v", target, a.status, a.header)
		}
	}
	// Metadata stored, artifact not: still a miss offline.
	e.online.Store(true)
	if a := e.do(t, http.MethodHead, "org/m/resolve/main/config.json", nil); a.status != 200 {
		t.Fatalf("HEAD %d", a.status)
	}
	e.online.Store(false)
	if a := e.get(t, "org/m/resolve/main/config.json"); a.status != 404 || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline || a.header.Get("X-Repo-Commit") != "" {
		t.Errorf("artifact miss offline: %d %v", a.status, a.header)
	}
}

func TestGatedRepoPassesErrorCode(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	msg := "Access to model org/gated is restricted. You must have access to it."
	e.up.set(hub+"/api/models/org/gated/revision/main", reply{status: 401, header: http.Header{
		"X-Error-Code": {"GatedRepo"}, "X-Error-Message": {msg + "\x01"},
	}, body: []byte(`{"error":"upstream text"}`)})
	for _, target := range []string{"org/gated/resolve/main/config.json", "api/models/org/gated/revision/main"} {
		a := e.get(t, target)
		var v struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(a.body, &v)
		if a.status != 401 || a.header.Get("X-Error-Code") != "GatedRepo" || a.header.Get("X-Error-Message") != msg || v.Error != msg {
			t.Errorf("%s: %d %v %s", target, a.status, a.header, a.body)
		}
	}
	if _, found := e.st.Lookup("hf", RevisionKey("models", "org/gated", "main")); found {
		t.Error("an error answer was stored")
	}
	// The credential reaches the hub, never the CDN.
	if a := e.get(t, "org/m/resolve/main/model.safetensors"); a.status != 200 {
		t.Fatalf("LFS GET %d", a.status)
	}
	sawHub, sawCDN := false, false
	for _, r := range e.up.requests() {
		switch {
		case strings.HasPrefix(r.key, hub+"/"):
			sawHub = true
			if r.auth != "Bearer "+credTok {
				t.Errorf("hub request %s without the credential", r.key)
			}
		case strings.HasPrefix(r.key, cdnHost+"/"):
			sawCDN = true
			if r.auth != "" {
				t.Errorf("CDN request %s carried Authorization", r.key)
			}
		}
	}
	if !sawHub || !sawCDN {
		t.Fatalf("requests %+v", e.up.requests())
	}
}

func TestUpstreamNotFoundPassesErrorCode(t *testing.T) {
	e := newHFEnv(t)
	e.up.set(hub+"/api/models/org/none/revision/main", reply{status: 404, header: http.Header{"X-Error-Code": {"RepoNotFound"}}})
	a := e.get(t, "org/none/resolve/main/x")
	if a.status != 404 || a.header.Get("X-Error-Code") != "RepoNotFound" || a.header.Get("X-Error-Message") != "" || a.header.Get(mirror.HeaderMirror) != "" {
		t.Fatalf("answer %d %v", a.status, a.header)
	}
}

func TestRevisionWithoutSHAIsUpstreamFailure(t *testing.T) {
	e := newHFEnv(t)
	e.up.set(hub+"/api/models/org/m/revision/main", ok([]byte(`{"sha":"MAIN"}`)))
	if a := e.get(t, "org/m/resolve/main/config.json"); a.status != 502 || a.code() != "mirror.upstream_failed" {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
}

func TestDatasetRoutes(t *testing.T) {
	e := newHFEnv(t)
	parquet := "parquet bytes\n"
	e.up.set(hub+"/api/datasets/org/d/revision/main", ok([]byte(`{"id":"org/d","sha":"`+shaB+`"}`)))
	e.up.set(hub+"/api/datasets/org/d/tree/"+shaB+"/data?expand=false&recursive=false",
		ok([]byte(`[{"type":"file","oid":"0000000000000000000000000000000000000000","size":14,"path":"data/x.parquet","lfs":{"oid":"`+sha256Hex(parquet)+`","size":14,"pointerSize":130}}]`)))
	e.up.set(hub+"/datasets/org/d/resolve/"+shaB+"/data/x.parquet", reply{status: 200, body: []byte(parquet)})
	if a := e.get(t, "datasets/org/d/resolve/main/data/x.parquet"); a.status != 200 || string(a.body) != parquet || a.header.Get("X-Repo-Commit") != shaB {
		t.Fatalf("dataset resolve %d %v %q", a.status, a.header, a.body)
	}
	if _, found := e.st.Lookup("hf", ResolveKey("datasets", "org/d", shaB, "data/x.parquet")); !found {
		t.Error("dataset file not stored under its ResolveKey")
	}
	if a := e.get(t, "api/datasets/org/d/tree/main/data"); a.status != 200 || !bytes.Contains(a.body, []byte("x.parquet")) {
		t.Fatalf("dataset tree %d %s", a.status, a.body)
	}
	before := e.up.count()
	for _, target := range []string{
		"spaces/org/s/resolve/main/app.py", "api/spaces/org/s", "api/spaces/org/s/tree/main",
		"api/models/org/m/paths-info/main", "api/models/org/m/tree", "api/models", "api/models/org/m/refs",
		"org/m/resolve/main", "org/m/blob/main/x", "a/b/c/resolve/main/x",
	} {
		if a := e.get(t, target); a.status != 404 {
			t.Errorf("%s: %d", target, a.status)
		}
	}
	if n := e.up.count() - before; n != 0 {
		t.Errorf("unknown routes made %d upstream requests", n)
	}
}

func TestSingleSegmentRepo(t *testing.T) {
	e := newHFEnv(t)
	e.up.set(hub+"/api/models/gpt2/revision/main", ok([]byte(`{"id":"gpt2","sha":"`+shaA+`"}`)))
	e.up.set(hub+"/api/models/gpt2/tree/"+shaA+"?expand=false&recursive=false", ok(testdata(t, "tree-page1.json")))
	e.up.set(hub+"/gpt2/resolve/"+shaA+"/config.json", reply{status: 200, body: []byte(configBody)})
	if a := e.get(t, "gpt2/resolve/main/config.json"); a.status != 200 || string(a.body) != configBody {
		t.Fatalf("gpt2 resolve %d %s", a.status, a.body)
	}
	if a := e.get(t, "api/models/gpt2/revision/main"); a.status != 200 {
		t.Fatalf("gpt2 revision %d", a.status)
	}
}

func TestQuotedRevisionWithSlash(t *testing.T) {
	e := newHFEnv(t)
	e.up.set(hub+"/api/models/org/m/revision/refs%2Fpr%2F1", ok([]byte(`{"sha":"`+shaA+`"}`)))
	e.up.set(hub+"/api/models/org/m/tree/"+shaA+"?expand=false&recursive=false", ok(testdata(t, "tree-page1.json")))
	e.up.set(hub+"/org/m/resolve/"+shaA+"/config.json", reply{status: 200, body: []byte(configBody)})
	a := e.get(t, "org/m/resolve/refs%2Fpr%2F1/config.json")
	if a.status != 200 || a.header.Get("X-Repo-Commit") != shaA {
		t.Fatalf("answer %d %v", a.status, a.header)
	}
	if reqs := e.up.requests(); len(reqs) == 0 || !strings.HasSuffix(reqs[0].key, "/revision/refs%2Fpr%2F1") {
		t.Fatalf("upstream requests %+v", reqs)
	}
}

func TestBadRequests(t *testing.T) {
	e := newHFEnv(t)
	for _, target := range []string{
		"org/m/resolve/main/a%3Fb",
		"org/m/resolve/main/" + strings.Repeat("a", 1025),
		"org/m/resolve/main/a%01b",
		"org/m/resolve/main/a%ffb",    // not UTF-8
		"org/m/resolve/main/a%c2%85b", // U+0085, a C1 control
		"api/models/org/m/tree/main?limit=0",
		"api/models/org/m/tree/main?cursor=" + strings.Repeat("c", 2049),
	} {
		if a := e.get(t, target); a.status != 400 || a.code() != "mirror.bad_request" {
			t.Errorf("%.60s: %d %s", target, a.status, a.body)
		}
	}
	if n := e.up.count(); n != 0 {
		t.Errorf("bad requests made %d upstream requests", n)
	}
	if a := e.do(t, http.MethodPost, "api/models/org/m", nil); a.status != 405 {
		t.Errorf("POST %d", a.status)
	}
}

func TestTypeDescriptor(t *testing.T) {
	typ := New().Type()
	if typ.Type != "huggingface" || typ.AdapterVersion != 1 || !typ.Primary || typ.Unverified || typ.TargetFields == nil || len(typ.TargetFields) != 0 {
		t.Fatalf("type %+v", typ)
	}
	if len(typ.ConfigFields) != 1 || typ.ConfigFields[0].Name != "endpoint" || typ.ConfigFields[0].Kind != "url" || !typ.ConfigFields[0].Required {
		t.Fatalf("config fields %+v", typ.ConfigFields)
	}
	if len(typ.Presets) != 1 {
		t.Fatalf("presets %+v", typ.Presets)
	}
	p := typ.Presets[0]
	wantHosts := []string{"*.hf.co", "cdn-lfs.huggingface.co", "cdn-lfs-us-1.huggingface.co", "cdn-lfs-eu-1.huggingface.co"}
	if p.Name != "hf" || len(p.Config) != 1 || p.Config["endpoint"] != "https://huggingface.co" || strings.Join(p.RedirectHosts, ",") != strings.Join(wantHosts, ",") {
		t.Errorf("preset %+v", p)
	}
	if New().BaseURLField() != "endpoint" || BaseURLField != "endpoint" || KindModels != "models" || KindDatasets != "datasets" {
		t.Error("field and kind names")
	}
}

func TestBadEndpoint(t *testing.T) {
	e := newHFEnv(t)
	e.src.Config = map[string]string{BaseURLField: "http://huggingface.co"}
	if a := e.get(t, "api/models/org/m"); a.status != 502 || a.code() != "mirror.host_not_allowed" {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// gateOnHeader is a recorder that opens a gated upstream body once the
// answer's header is written, so the answer is decided while the download
// is still in flight.
type gateOnHeader struct {
	*httptest.ResponseRecorder
	once sync.Once
	gate chan struct{}
}

func (g *gateOnHeader) WriteHeader(code int) {
	g.ResponseRecorder.WriteHeader(code)
	g.once.Do(func() { close(g.gate) })
}

// TestInFlightGetHasNoAcceptRanges: a GET answered while the file is still
// downloading carries the file headers but no Accept-Ranges (it would ignore
// a Range); the stored file then answers ranges.
func TestInFlightGetHasNoAcceptRanges(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	gate := make(chan struct{})
	e.up.set(hub+"/org/m/resolve/"+shaA+"/tokenizer.json", reply{status: 200, body: []byte(tokenizerBody), gate: gate})
	rec := &gateOnHeader{ResponseRecorder: httptest.NewRecorder(), gate: gate}
	e.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/org/m/resolve/main/tokenizer.json", http.NoBody))
	if rec.Code != 200 || rec.Body.String() != tokenizerBody || rec.Header().Get("X-Repo-Commit") != shaA {
		t.Fatalf("in-flight GET %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "" {
		t.Fatalf("in-flight GET carries Accept-Ranges %q", got)
	}
	if a := e.get(t, "org/m/resolve/main/tokenizer.json"); a.header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("stored GET headers %v", a.header)
	}
}

// failingStream fails its first read.
type failingStream struct{}

func (failingStream) Read([]byte) (int, error) { return 0, mirror.ErrUpstream }
func (failingStream) Close() error             { return nil }
func (failingStream) Size() int64              { return 10 }
func (failingStream) ContentType() string      { return "" }

// TestFailedStreamDropsFileHeaders: a stream that fails before its first
// byte is answered as an error without the file headers.
func TestFailedStreamDropsFileHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	serveFile(rec, httptest.NewRequest(http.MethodGet, "/x", http.NoBody), failingStream{}, shaA, configOID, "10")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d", rec.Code)
	}
	for _, h := range fileHeaders {
		if v := rec.Header().Get(h); v != "" {
			t.Errorf("error answer carries %s: %q", h, v)
		}
	}
}

// TestBadNextLinkIsUpstreamFailure: a page naming a next page that cannot be
// followed is an upstream failure, never a false EntryNotFound or a listing
// that silently ends.
func TestBadNextLinkIsUpstreamFailure(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	e.up.set(hub+"/api/models/org/m/tree/"+shaA+"?expand=false&recursive=false",
		ok(testdata(t, "tree-page1.json"), "Link", `<https://huggingface.co/x?cursor=`+strings.Repeat("c", 2049)+`>; rel="next"`))
	for _, target := range []string{"org/m/resolve/main/tokenizer.json", "api/models/org/m/tree/main"} {
		if a := e.get(t, target); a.status != 502 || a.code() != "mirror.upstream_failed" || a.header.Get("X-Error-Code") != "" {
			t.Errorf("%s: %d %v %s", target, a.status, a.header, a.body)
		}
	}
	// A file on the page itself is still found.
	if a := e.do(t, http.MethodHead, "org/m/resolve/main/config.json", nil); a.status != 200 {
		t.Errorf("listed file: %d", a.status)
	}
}

// TestRedirectHostRefusalIsNotPassedThrough: a CDN 403 (an expired signed
// URL) is an upstream failure, not the hub's own 403; a 403 of the hub's
// resolve answer keeps its error code.
func TestRedirectHostRefusalIsNotPassedThrough(t *testing.T) {
	e := newHFEnv(t)
	e.repoAt(t, shaA)
	e.up.set(cdnHost+"/repos/ab/cd/"+weightsSHA256+"?X-Amz-Signature=sig", reply{status: 403, header: http.Header{"X-Error-Message": {"Request has expired"}}})
	a := e.get(t, "org/m/resolve/main/model.safetensors")
	if a.status != 502 || a.code() != "mirror.upstream_failed" || a.header.Get("X-Error-Message") != "" || a.header.Get("X-Repo-Commit") != "" {
		t.Fatalf("CDN 403: %d %v %s", a.status, a.header, a.body)
	}
	e.up.set(hub+"/org/m/resolve/"+shaA+"/config.json", reply{status: 403, header: http.Header{"X-Error-Code": {"GatedRepo"}}})
	if a := e.get(t, "org/m/resolve/main/config.json"); a.status != 403 || a.header.Get("X-Error-Code") != "GatedRepo" {
		t.Fatalf("hub 403: %d %v", a.status, a.header)
	}
}

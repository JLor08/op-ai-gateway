// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git blob ids
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	stubRepo   = "acme/tiny-model"
	stubCommit = "0123456789abcdef0123456789abcdef01234567"
)

// stubFile is one repository file of the HF stub.
type stubFile struct {
	path    string
	content []byte
	lfs     bool
}

func gitBlobID(b []byte) string {
	h := sha1.New() //nolint:gosec // git blob ids
	h.Write(gitBlobPrefix(int64(len(b))))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func (f stubFile) spec() transfer.HFFileSpec {
	s := transfer.HFFileSpec{Path: f.path, RelPath: f.path, Size: int64(len(f.content))}
	if f.lfs {
		s.LFSSHA256 = sha(f.content)
	} else {
		s.BlobID = gitBlobID(f.content)
	}
	return s
}

type stubRequest struct {
	path, query, rng, auth string
}

// hfStub is an httptest Hugging Face: revision, paginated tree and resolve
// endpoints for one repository. Hooks override single answers.
type hfStub struct {
	srv      *httptest.Server
	files    []stubFile
	dirs     []string
	pageSize int

	mu       sync.Mutex
	requests []stubRequest
	// resolve, when set, may answer a resolve request itself (true = done).
	resolve func(w http.ResponseWriter, r *http.Request, f stubFile, n int) bool
	// api, when set, may answer an API request itself (true = done).
	api  func(w http.ResponseWriter, r *http.Request) bool
	nres map[string]int
}

func newHFStub(t *testing.T, files ...stubFile) *hfStub {
	t.Helper()
	st := &hfStub{files: files, pageSize: 1000, nres: map[string]int{}}
	st.srv = httptest.NewServer(http.HandlerFunc(st.serve))
	t.Cleanup(st.srv.Close)
	return st
}

func (st *hfStub) reqs() []stubRequest {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]stubRequest(nil), st.requests...)
}

func (st *hfStub) serve(w http.ResponseWriter, r *http.Request) {
	st.mu.Lock()
	st.requests = append(st.requests, stubRequest{path: r.URL.Path, query: r.URL.RawQuery, rng: r.Header.Get("Range"), auth: r.Header.Get("Authorization")})
	api, resolve := st.api, st.resolve
	st.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/models/"+stubRepo+"/revision/"):
		if api != nil && api(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": stubRepo, "sha": stubCommit, "siblings": []any{}})
	case r.URL.Path == "/api/models/"+stubRepo+"/tree/"+stubCommit:
		if api != nil && api(w, r) {
			return
		}
		st.serveTree(w, r)
	case strings.HasPrefix(r.URL.Path, "/"+stubRepo+"/resolve/"+stubCommit+"/"):
		p := strings.TrimPrefix(r.URL.Path, "/"+stubRepo+"/resolve/"+stubCommit+"/")
		for _, f := range st.files {
			if f.path != p {
				continue
			}
			st.mu.Lock()
			st.nres[p]++
			n := st.nres[p]
			st.mu.Unlock()
			if resolve != nil && resolve(w, r, f, n) {
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.content))
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (st *hfStub) serveTree(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("recursive") != "true" || r.URL.Query().Get("expand") != "true" {
		http.Error(w, "bad query", http.StatusBadRequest)
		return
	}
	var entries []map[string]any
	for _, d := range st.dirs {
		entries = append(entries, map[string]any{"type": "directory", "path": d, "size": 0, "oid": strings.Repeat("d", 40)})
	}
	for _, f := range st.files {
		e := map[string]any{"type": "file", "path": f.path, "size": len(f.content), "oid": gitBlobID(f.content)}
		if f.lfs {
			e["oid"] = strings.Repeat("e", 40) // the pointer's blob id
			e["lfs"] = map[string]any{"oid": sha(f.content), "size": len(f.content), "pointerSize": 134}
		}
		entries = append(entries, e)
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	end := min(start+st.pageSize, len(entries))
	if end < len(entries) {
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/models/%s/tree/%s?recursive=true&expand=true&cursor=%d>; rel="next"`, st.srv.URL, stubRepo, stubCommit, end))
	}
	page := entries[start:end]
	if page == nil {
		page = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(page)
}

func TestHFListResolvesCommitAndPaginates(t *testing.T) {
	files := []stubFile{
		{path: "README.md", content: []byte("# tiny\n")},
		{path: "model-Q4_K_M.gguf", content: []byte("gguf-weights-q4"), lfs: true},
		{path: "sub/mmproj.gguf", content: []byte("projector"), lfs: true},
		{path: "config.json", content: []byte("{}")},
	}
	st := newHFStub(t, files...)
	st.dirs = []string{"sub"}
	st.pageSize = 2 // five entries over three pages
	c := newHFClient(st.srv.URL+"/", "")
	commit, got, truncated, err := c.List(context.Background(), stubRepo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if commit != stubCommit || truncated {
		t.Fatalf("commit %q truncated %v", commit, truncated)
	}
	if len(got) != len(files) {
		t.Fatalf("files: %+v", got)
	}
	byPath := map[string]transfer.HFFileSpec{}
	for _, f := range got {
		byPath[f.Path] = f
	}
	for _, f := range files {
		g, ok := byPath[f.path]
		want := f.spec()
		want.RelPath = ""
		if !ok || g != want {
			t.Errorf("%s: got %+v, want %+v", f.path, g, want)
		}
	}
	var treeCalls int
	reqs := st.reqs()
	for _, r := range reqs {
		if strings.Contains(r.path, "/tree/") {
			treeCalls++
			if !strings.HasSuffix(r.path, "/tree/"+stubCommit) {
				t.Errorf("tree listed at %q, not the resolved commit", r.path)
			}
		}
	}
	if treeCalls != 3 {
		t.Fatalf("tree pages fetched: %d, want 3", treeCalls)
	}
	if !strings.HasSuffix(reqs[0].path, "/revision/main") {
		t.Fatalf("first request %q", reqs[0].path)
	}
}

func TestHFListRevisionWithSlashIsEscaped(t *testing.T) {
	st := newHFStub(t, stubFile{path: "a.txt", content: []byte("a")})
	var raw string
	st.api = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/revision/") {
			raw = r.URL.EscapedPath()
		}
		return false
	}
	c := newHFClient(st.srv.URL, "")
	if _, _, _, err := c.List(context.Background(), stubRepo, "refs/pr/1"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(raw, "/revision/refs%2Fpr%2F1") {
		t.Fatalf("revision path %q", raw)
	}
}

func TestHFListTruncatesAt2000(t *testing.T) {
	var files []stubFile
	for i := range 2500 {
		files = append(files, stubFile{path: fmt.Sprintf("shard-%04d.bin", i), content: []byte{byte(i)}})
	}
	st := newHFStub(t, files...)
	c := newHFClient(st.srv.URL, "")
	_, got, truncated, err := c.List(context.Background(), stubRepo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(got) != 2000 {
		t.Fatalf("truncated %v, %d files", truncated, len(got))
	}
	// Pages of 1000: the third page shows a 2001st file exists, and listing
	// stops there.
	var tree int
	for _, r := range st.reqs() {
		if strings.Contains(r.path, "/tree/") {
			tree++
		}
	}
	if tree != 3 {
		t.Fatalf("tree pages fetched: %d, want 3", tree)
	}
	// Exactly 2000 files are not truncated.
	st2 := newHFStub(t, files[:2000]...)
	if _, got, truncated, err := newHFClient(st2.srv.URL, "").List(context.Background(), stubRepo, "main"); err != nil || truncated || len(got) != 2000 {
		t.Fatalf("2000 files: truncated %v, %d files, %v", truncated, len(got), err)
	}
}

func TestHFListRefusesForeignNextPage(t *testing.T) {
	st := newHFStub(t, stubFile{path: "a", content: []byte("a")})
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	st.api = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/tree/") {
			w.Header().Set("Link", `<`+other.URL+`/api/next>; rel="next"`)
			_, _ = w.Write([]byte("[]"))
			return true
		}
		return false
	}
	c := newHFClient(st.srv.URL, "")
	_, _, _, err := c.List(context.Background(), stubRepo, "main")
	var he *hfError
	if !errors.As(err, &he) || he.code != errHFBadResponse {
		t.Fatalf("err %v", err)
	}
}

func TestHFListMapsStatuses(t *testing.T) {
	for status, code := range map[int]string{
		http.StatusNotFound:        errHFNotFound,
		http.StatusUnauthorized:    errHFUnauthorized,
		http.StatusForbidden:       errHFUnauthorized,
		http.StatusTooManyRequests: errHFRateLimited,
		http.StatusBadGateway:      errHFUnavailable,
		http.StatusTeapot:          errHFBadResponse,
	} {
		st := newHFStub(t)
		st.api = func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(status)
			return true
		}
		_, _, _, err := newHFClient(st.srv.URL, "").List(context.Background(), stubRepo, "main")
		var he *hfError
		if !errors.As(err, &he) || he.code != code {
			t.Errorf("HTTP %d: %v, want %s", status, err, code)
		}
	}
}

func TestHFListBoundsPageSize(t *testing.T) {
	st := newHFStub(t)
	st.api = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/tree/") {
			_, _ = w.Write([]byte("["))
			_, _ = w.Write(bytes.Repeat([]byte(" "), hfMaxPageBytes+10))
			_, _ = w.Write([]byte("]"))
			return true
		}
		return false
	}
	_, _, _, err := newHFClient(st.srv.URL, "").List(context.Background(), stubRepo, "main")
	var he *hfError
	if !errors.As(err, &he) || he.code != errHFBadResponse {
		t.Fatalf("err %v", err)
	}
}

func TestHFInvalidRepoRefused(t *testing.T) {
	st := newHFStub(t)
	c := newHFClient(st.srv.URL, "")
	cases := []struct{ repo, rev string }{
		{"", "main"},
		{"../etc/passwd", "main"},
		{"a/b/c", "main"},
		{"-x/model", "main"},
		{"acme/model?x=1", "main"},
		{"acme/" + strings.Repeat("m", 97), "main"},
		{stubRepo, ""},
		{stubRepo, "../../x"},
		{stubRepo, "main..dev"},
		{stubRepo, "with space"},
		{stubRepo, strings.Repeat("r", 129)},
	}
	for _, tc := range cases {
		_, _, _, err := c.List(context.Background(), tc.repo, tc.rev)
		var he *hfError
		if !errors.As(err, &he) || he.code != errHFInvalidRepo {
			t.Errorf("List(%q, %q) = %v, want %s", tc.repo, tc.rev, err, errHFInvalidRepo)
		}
	}
	if n := len(st.reqs()); n != 0 {
		t.Fatalf("%d requests reached the stub", n)
	}
	for _, ok := range []string{"gpt2", "acme/model", "Org.Name/model_v1.5-GGUF"} {
		if !validHFRepo(ok) {
			t.Errorf("valid repo %q refused", ok)
		}
	}
	for _, ok := range []string{"main", "v1.0", "refs/pr/1", stubCommit} {
		if !validHFRevision(ok) {
			t.Errorf("valid revision %q refused", ok)
		}
	}
}

// The token reaches the endpoint's host but never a redirect target on
// another host (a CDN), and https is never left for http.
func TestHFRedirectDropsAuthorization(t *testing.T) {
	content := []byte("weights served by the cdn")
	var cdnAuth []string
	var mu sync.Mutex
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cdnAuth = append(cdnAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
	}))
	t.Cleanup(cdn.Close)
	f := stubFile{path: "model.gguf", content: content, lfs: true}
	st := newHFStub(t, f)
	st.resolve = func(w http.ResponseWriter, r *http.Request, _ stubFile, _ int) bool {
		http.Redirect(w, r, cdn.URL+"/blob/model.gguf?sig=abc", http.StatusFound)
		return true
	}
	t.Setenv("TEST_HF_TOKEN", "hf_SECRET")
	c := newHFClient(st.srv.URL, "TEST_HF_TOKEN")
	root, _ := newRootDir(t)
	rf := openResumable(t, root, "f")
	defer rf.Close()
	if err := c.download(context.Background(), stubRepo, stubCommit, f.spec(), rf, func(int64) {}); err != nil {
		t.Fatal(err)
	}
	if rf.Sum() != sha(content) {
		t.Fatal("content differs")
	}
	reqs := st.reqs()
	if len(reqs) != 1 || reqs[0].auth != "Bearer hf_SECRET" {
		t.Fatalf("origin requests: %+v", reqs)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cdnAuth) != 1 || cdnAuth[0] != "" {
		t.Fatalf("cdn saw Authorization %q", cdnAuth)
	}
}

func TestHFRedirectFromHTTPSToHTTPRefused(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the plaintext target was contacted")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/x", http.StatusFound)
	}))
	t.Cleanup(secure.Close)
	c := newHFClient(secure.URL, "")
	c.http.Transport.(*http.Transport).TLSClientConfig = secure.Client().Transport.(*http.Transport).TLSClientConfig
	_, _, _, err := c.List(context.Background(), stubRepo, "main")
	var he *hfError
	if !errors.As(err, &he) || he.code != errHFBadResponse {
		t.Fatalf("err %v", err)
	}
}

func TestHFRedirectsAreCapped(t *testing.T) {
	var n int
	var mu sync.Mutex
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		http.Redirect(w, r, srv.URL+"/hop/"+strconv.Itoa(k), http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	_, _, _, err := newHFClient(srv.URL, "").List(context.Background(), stubRepo, "main")
	var he *hfError
	if !errors.As(err, &he) || he.code != errHFBadResponse {
		t.Fatalf("err %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n != hfMaxRedirects {
		t.Fatalf("%d requests, want %d", n, hfMaxRedirects)
	}
}

// captureLogs routes the default logger into a buffer for the test.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

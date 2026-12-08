// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type serveEnv struct {
	s     *Server
	mod   string
	clock *atomic.Pointer[time.Time]
	files []transfer.FileSpec
	data  [][]byte
}

func hexSum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// newServeEnv installs model package "pk1" with the given file contents (with
// real hashes and mtimes in the manifest).
func newServeEnv(t *testing.T, contents ...[]byte) *serveEnv {
	t.Helper()
	e := &serveEnv{mod: t.TempDir(), clock: &atomic.Pointer[time.Time]{}, data: contents}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	e.clock.Store(&now)
	hooks := testHooks{}
	s, err := New(Options{ModelsDir: e.mod, MaxConcurrent: 2, Now: func() time.Time { return *e.clock.Load() }, hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	e.s = s
	ent := catalogEntry{ID: "pk1", Kind: "model", Category: "chat", Name: "m"}
	for i, c := range contents {
		rel := "f" + strconv.Itoa(i) + ".gguf"
		p := filepath.Join(e.mod, "chat", "m", rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, c, 0o644); err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Stat(p)
		ent.Files = append(ent.Files, catalogFile{RelPath: rel, Size: int64(len(c)), SHA256: hexSum(c), MTimeNS: fi.ModTime().UnixNano()})
		e.files = append(e.files, transfer.FileSpec{RelPath: rel, Size: int64(len(c)), SHA256: hexSum(c)})
	}
	if err := writeCatalogEntry(s.mod, ent); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *serveEnv) grant(job, secret string, expires time.Time, addrs ...string) transfer.CopyGrant {
	return transfer.CopyGrant{JobID: job, PackageID: "pk1", Files: e.files, RequesterAddrs: addrs, SecretSHA256: secretHash(secret), ExpiresAt: expires}
}

func (e *serveEnv) apply(grants ...transfer.CopyGrant) {
	e.s.Apply(transfer.Document{Storage: &transfer.StorageSection{Grants: grants}})
}

type resp struct {
	code int
	body []byte
	hdr  http.Header
}

func (e *serveEnv) get(method, job, index, secret, remote string, hdr ...string) resp {
	r := httptest.NewRequest(method, "/v1/copies/"+job+"/files/"+index, nil)
	r.RemoteAddr = net.JoinHostPort(remote, "4000")
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	e.s.handler().ServeHTTP(w, r)
	return resp{w.Code, w.Body.Bytes(), w.Header()}
}

func code(t *testing.T, r resp) string {
	t.Helper()
	s := string(r.body)
	i := strings.Index(s, `"code":"`)
	if i < 0 {
		return ""
	}
	s = s[i+8:]
	return s[:strings.Index(s, `"`)]
}

func TestServeRefusesForeignSourceAndExpiredGrant(t *testing.T) {
	file := []byte(strings.Repeat("secret-model-bytes", 100))
	e := newServeEnv(t, file, []byte("second"))
	now := *e.clock.Load()
	e.apply(e.grant("job-a", "s3cret", now.Add(time.Hour), "127.0.0.1"),
		e.grant("job-b", "other", now.Add(time.Hour), "127.0.0.1"),
		e.grant("job-old", "s3cret", now.Add(-time.Second), "127.0.0.1"),
		e.grant("job-lan", "s3cret", now.Add(time.Hour), "10.0.0.9"),
		e.grant("job-v6", "s3cret", now.Add(time.Hour), "fe80::1", "127.0.0.1"))
	cases := []struct {
		name                       string
		job, index, secret, remote string
		status                     int
		code                       string
	}{
		{"unknown job", "nope", "0", "s3cret", "127.0.0.1", 404, "copy.grant_unknown"},
		{"expired", "job-old", "0", "s3cret", "127.0.0.1", 410, "copy.grant_expired"},
		{"expired beats bad secret", "job-old", "0", "wrong", "127.0.0.1", 410, "copy.grant_expired"},
		{"wrong secret", "job-a", "0", "wrong", "127.0.0.1", 401, "copy.unauthorized"},
		{"no secret", "job-a", "0", "", "127.0.0.1", 401, "copy.unauthorized"},
		{"another grant's secret", "job-a", "0", "other", "127.0.0.1", 401, "copy.unauthorized"},
		{"bad secret beats bad remote", "job-lan", "0", "wrong", "127.0.0.1", 401, "copy.unauthorized"},
		{"remote not requester", "job-lan", "0", "s3cret", "127.0.0.1", 403, "copy.source_refused"},
		{"index past the end", "job-a", "7", "s3cret", "127.0.0.1", 404, "copy.file_unknown"},
		{"negative index", "job-a", "-1", "s3cret", "127.0.0.1", 404, "copy.file_unknown"},
		{"index not a number", "job-a", "x", "s3cret", "127.0.0.1", 404, "copy.file_unknown"},
	}
	for _, c := range cases {
		r := e.get("GET", c.job, c.index, c.secret, c.remote)
		if r.code != c.status || code(t, r) != c.code {
			t.Errorf("%s: got %d %q, want %d %s", c.name, r.code, r.body, c.status, c.code)
		}
		if len(r.body) > 128 || strings.Contains(string(r.body), "secret-model") {
			t.Errorf("%s: body %q too large or leaks file bytes", c.name, r.body)
		}
	}
	// An IPv4-mapped remote matches its IPv4 requester; a zone is ignored.
	for _, remote := range []string{"::ffff:127.0.0.1", "fe80::1%eth0", "fe80::1"} {
		if r := e.get("GET", "job-v6", "0", "s3cret", remote); r.code != 200 {
			t.Errorf("remote %s: got %d %q", remote, r.code, r.body)
		}
	}
	if r := e.get("GET", "job-lan", "0", "s3cret", "::ffff:127.0.0.1"); r.code != 403 {
		t.Errorf("mapped foreign remote: %d", r.code)
	}
	// Control: the valid request serves the whole file, HEAD the same headers.
	r := e.get("GET", "job-a", "0", "s3cret", "127.0.0.1")
	if r.code != 200 || string(r.body) != string(file) || r.hdr.Get("Content-Length") != strconv.Itoa(len(file)) {
		t.Fatalf("valid GET: %d len %d hdr %v", r.code, len(r.body), r.hdr)
	}
	h := e.get("HEAD", "job-a", "0", "s3cret", "127.0.0.1")
	if h.code != 200 || len(h.body) != 0 || h.hdr.Get("Content-Length") != strconv.Itoa(len(file)) {
		t.Fatalf("HEAD: %d len %d hdr %v", h.code, len(h.body), h.hdr)
	}
	// The clock decides expiry.
	later := now.Add(2 * time.Hour)
	e.clock.Store(&later)
	if r := e.get("GET", "job-a", "0", "s3cret", "127.0.0.1"); r.code != 410 {
		t.Fatalf("after expiry: %d", r.code)
	}
}

func TestServeRangeResume(t *testing.T) {
	file := make([]byte, 4096)
	for i := range file {
		file[i] = byte(i * 7)
	}
	e := newServeEnv(t, file)
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	r := e.get("GET", "j", "0", "k", "127.0.0.1", "Range", "bytes=1000-")
	if r.code != 206 || r.hdr.Get("Content-Range") != "bytes 1000-4095/4096" || r.hdr.Get("Content-Length") != "3096" || string(r.body) != string(file[1000:]) {
		t.Fatalf("open range: %d %v len %d", r.code, r.hdr, len(r.body))
	}
	r = e.get("GET", "j", "0", "k", "127.0.0.1", "Range", "bytes=10-19")
	if r.code != 206 || r.hdr.Get("Content-Range") != "bytes 10-19/4096" || string(r.body) != string(file[10:20]) {
		t.Fatalf("closed range: %d %v", r.code, r.hdr)
	}
	r = e.get("GET", "j", "0", "k", "127.0.0.1", "Range", "bytes=4090-99999")
	if r.code != 206 || string(r.body) != string(file[4090:]) {
		t.Fatalf("clamped range: %d", r.code)
	}
	if r = e.get("GET", "j", "0", "k", "127.0.0.1", "Range", "bytes=4096-"); r.code != 416 {
		t.Fatalf("past end: %d", r.code)
	}
	if r = e.get("GET", "j", "0", "k", "127.0.0.1", "Range", "bytes=0-1,5-6"); r.code != 200 || len(r.body) != 4096 {
		t.Fatalf("multi range: %d", r.code)
	}
}

func TestServeRefusesChangedFile(t *testing.T) {
	file := []byte("0123456789abcdef")
	e := newServeEnv(t, file)
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	p := filepath.Join(e.mod, "chat", "m", "f0.gguf")
	if err := os.WriteFile(p, []byte("FEDCBA9876543210"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r := e.get("GET", "j", "0", "k", "127.0.0.1")
	if r.code != 409 || code(t, r) != "copy.source_changed" || strings.Contains(string(r.body), "FEDCBA") {
		t.Fatalf("got %d %q", r.code, r.body)
	}
	// Different size is refused too, as is a missing file.
	if err := os.WriteFile(p, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r = e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 409 {
		t.Fatalf("size change: %d", r.code)
	}
	_ = os.Remove(p)
	if r = e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 409 {
		t.Fatalf("missing: %d", r.code)
	}
}

func TestServeRefusesSymlinkedFile(t *testing.T) {
	file := []byte("0123456789abcdef")
	e := newServeEnv(t, file)
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	p := filepath.Join(e.mod, "chat", "m", "f0.gguf")
	other := filepath.Join(e.mod, "chat", "m", "real.bin")
	if err := os.Rename(p, other); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, p); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if r := e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 409 {
		t.Fatalf("symlink served: %d", r.code)
	}
}

func TestServeUsesManifestHashWithoutRehash(t *testing.T) {
	file := []byte(strings.Repeat("x", 2048))
	e := newServeEnv(t, file)
	var hashes atomic.Int32
	e.s.opts.hooks.onRehash = func(string) { hashes.Add(1) }
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	for range 3 {
		if r := e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 200 {
			t.Fatalf("got %d", r.code)
		}
	}
	if hashes.Load() != 0 {
		t.Fatalf("unchanged file hashed %d times", hashes.Load())
	}
	// Same content, new mtime: hashed once, then memoized.
	p := filepath.Join(e.mod, "chat", "m", "f0.gguf")
	if err := os.Chtimes(p, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if r := e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 200 {
			t.Fatalf("after touch: %d", r.code)
		}
	}
	if hashes.Load() != 1 {
		t.Fatalf("touched file hashed %d times, want 1", hashes.Load())
	}
	ok, err := e.s.fileMatches(catalogEntry{
		ID: "pk1", Kind: "model", Category: "chat", Name: "m",
		Files: []catalogFile{{RelPath: "f0.gguf", Size: 2048, SHA256: hexSum(file)}},
	}, e.files[0])
	if !ok || err != nil {
		t.Fatalf("fileMatches: %v %v", ok, err)
	}
}

func TestServeAbortsWhenGrantRemoved(t *testing.T) {
	file := make([]byte, 8<<20)
	e := newServeEnv(t, file)
	e.s.limiter = newRateLimiter(8, time.Now, time.Sleep) // ~1 MB/s after the burst
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	srv := httptest.NewServer(e.s.handler())
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/v1/copies/j/files/0", nil)
	req.Header.Set("Authorization", "Bearer k")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, 64<<10)
	if _, err := io.ReadFull(res.Body, buf); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err = io.Copy(io.Discard, res.Body)
	}()
	e.apply() // the grant leaves the document
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("response kept flowing after the grant was removed")
	}
	if err == nil {
		t.Fatal("body ended cleanly; want an aborted response")
	}
	if r := e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 404 {
		t.Fatalf("removed grant: %d", r.code)
	}
}

func TestServeManifestReadErrorIsNotSourceChanged(t *testing.T) {
	e := newServeEnv(t, []byte("abc"))
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	mp := filepath.Join(e.mod, catalogDirName, "pk1.json")
	if err := os.WriteFile(mp, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 500 || code(t, r) != "copy.io_failed" {
		t.Fatalf("unreadable manifest: %d %q", r.code, r.body)
	}
	if err := os.Remove(mp); err != nil {
		t.Fatal(err)
	}
	if r := e.get("GET", "j", "0", "k", "127.0.0.1"); r.code != 409 || code(t, r) != "copy.source_changed" {
		t.Fatalf("missing manifest: %d %q", r.code, r.body)
	}
}

func TestServeConcurrentMissesHashOnce(t *testing.T) {
	file := []byte(strings.Repeat("y", 4096))
	e := newServeEnv(t, file)
	var hashes atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	e.s.opts.hooks.onRehash = func(string) {
		hashes.Add(1)
		started <- struct{}{}
		<-release
	}
	e.apply(e.grant("j", "k", (*e.clock.Load()).Add(time.Hour), "127.0.0.1"))
	p := filepath.Join(e.mod, "chat", "m", "f0.gguf")
	if err := os.Chtimes(p, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = e.get("GET", "j", "0", "k", "127.0.0.1").code
		}()
	}
	<-started
	time.Sleep(150 * time.Millisecond) // let the second request join the running hash
	close(release)
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 || hashes.Load() != 1 {
		t.Fatalf("codes %v, hashes %d; want 200,200 and one hash", codes, hashes.Load())
	}
}

// TestServeGrantChangesDoNotDeadlockWithHashMisses runs Apply with changing
// grants against requests that keep missing the hash memo; a lock-order
// inversion between Server.mu and hashMu hangs it.
func TestServeGrantChangesDoNotDeadlockWithHashMisses(t *testing.T) {
	e := newServeEnv(t, []byte(strings.Repeat("z", 4096)))
	p := filepath.Join(e.mod, "chat", "m", "f0.gguf")
	exp := (*e.clock.Load()).Add(time.Hour)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // grant churn
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				e.apply(e.grant("j", "k", exp, "127.0.0.1"))
			} else {
				e.apply()
			}
		}
	}()
	go func() { // cache misses: a new mtime every round
		defer wg.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			mt := time.Now().Add(time.Duration(i) * time.Second)
			_ = os.Chtimes(p, mt, mt)
			func() {
				defer func() { _ = recover() }() // a removed grant aborts the handler
				e.get("GET", "j", "0", "k", "127.0.0.1")
			}()
		}
	}()
	time.Sleep(1500 * time.Millisecond)
	close(stop)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock between Apply and hash cache misses")
	}
}

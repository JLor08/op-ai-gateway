// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testSecret = "s3cret"

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return nil
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func newInstaller(t *testing.T, budget time.Duration, tlsCfg func(string) *tls.Config) (*Installer, string) {
	t.Helper()
	dir := t.TempDir()
	in, err := New(Options{ModelsDir: dir, RetryBudget: budget, TLSConfig: tlsCfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	in.opts.Now = clk.now
	in.sleep = clk.sleep
	return in, dir
}

func hostPort(t *testing.T, u string) (string, int) {
	t.Helper()
	h, p, err := net.SplitHostPort(strings.TrimPrefix(strings.TrimPrefix(u, "http://"), "https://"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

func jobFor(t *testing.T, srvURL string, tlsOn bool, serverName string, data []byte) transfer.CopyJob {
	h, p := hostPort(t, srvURL)
	return transfer.CopyJob{
		JobID: "job-1",
		Package: transfer.PackageSpec{
			ID: "pkg", Kind: pkgfmt.KindModel, Category: "chat", Name: "m",
			Files: []transfer.FileSpec{{RelPath: "sub/a.gguf", Size: int64(len(data)), SHA256: sha(data)}},
		},
		Source: transfer.SourceEndpoint{Host: h, Port: p, TLS: tlsOn, ServerName: serverName},
		Secret: testSecret,
	}
}

// serve answers like the storage listener: Bearer check, optional Range.
func serve(data []byte, honorRange bool, ranges *[]string, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rg := r.Header.Get("Range")
		if mu != nil {
			mu.Lock()
			*ranges = append(*ranges, rg)
			mu.Unlock()
		}
		if rg != "" && honorRange {
			n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[n:])
			return
		}
		_, _ = w.Write(data)
	}
}

func readStaged(t *testing.T, dir, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(dir + "/" + rel)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const stagedA = ".staging/job-1/files/0"

func codeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestPullResumesWithRange(t *testing.T) {
	data := []byte(strings.Repeat("0123456789", 100))
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(serve(data, true, &ranges, &mu))
	defer srv.Close()
	in, dir := newInstaller(t, time.Minute, nil)
	j, err := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	if err != nil {
		t.Fatal(err)
	}
	half := len(data) / 2
	if err := j.root.MkdirAll(".staging/job-1/files", 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := resumable.OpenIn(j.root, stagedA)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(data[:half])
	if err := f.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if err := j.pull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0] != "bytes="+strconv.Itoa(half)+"-" {
		t.Fatalf("ranges = %v", ranges)
	}
	if string(readStaged(t, dir, stagedA)) != string(data) {
		t.Fatal("staged content differs")
	}
	if p := j.Report(); p.BytesDone != int64(len(data)) || p.File != "sub/a.gguf" || p.Phase != "transferring" {
		t.Fatalf("progress = %+v", p)
	}
}

func TestPullRetriesUntilGrantKnown(t *testing.T) {
	data := []byte("hello world")
	var calls atomic.Int32
	ok := serve(data, true, nil, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 3 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"copy.grant_unknown"}`))
			return
		}
		ok(w, r)
	}))
	defer srv.Close()
	in, _ := newInstaller(t, 5*time.Minute, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	if err := j.pull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestPullGivesUpAfterBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"copy.grant_unknown"}`))
	}))
	defer srv.Close()
	in, _ := newInstaller(t, 50*time.Millisecond, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", []byte("x")))
	if err := j.pull(context.Background()); codeOf(err) != CodeSourceUnreach {
		t.Fatalf("err = %v", err)
	}
}

func TestPullRestartsOn200ToRange(t *testing.T) {
	data := []byte(strings.Repeat("abcdef", 50))
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(serve(data, false, &ranges, &mu))
	defer srv.Close()
	in, dir := newInstaller(t, time.Minute, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	_ = j.root.MkdirAll(".staging/job-1/files", 0o700)
	f, _ := resumable.OpenIn(j.root, stagedA)
	_, _ = f.Write(data[:100])
	_ = f.Checkpoint()
	_ = f.Close()
	if err := j.pull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0] != "bytes=100-" {
		t.Fatalf("ranges = %v", ranges)
	}
	if string(readStaged(t, dir, stagedA)) != string(data) {
		t.Fatal("staged content differs")
	}
}

func TestPullHashMismatchDeletesFile(t *testing.T) {
	data := []byte("the real bytes")
	srv := httptest.NewServer(serve([]byte("the fake bytes"), true, nil, nil))
	defer srv.Close()
	in, dir := newInstaller(t, time.Minute, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	err := j.pull(context.Background())
	if codeOf(err) != CodeHashMismatch {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(dir + "/" + stagedA); !os.IsNotExist(serr) {
		t.Fatalf("staged file still there: %v", serr)
	}
}

func TestPullSizeMismatch(t *testing.T) {
	srv := httptest.NewServer(serve([]byte("far too many bytes"), true, nil, nil))
	defer srv.Close()
	in, _ := newInstaller(t, time.Minute, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", []byte("short")))
	if err := j.pull(context.Background()); codeOf(err) != CodeSizeMismatch {
		t.Fatalf("err = %v", err)
	}
}

func TestPullStatusMapping(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{401, `{"code":"copy.unauthorized"}`, CodeRefused},
		{403, `{"code":"copy.source_refused"}`, CodeRefused},
		{410, `{"code":"copy.grant_expired"}`, CodeGrantExpired},
		{409, `{"code":"copy.source_changed"}`, CodeSourceChanged},
		{416, `{"code":"copy.range_invalid"}`, CodeSourceChanged},
		{404, `{"code":"copy.file_unknown"}`, CodeRefused},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		in, _ := newInstaller(t, time.Minute, nil)
		j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", []byte("x")))
		if err := j.pull(context.Background()); codeOf(err) != tc.want {
			t.Errorf("status %d: err = %v, want %s", tc.status, err, tc.want)
		}
		srv.Close()
	}
}

func TestPull5xxIsRetried(t *testing.T) {
	data := []byte("data")
	var calls atomic.Int32
	ok := serve(data, true, nil, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"code":"copy.io_failed"}`))
			return
		}
		ok(w, r)
	}))
	defer srv.Close()
	in, _ := newInstaller(t, time.Minute, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	if err := j.pull(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPullRefusesPlaintextLAN(t *testing.T) {
	var dialed atomic.Bool
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			dialed.Store(true)
			_ = c.Close()
		}
	}()
	in, _ := newInstaller(t, time.Minute, nil)
	spec := jobFor(t, "http://"+ln.Addr().String(), false, "", []byte("x"))
	spec.Source.Host = "192.168.1.5"
	j, _ := in.newCopyJob(spec)
	if err := j.pull(context.Background()); codeOf(err) != CodePlaintextRefused {
		t.Fatalf("err = %v", err)
	}
	if dialed.Load() {
		t.Fatal("dialed")
	}
	for host, want := range map[string]bool{"100.64.0.7": true, "100.127.255.1": true, "100.128.0.1": false, "127.0.0.1": true, "::1": true, "10.0.0.1": false, "storage.lan": false} {
		if plaintextAllowed(host) != want {
			t.Errorf("plaintextAllowed(%s) != %v", host, want)
		}
	}
}

func TestPullNeedsSecret(t *testing.T) {
	in, _ := newInstaller(t, time.Minute, nil)
	spec := jobFor(t, "http://127.0.0.1:1", false, "", []byte("x"))
	spec.Secret = ""
	j, _ := in.newCopyJob(spec)
	if j.Runnable() {
		t.Fatal("runnable without secret")
	}
	if err := j.pull(context.Background()); codeOf(err) != CodeSecretMissing {
		t.Fatalf("err = %v", err)
	}
}

func testCA(t *testing.T) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "storage.test"}, DNSNames: []string{"storage.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return pool, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

func TestPullVerifiesServerName(t *testing.T) {
	pool, leaf := testCA(t)
	data := []byte("tls payload")
	srv := httptest.NewUnstartedServer(serve(data, true, nil, nil))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	srv.StartTLS()
	defer srv.Close()
	cfg := func(name string) *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12}
	}

	in, _ := newInstaller(t, time.Minute, cfg)
	bad, _ := in.newCopyJob(jobFor(t, srv.URL, true, "other.test", data))
	if err := bad.pull(context.Background()); codeOf(err) != CodeTLSFailed {
		t.Fatalf("other.test: err = %v", err)
	}
	good, _ := in.newCopyJob(jobFor(t, srv.URL, true, "storage.test", data))
	if err := good.pull(context.Background()); err != nil {
		t.Fatalf("storage.test: %v", err)
	}
}

func TestNewCopyJobValidation(t *testing.T) {
	in, _ := newInstaller(t, time.Minute, nil)
	spec := jobFor(t, "http://127.0.0.1:1", false, "", []byte("x"))
	spec.Package.Files[0].RelPath = "../escape"
	if _, err := in.newCopyJob(spec); codeOf(err) != CodeInvalidJob {
		t.Fatalf("err = %v", err)
	}
	spec = jobFor(t, "http://127.0.0.1:1", false, "", []byte("x"))
	spec.Package.Kind = pkgfmt.KindBinary
	if _, err := in.newCopyJob(spec); codeOf(err) != CodeKindNotConfigured {
		t.Fatalf("err = %v", err)
	}
}

func TestPullBinaryStagesArchive(t *testing.T) {
	data := []byte("zip bytes")
	srv := httptest.NewServer(serve(data, true, nil, nil))
	defer srv.Close()
	dir := t.TempDir()
	in, err := New(Options{BinariesDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	spec := jobFor(t, srv.URL, false, "", data)
	spec.Package.Kind = pkgfmt.KindBinary
	spec.Package.ArchiveFormat = pkgfmt.FormatTarGz
	j, err := in.newCopyJob(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.pull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if string(readStaged(t, dir, ".staging/job-1/archive.tar.gz")) != string(data) {
		t.Fatal("archive content differs")
	}
}

// stall flushes headers (and optionally some body) and then blocks until the
// client gives up.
func stall(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	w.WriteHeader(status)
	_, _ = w.Write(body)
	w.(http.Flusher).Flush()
	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}
}

func TestPullCollidingCheckpointNamesStayIsolated(t *testing.T) {
	a := []byte(strings.Repeat("A", 1000))
	b := []byte("0123456789")
	datas := [][]byte{a, b}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		serve(datas[i], true, nil, nil)(w, r)
	}))
	defer srv.Close()
	in, dir := newInstaller(t, time.Minute, nil)
	spec := jobFor(t, srv.URL, false, "", a)
	spec.Package.Files = []transfer.FileSpec{
		{RelPath: "a", Size: int64(len(a)), SHA256: sha(a)},
		{RelPath: "a.state", Size: int64(len(b)), SHA256: sha(b)},
	}
	j, err := in.newCopyJob(spec)
	if err != nil {
		t.Fatal(err)
	}
	// Interrupted: half of file 0 staged and checkpointed.
	_ = j.root.MkdirAll(".staging/job-1/files", 0o700)
	f, _ := resumable.OpenIn(j.root, j.stagedRel(0))
	_, _ = f.Write(a[:400])
	_ = f.Checkpoint()
	_ = f.Close()
	for round := 0; round < 2; round++ { // second round is a resume
		if err := j.pull(context.Background()); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		for i, sf := range j.stagedFiles() {
			if got := sha(readStaged(t, dir, sf.Staged)); got != spec.Package.Files[i].SHA256 {
				t.Fatalf("round %d file %d (%s) hash %s", round, i, sf.RelPath, got)
			}
		}
	}
}

func TestNewCopyJobRefusesBadManifest(t *testing.T) {
	in, _ := newInstaller(t, time.Minute, nil)
	base := jobFor(t, "http://127.0.0.1:9", false, "", []byte("x"))
	mut := map[string]func(*transfer.CopyJob){
		"duplicate case-folded": func(c *transfer.CopyJob) {
			c.Package.Files = append(c.Package.Files, transfer.FileSpec{RelPath: "SUB/A.gguf", Size: 1, SHA256: sha([]byte("x"))})
		},
		"uppercase sha": func(c *transfer.CopyJob) { c.Package.Files[0].SHA256 = strings.ToUpper(c.Package.Files[0].SHA256) },
		"short sha":     func(c *transfer.CopyJob) { c.Package.Files[0].SHA256 = "abc" },
		"port 0":        func(c *transfer.CopyJob) { c.Source.Port = 0 },
		"port 70000":    func(c *transfer.CopyJob) { c.Source.Port = 70000 },
	}
	for name, m := range mut {
		spec := base
		spec.Package.Files = append([]transfer.FileSpec(nil), base.Package.Files...)
		m(&spec)
		if _, err := in.newCopyJob(spec); codeOf(err) != CodeInvalidJob {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestPullRefusesRedirect(t *testing.T) {
	var second atomic.Int32
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/x", http.StatusFound)
	}))
	defer srv.Close()
	in, _ := newInstaller(t, time.Minute, nil)
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", []byte("x")))
	if err := j.pull(context.Background()); codeOf(err) != CodeRefused {
		t.Fatalf("err = %v", err)
	}
	if second.Load() != 0 || leaked.Load() {
		t.Fatalf("redirect followed: hits=%d leaked=%v", second.Load(), leaked.Load())
	}
}

func TestPullErrorBodyStallIsBoundedAndRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stall(w, r, http.StatusNotFound, []byte(`{"code":"copy.grant_`))
	}))
	defer srv.Close()
	in, _ := newInstaller(t, 50*time.Millisecond, nil)
	in.watchdog = 100 * time.Millisecond
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", []byte("x")))
	start := time.Now()
	err := j.pull(context.Background())
	if codeOf(err) != CodeSourceUnreach || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
}

func TestPullBodyWatchdogResumes(t *testing.T) {
	data := []byte(strings.Repeat("xyz", 100))
	var calls atomic.Int32
	ok := serve(data, true, nil, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			stall(w, r, http.StatusOK, data[:120])
			return
		}
		ok(w, r)
	}))
	defer srv.Close()
	in, _ := newInstaller(t, time.Minute, nil)
	in.watchdog = 100 * time.Millisecond
	j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	if err := j.pull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestPullRejectsBadContentRange(t *testing.T) {
	data := []byte(strings.Repeat("q", 100))
	for name, tc := range map[string]struct{ header, want string }{
		"wrong start": {"bytes 0-99/100", CodeBadResponse},
		"wrong total": {"bytes 50-99/200", CodeSourceChanged},
		"wrong end":   {"bytes 50-60/100", CodeSourceChanged},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", tc.header)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[50:])
		}))
		in, _ := newInstaller(t, time.Minute, nil)
		j, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
		_ = j.root.MkdirAll(".staging/job-1/files", 0o700)
		f, _ := resumable.OpenIn(j.root, stagedA)
		_, _ = f.Write(data[:50])
		_ = f.Checkpoint()
		_ = f.Close()
		if err := j.pull(context.Background()); codeOf(err) != tc.want {
			t.Errorf("%s: err = %v", name, err)
		}
		srv.Close()
	}
}

func TestPullTLSNeedsServerName(t *testing.T) {
	in, _ := newInstaller(t, time.Minute, func(string) *tls.Config { return &tls.Config{MinVersion: tls.VersionTLS12} })
	j, _ := in.newCopyJob(jobFor(t, "https://127.0.0.1:9", true, "", []byte("x")))
	if err := j.pull(context.Background()); codeOf(err) != CodeInvalidJob {
		t.Fatalf("err = %v", err)
	}
}

// TestPullRechecksChangedSource: a source that changes while the job runs is
// subject to the same gates as the admitted one; a switch to a plaintext LAN
// address is refused without dialing it.
func TestPullRechecksChangedSource(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte(strings.Repeat("abc", 200))
	src.set("job-1", data)
	src.hold("job-1")
	in, _ := newInstaller(t, time.Minute, nil)
	j, err := in.newCopyJob(jobFor(t, srv.URL, false, "", data))
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- j.pull(context.Background()) }()
	waitFor(t, "half staged", func() bool { return j.Report().BytesDone == int64(len(data)/2) })
	_, p := hostPort(t, srv.URL)
	j.setSource(transfer.SourceEndpoint{Host: "192.168.1.5", Port: p})
	srv.CloseClientConnections()
	if err := <-res; codeOf(err) != CodePlaintextRefused {
		t.Fatalf("err = %v, want %s", err, CodePlaintextRefused)
	}
	if got := src.seenRanges(); len(got) != 1 {
		t.Fatalf("requests = %q, want only the first", got)
	}
	// A TLS source without a server name is refused the same way.
	j2, _ := in.newCopyJob(jobFor(t, srv.URL, false, "", []byte("x")))
	j2.setSource(transfer.SourceEndpoint{Host: "127.0.0.1", Port: p, TLS: true})
	if err := j2.pull(context.Background()); codeOf(err) != CodeInvalidJob {
		t.Fatalf("TLS without server name: err = %v", err)
	}
}

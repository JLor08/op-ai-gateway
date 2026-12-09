// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const gib = int64(1) << 30

// fakeSource answers like the storage listener: /v1/copies/<job>/files/<i>,
// Bearer check, Range resume. A held job's first range-less request sends half
// of the file and then waits for release (or the client going away).
type fakeSource struct {
	mu     sync.Mutex
	data   map[string][][]byte
	held   map[string]chan struct{}
	ranges []string // Range header of every data request ("" = none)
}

func newFakeSource(t *testing.T) (*fakeSource, *httptest.Server) {
	t.Helper()
	fs := &fakeSource{data: map[string][][]byte{}, held: map[string]chan struct{}{}}
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	return fs, srv
}

func (fs *fakeSource) set(job string, files ...[]byte) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.data[job] = files
}

// hold makes job's next range-less request stall after half its body; the
// returned func releases it.
func (fs *fakeSource) hold(job string) func() {
	ch := make(chan struct{})
	fs.mu.Lock()
	fs.held[job] = ch
	fs.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func (fs *fakeSource) seenRanges() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.ranges...)
}

func (fs *fakeSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testSecret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/copies/"), "/")
	if len(parts) != 3 || parts[1] != "files" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	idx, _ := strconv.Atoi(parts[2])
	rg := r.Header.Get("Range")
	fs.mu.Lock()
	files := fs.data[parts[0]]
	held := fs.held[parts[0]]
	fs.ranges = append(fs.ranges, rg)
	fs.mu.Unlock()
	if idx < 0 || idx >= len(files) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data := files[idx]
	if rg != "" {
		n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(data)-1, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[n:])
		return
	}
	if held != nil {
		half := len(data) / 2
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data[:half])
		w.(http.Flusher).Flush()
		select {
		case <-held:
			_, _ = w.Write(data[half:])
		case <-r.Context().Done():
		}
		return
	}
	_, _ = w.Write(data)
}

type testDirs struct{ bin, mod string }

func newLifecycle(t *testing.T, opts Options) (*Installer, testDirs) {
	t.Helper()
	base := t.TempDir()
	d := testDirs{bin: filepath.Join(base, "bin"), mod: filepath.Join(base, "models")}
	if opts.BinariesDir == "" {
		opts.BinariesDir = d.bin
	}
	if opts.ModelsDir == "" {
		opts.ModelsDir = d.mod
	}
	d.bin, d.mod = opts.BinariesDir, opts.ModelsDir
	in, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	return in, d
}

type tfile struct {
	rel  string
	data []byte
}

func modelCopy(t *testing.T, srv *httptest.Server, id, name string, files ...tfile) transfer.CopyJob {
	t.Helper()
	h, p := hostPort(t, srv.URL)
	specs := make([]transfer.FileSpec, len(files))
	for i, f := range files {
		specs[i] = transfer.FileSpec{RelPath: f.rel, Size: int64(len(f.data)), SHA256: sha(f.data)}
	}
	return transfer.CopyJob{
		JobID:   id,
		Package: transfer.PackageSpec{ID: "pkg-" + id, Kind: pkgfmt.KindModel, Category: "chat", Name: name, Files: specs},
		Source:  transfer.SourceEndpoint{Host: h, Port: p},
		Secret:  testSecret,
	}
}

func docOf(copies ...transfer.CopyJob) transfer.Document {
	return transfer.Document{ETag: "e", Target: &transfer.TargetSection{Copies: copies}}
}

func jobReport(in *Installer, id string) (transfer.JobReport, bool) {
	for _, r := range in.Report().Jobs {
		if r.JobID == id {
			return r, true
		}
	}
	return transfer.JobReport{}, false
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitPhase(t *testing.T, in *Installer, id, phase string) transfer.JobReport {
	t.Helper()
	var r transfer.JobReport
	waitFor(t, id+" "+phase, func() bool {
		var ok bool
		r, ok = jobReport(in, id)
		return ok && r.Phase == phase
	})
	return r
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestModelCopyRenamesFiles(t *testing.T) {
	src, srv := newFakeSource(t)
	a, b := []byte(strings.Repeat("a", 5000)), []byte(`{"k":1}`)
	src.set("job-1", a, b)
	in, d := newLifecycle(t, Options{})
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"a.gguf", a}, tfile{"sub/b.json", b})))
	r := waitPhase(t, in, "job-1", transfer.PhaseDone)

	final := filepath.Join(d.mod, "chat", "qwen3")
	if r.Result == nil || r.Result.Path != final || len(r.Result.Files) != 2 {
		t.Fatalf("result = %+v", r.Result)
	}
	if r.BytesDone != int64(len(a)+len(b)) || r.BytesTotal != r.BytesDone {
		t.Fatalf("bytes = %d/%d", r.BytesDone, r.BytesTotal)
	}
	for _, f := range []tfile{{"a.gguf", a}, {"sub/b.json", b}} {
		got, err := os.ReadFile(filepath.Join(final, filepath.FromSlash(f.rel)))
		if err != nil || !bytes.Equal(got, f.data) {
			t.Fatalf("%s: %v", f.rel, err)
		}
	}
	// Only the manifest's files land: no checkpoint or index-named file.
	var names []string
	_ = filepath.WalkDir(final, func(p string, de os.DirEntry, _ error) error {
		if !de.IsDir() {
			rel, _ := filepath.Rel(final, p)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	if strings.Join(names, ",") != "a.gguf,sub/b.json" {
		t.Fatalf("final tree = %v", names)
	}
	if exists(filepath.Join(d.mod, ".staging", "job-1")) {
		t.Fatal("staging left behind")
	}
	// The outcome is repeated until the job leaves the document.
	if r2, _ := jobReport(in, "job-1"); r2.Phase != transfer.PhaseDone {
		t.Fatalf("outcome not repeated: %+v", r2)
	}
	in.Apply(docOf())
	if len(in.Report().Jobs) != 0 {
		t.Fatal("job still reported after it left the document")
	}
	if !exists(filepath.Join(final, "a.gguf")) {
		t.Fatal("leaving the document removed an installed package")
	}
}

// tarGz builds a tar.gz with an executable, a directory and a library.
func tarGz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, mode int64, typ byte, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Typeflag: typ, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	add("llama-server", 0o755, tar.TypeReg, []byte("#!/bin/sh\necho llama\n"))
	add("lib/", 0o755, tar.TypeDir, nil)
	add("lib/libggml.so", 0o644, tar.TypeReg, []byte(strings.Repeat("L", 3000)))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func binaryCopy(t *testing.T, srv *httptest.Server, id string, archive []byte) transfer.CopyJob {
	t.Helper()
	return binaryCopyOf(t, srv, id, archive, pkgfmt.FormatTarGz)
}

// binaryCopyOf is binaryCopy for an archive of the given format.
func binaryCopyOf(t *testing.T, srv *httptest.Server, id string, archive []byte, format string) transfer.CopyJob {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a."+format)
	if err := os.WriteFile(p, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := pkgfmt.Inspect(p, format, pkgfmt.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(l.Entries)
	h, port := hostPort(t, srv.URL)
	return transfer.CopyJob{
		JobID: id,
		Package: transfer.PackageSpec{
			ID: "pkg-" + id, Kind: pkgfmt.KindBinary, Name: "llama.cpp", Version: "b6100", ArchiveFormat: format,
			Files: []transfer.FileSpec{{RelPath: "llama.cpp-b6100." + format, Size: int64(len(archive)), SHA256: sha(archive)}},
		},
		Entries:       raw,
		UnpackedBytes: l.UnpackedBytes,
		Source:        transfer.SourceEndpoint{Host: h, Port: port},
		Secret:        testSecret,
	}
}

func TestBinaryCopyExtractsAndRenames(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-b", archive)
	led := newFakeLedger()
	in, d := newLifecycle(t, Options{Ledger: led})
	in.Apply(docOf(binaryCopy(t, srv, "job-b", archive)))
	r := waitPhase(t, in, "job-b", transfer.PhaseDone)

	final := filepath.Join(d.bin, "llama.cpp", "b6100")
	if r.Result == nil || r.Result.Path != final {
		t.Fatalf("result = %+v", r.Result)
	}
	if len(r.Result.Files) != 2 {
		t.Fatalf("result files = %+v", r.Result.Files)
	}
	fi, err := os.Stat(filepath.Join(final, "llama-server"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("exec bit lost: %v", fi.Mode())
	}
	if !exists(filepath.Join(final, "lib", "libggml.so")) {
		t.Fatal("library missing")
	}
	entries, _ := os.ReadDir(final)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tar.gz") {
			t.Fatal("archive landed in the final tree")
		}
	}
	if exists(filepath.Join(d.bin, ".staging", "job-b")) {
		t.Fatal("staging (with the archive) left behind")
	}
	recs := led.Records()
	if len(recs) != 1 || led.Pending("job-b") {
		t.Fatalf("records = %d (pending %v)", len(recs), led.Pending("job-b"))
	}
	rec := recs[0]
	wantDigest := pkgfmt.PackageDigest([]pkgfmt.FileDigest{{RelPath: "llama.cpp-b6100.tar.gz", SHA256: sha(archive)}})
	if rec.Digest != wantDigest || rec.Path != final || rec.Kind != pkgfmt.KindBinary || rec.Version != "b6100" || len(rec.Files) != 2 || rec.JobID != "job-b" {
		t.Fatalf("record = %+v", rec)
	}
	var exec bool
	for _, f := range rec.Files {
		if f.RelPath == "llama-server" {
			exec = f.Executable
		}
	}
	if !exec {
		t.Fatal("record lost the executable flag")
	}
}

func TestCopyRefusesHashMismatchNothingInstalled(t *testing.T) {
	src, srv := newFakeSource(t)
	good, bad := []byte("the real model"), []byte("a tampered one")
	src.set("job-1", bad)
	in, d := newLifecycle(t, Options{})
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", good})))
	r := waitPhase(t, in, "job-1", transfer.PhaseFailed)
	if r.ErrorCode != CodeHashMismatch || r.ErrorMessage == "" {
		t.Fatalf("report = %+v", r)
	}
	if exists(filepath.Join(d.mod, "chat")) {
		t.Fatal("something appeared outside .staging")
	}
	if exists(filepath.Join(d.mod, ".staging", "job-1")) {
		t.Fatal("staging of a failed job left behind")
	}
}

func TestInstallRefusesExistingFinalPath(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-1", data)
	src.set("job-2", data)
	in, d := newLifecycle(t, Options{})
	foreign := filepath.Join(d.mod, "chat", "qwen3", "foreign.txt")
	if err := os.MkdirAll(filepath.Dir(foreign), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Present at admission: refused before anything is written.
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})))
	r := waitPhase(t, in, "job-1", transfer.PhaseFailed)
	if r.ErrorCode != CodeTargetExists {
		t.Fatalf("report = %+v", r)
	}
	if got, _ := os.ReadFile(foreign); string(got) != "mine" {
		t.Fatal("foreign file touched")
	}
	if exists(filepath.Join(d.mod, ".staging", "job-1")) || len(src.seenRanges()) != 0 {
		t.Fatal("a refused job wrote or dialled")
	}

	// Appearing while the job pulls: re-checked right before the rename.
	release := src.hold("job-2")
	in.Apply(docOf(modelCopy(t, srv, "job-2", "qwen4", tfile{"m.gguf", data})))
	waitFor(t, "job-2 transferring", func() bool {
		r, _ := jobReport(in, "job-2")
		return r.BytesDone > 0
	})
	late := filepath.Join(d.mod, "chat", "qwen4", "late.txt")
	if err := os.MkdirAll(filepath.Dir(late), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(late, []byte("late"), 0o600); err != nil {
		t.Fatal(err)
	}
	release()
	r = waitPhase(t, in, "job-2", transfer.PhaseFailed)
	if r.ErrorCode != CodeTargetExists {
		t.Fatalf("report = %+v", r)
	}
	entries, _ := os.ReadDir(filepath.Dir(late))
	if len(entries) != 1 {
		t.Fatalf("late final path changed: %v", entries)
	}
	if exists(filepath.Join(d.mod, ".staging", "job-2")) {
		t.Fatal("staging left behind")
	}
}

func TestReservationPreventsOvercommit(t *testing.T) {
	src, srv := newFakeSource(t)
	src.set("job-big", []byte("0123456789"))
	release := src.hold("job-big")
	defer release()
	free := func(string) (uint64, error) { return uint64(100 * gib), nil }
	vol := func(string) string { return "vol" }
	in, d := newLifecycle(t, Options{Free: free, VolumeOf: vol})

	big := modelCopy(t, srv, "job-big", "big", tfile{"m.gguf", []byte("0123456789")})
	big.Package.Files[0].Size = 60 * gib
	small := modelCopy(t, srv, "job-small", "small", tfile{"m.gguf", []byte("x")})
	small.Package.Files[0].Size = 39 * gib

	in.Apply(docOf(big))
	waitFor(t, "big transferring", func() bool {
		r, _ := jobReport(in, "job-big")
		return r.Phase == transfer.PhaseTransferring && r.BytesDone > 0
	})
	in.Apply(docOf(big, small))
	r := waitPhase(t, in, "job-small", transfer.PhaseFailed)
	if r.ErrorCode != CodeNoSpace {
		t.Fatalf("report = %+v", r)
	}
	if exists(filepath.Join(d.mod, ".staging", "job-small")) {
		t.Fatal("refused job wrote staging")
	}
	if r, _ := jobReport(in, "job-big"); r.Phase != transfer.PhaseTransferring {
		t.Fatalf("big job disturbed: %+v", r)
	}
}

func TestCancelRemovesStaging(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte(strings.Repeat("c", 4000))
	src.set("job-1", data)
	src.hold("job-1") // never released: the job is cancelled mid-file
	free := func(string) (uint64, error) { return uint64(10 * gib), nil }
	in, d := newLifecycle(t, Options{Free: free, VolumeOf: func(string) string { return "vol" }})
	job := modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})
	job.Package.Files[0].Size = 8 * gib // reserves most of the volume
	in.Apply(docOf(job))
	waitFor(t, "job-1 transferring", func() bool {
		r, _ := jobReport(in, "job-1")
		return r.BytesDone > 0
	})
	staging := filepath.Join(d.mod, ".staging", "job-1")
	if !exists(staging) {
		t.Fatal("no staging while transferring")
	}
	in.Apply(docOf())
	if len(in.Report().Jobs) != 0 {
		t.Fatal("cancelled job still reported")
	}
	waitFor(t, "staging removed", func() bool { return !exists(staging) })
	if exists(filepath.Join(d.mod, "chat")) {
		t.Fatal("cancelled job left something outside .staging")
	}
	// The reservation was released: another 8 GiB job is admitted.
	src.set("job-2", data)
	src.hold("job-2")
	next := modelCopy(t, srv, "job-2", "qwen4", tfile{"m.gguf", data})
	next.Package.Files[0].Size = 8 * gib
	waitFor(t, "reservation released", func() bool {
		in.Apply(docOf(next))
		r, _ := jobReport(in, "job-2")
		if r.Phase == transfer.PhaseFailed {
			in.Apply(docOf()) // still held: retry once the cleanup released it
			return false
		}
		return r.Phase == transfer.PhaseQueued || r.Phase == transfer.PhaseTransferring
	})
}

func TestQueuedBeyondLocalConcurrency(t *testing.T) {
	src, srv := newFakeSource(t)
	a, b := []byte(strings.Repeat("a", 2000)), []byte(strings.Repeat("b", 2000))
	src.set("job-1", a)
	src.set("job-2", b)
	release := src.hold("job-1")
	in, _ := newLifecycle(t, Options{MaxConcurrent: 1})
	if c := in.Caps(); c.MaxConcurrentTransfers != 1 || !c.BinariesDir || !c.ModelsDir {
		t.Fatalf("caps = %+v", c)
	}
	in.Apply(docOf(
		modelCopy(t, srv, "job-1", "one", tfile{"m.gguf", a}),
		modelCopy(t, srv, "job-2", "two", tfile{"m.gguf", b}),
	))
	waitFor(t, "job-1 transferring", func() bool {
		r, _ := jobReport(in, "job-1")
		return r.BytesDone > 0
	})
	time.Sleep(50 * time.Millisecond)
	if r, _ := jobReport(in, "job-2"); r.Phase != transfer.PhaseQueued || r.BytesDone != 0 {
		t.Fatalf("job-2 = %+v while job-1 runs", r)
	}
	release()
	waitPhase(t, in, "job-1", transfer.PhaseDone)
	waitPhase(t, in, "job-2", transfer.PhaseDone)
}

func TestRecordFailureRollsBack(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-1", data)
	for _, tc := range []struct {
		name string
		set  func(*fakeLedger)
	}{
		{"begin", func(l *fakeLedger) { l.beginErr = errors.New("ledger down") }},
		{"commit", func(l *fakeLedger) { l.commitErr = errors.New("ledger down") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			led := newFakeLedger()
			tc.set(led)
			in, d := newLifecycle(t, Options{Ledger: led})
			in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})))
			r := waitPhase(t, in, "job-1", transfer.PhaseFailed)
			if r.ErrorCode != CodeRecordFailed {
				t.Fatalf("report = %+v", r)
			}
			if exists(filepath.Join(d.mod, "chat", "qwen3")) || exists(filepath.Join(d.mod, "chat")) {
				t.Fatal("record failure left a final path (or its parent)")
			}
			if exists(filepath.Join(d.mod, ".staging", "job-1")) {
				t.Fatal("staging left behind")
			}
			if len(led.Records()) != 0 || led.Pending("job-1") {
				t.Fatal("a failed install left a ledger record")
			}
		})
	}
}

func TestCopyResumesAfterRestartWithRange(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte(strings.Repeat("0123456789", 300))
	src.set("job-1", data)
	src.hold("job-1") // the first run stalls after half the file
	in1, d := newLifecycle(t, Options{})
	job := modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})
	in1.Apply(docOf(job))
	half := int64(len(data) / 2)
	waitFor(t, "half staged", func() bool {
		r, _ := jobReport(in1, "job-1")
		return r.BytesDone == half
	})
	in1.Close() // checkpoints the staged half; staging stays

	if !exists(filepath.Join(d.mod, ".staging", "job-1")) {
		t.Fatal("Close removed the staging of a job still in the document")
	}
	in2, err := New(Options{BinariesDir: d.bin, ModelsDir: d.mod})
	if err != nil {
		t.Fatal(err)
	}
	defer in2.Close()
	in2.Apply(docOf(job))
	waitPhase(t, in2, "job-1", transfer.PhaseDone)

	var withRange []string
	for _, rg := range src.seenRanges() {
		if rg != "" {
			withRange = append(withRange, rg)
		}
	}
	if len(withRange) != 1 || withRange[0] != "bytes="+strconv.FormatInt(half, 10)+"-" {
		t.Fatalf("range requests = %v (all %q)", withRange, src.seenRanges())
	}
	got, err := os.ReadFile(filepath.Join(d.mod, "chat", "qwen3", "m.gguf"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("installed file differs: %v", err)
	}
}

// TestRunningCopyAdoptsChangedSource: the gateway derives the source path
// again on every document. A running copy whose source listener flipped from
// plaintext to TLS (its first leaf arrived) continues from the new endpoint,
// resuming the staged half with a range request, instead of retrying the old
// plaintext endpoint until copy.source_unreachable.
func TestRunningCopyAdoptsChangedSource(t *testing.T) {
	pool, leaf := testCA(t)
	data := []byte(strings.Repeat("0123456789", 300))
	plain, plainSrv := newFakeSource(t)
	plain.set("job-1", data)
	plain.hold("job-1") // the plaintext run stalls after half the file
	secure := &fakeSource{data: map[string][][]byte{}, held: map[string]chan struct{}{}}
	secure.set("job-1", data)
	tlsSrv := httptest.NewUnstartedServer(secure)
	tlsSrv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12}
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)
	in, d := newLifecycle(t, Options{TLSConfig: func(name string) *tls.Config {
		return &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12}
	}})
	in.sleep = func(ctx ctxDone, _ time.Duration) error { return ctxSleep(ctx, 5*time.Millisecond) }
	job := modelCopy(t, plainSrv, "job-1", "qwen3", tfile{"m.gguf", data})
	in.Apply(docOf(job))
	half := int64(len(data) / 2)
	waitFor(t, "half staged", func() bool {
		r, _ := jobReport(in, "job-1")
		return r.BytesDone == half
	})

	h, p := hostPort(t, tlsSrv.URL)
	moved := job
	moved.Source = transfer.SourceEndpoint{Host: h, Port: p, TLS: true, ServerName: "storage.test"}
	in.Apply(docOf(moved))
	plainSrv.CloseClientConnections() // the plaintext connection drops
	waitPhase(t, in, "job-1", transfer.PhaseDone)

	if got := secure.seenRanges(); len(got) != 1 || got[0] != "bytes="+strconv.FormatInt(half, 10)+"-" {
		t.Fatalf("TLS endpoint requests = %q, want one range request from the staged offset", got)
	}
	if got := plain.seenRanges(); len(got) != 1 || got[0] != "" {
		t.Fatalf("plaintext endpoint requests = %q, want only the first range-less one", got)
	}
	got, err := os.ReadFile(filepath.Join(d.mod, "chat", "qwen3", "m.gguf"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("installed file differs: %v", err)
	}
}

// TestQueuedCopyAdoptsChangedPort: a job waiting for a concurrency slot takes
// the port of the latest document when it starts.
func TestQueuedCopyAdoptsChangedPort(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-1", data)
	src.set("job-2", data)
	release := src.hold("job-1")
	defer release()
	in, d := newLifecycle(t, Options{MaxConcurrent: 1})
	first := modelCopy(t, srv, "job-1", "a", tfile{"m.gguf", data})
	queued := modelCopy(t, srv, "job-2", "b", tfile{"m.gguf", data})
	queued.Source.Port = 1 // nothing listens there
	in.Apply(docOf(first, queued))
	waitFor(t, "job-1 transferring", func() bool {
		r, _ := jobReport(in, "job-1")
		return r.BytesDone > 0
	})
	_, p := hostPort(t, srv.URL)
	queued.Source.Port = p
	in.Apply(docOf(first, queued))
	release()
	waitPhase(t, in, "job-2", transfer.PhaseDone)
	if !exists(filepath.Join(d.mod, "chat", "b", "m.gguf")) {
		t.Fatal("queued job not installed")
	}
}

func TestInstallerStartupRemovesOnlyOrphanStaging(t *testing.T) {
	_, srv := newFakeSource(t)
	base := t.TempDir()
	d := testDirs{bin: filepath.Join(base, "bin"), mod: filepath.Join(base, "models")}
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orphans := []string{
		filepath.Join(d.bin, ".staging", "old-job", "archive.zip"),
		filepath.Join(d.mod, ".staging", "old-job", "files", "0"),
		filepath.Join(d.mod, ".staging", "stray-file"),
	}
	keep := []string{
		filepath.Join(d.mod, ".staging", "job-1", "files", "0"),
		filepath.Join(d.mod, "chat", "other", "m.gguf"),
		filepath.Join(d.bin, "llama.cpp", "b1", "llama-server"),
		filepath.Join(d.mod, "notes.txt"),
	}
	for _, p := range append(append([]string(nil), orphans...), keep...) {
		write(p)
	}
	in, err := New(Options{BinariesDir: d.bin, ModelsDir: d.mod})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	// job-1 has no secret (sealed cache unreadable): it stays queued, never
	// dials, and its staging is kept.
	job := modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", []byte("weights")})
	job.Secret = ""
	in.Apply(docOf(job))
	for _, p := range orphans {
		if exists(p) {
			t.Errorf("orphan kept: %s", p)
		}
	}
	for _, p := range keep {
		if !exists(p) {
			t.Errorf("removed: %s", p)
		}
	}
	if !exists(filepath.Join(d.bin, ".staging")) || !exists(filepath.Join(d.mod, ".staging")) {
		t.Fatal(".staging itself removed")
	}
	if r, _ := jobReport(in, "job-1"); r.Phase != transfer.PhaseQueued {
		t.Fatalf("secret-less job = %+v", r)
	}
	// Only the first Apply sweeps: a later stray entry stays.
	write(filepath.Join(d.mod, ".staging", "later", "x"))
	in.Apply(docOf(job))
	if !exists(filepath.Join(d.mod, ".staging", "later", "x")) {
		t.Fatal("a later Apply swept staging")
	}
}

func TestSecretMissingWaitsForSecret(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-1", data)
	in, d := newLifecycle(t, Options{})
	job := modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})
	job.Secret = ""
	in.Apply(docOf(job))
	time.Sleep(50 * time.Millisecond)
	if r, _ := jobReport(in, "job-1"); r.Phase != transfer.PhaseQueued || len(src.seenRanges()) != 0 {
		t.Fatalf("secret-less job ran: %+v", r)
	}
	job.Secret = testSecret
	in.Apply(docOf(job))
	waitPhase(t, in, "job-1", transfer.PhaseDone)
	if !exists(filepath.Join(d.mod, "chat", "qwen3", "m.gguf")) {
		t.Fatal("not installed")
	}
}

func TestAdmissionRefusals(t *testing.T) {
	_, srv := newFakeSource(t)
	base := t.TempDir()
	in, err := New(Options{ModelsDir: filepath.Join(base, "models")})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	data := []byte("x")
	cases := map[string]struct {
		mut  func(*transfer.CopyJob)
		code string
	}{
		"binary dir unset": {func(c *transfer.CopyJob) {
			c.Package.Kind, c.Package.Version, c.Package.ArchiveFormat = pkgfmt.KindBinary, "b1", pkgfmt.FormatZip
		}, CodeKindNotConfigured},
		"bad category":   {func(c *transfer.CopyJob) { c.Package.Category = "nope" }, CodeInvalidJob},
		"bad name":       {func(c *transfer.CopyJob) { c.Package.Name = "../x" }, CodeInvalidJob},
		"bad package id": {func(c *transfer.CopyJob) { c.Package.ID = "Bad/ID" }, CodeInvalidJob},
		"bad job id":     {func(c *transfer.CopyJob) { c.JobID = "../job" }, CodeInvalidJob},
	}
	for name, tc := range cases {
		job := modelCopy(t, srv, "job-x", "qwen3", tfile{"m.gguf", data})
		tc.mut(&job)
		in.Apply(docOf(job))
		r, ok := jobReport(in, job.JobID)
		if !ok || r.Phase != transfer.PhaseFailed || r.ErrorCode != tc.code {
			t.Errorf("%s: report = %+v", name, r)
		}
		in.Apply(docOf())
	}

	// A binary whose archive listing does not parse.
	bin, err := New(Options{BinariesDir: filepath.Join(base, "bin")})
	if err != nil {
		t.Fatal(err)
	}
	defer bin.Close()
	job := binaryCopy(t, srv, "job-b", tarGz(t))
	job.Entries = json.RawMessage(`{"not":"a list"}`)
	bin.Apply(docOf(job))
	if r, _ := jobReport(bin, "job-b"); r.ErrorCode != CodeInvalidJob {
		t.Fatalf("unparsable entries: %+v", r)
	}
}

func TestBinaryListingMismatchNothingInstalled(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-b", archive)
	in, d := newLifecycle(t, Options{})
	job := binaryCopy(t, srv, "job-b", archive)
	var entries []pkgfmt.Entry
	_ = json.Unmarshal(job.Entries, &entries)
	for i := range entries {
		if entries[i].Path == "llama-server" {
			entries[i].Executable = !entries[i].Executable
		}
	}
	job.Entries, _ = json.Marshal(entries)
	in.Apply(docOf(job))
	r := waitPhase(t, in, "job-b", transfer.PhaseFailed)
	if r.ErrorCode != pkgfmt.CodeListingMismatch {
		t.Fatalf("report = %+v", r)
	}
	if exists(filepath.Join(d.bin, "llama.cpp")) || exists(filepath.Join(d.bin, ".staging", "job-b")) {
		t.Fatal("a refused extraction left files behind")
	}
}

func TestCancelDuringRenameRollsBack(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-1", data)
	led := newFakeLedger()
	in, d := newLifecycle(t, Options{Ledger: led})
	final := filepath.Join(d.mod, "chat", "qwen3")
	sawFinal := make(chan bool, 1)
	in.afterRename = func() {
		sawFinal <- exists(filepath.Join(final, "m.gguf"))
		in.Apply(docOf()) // the job leaves the document while it is being installed
	}
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})))
	select {
	case ok := <-sawFinal:
		if !ok {
			t.Fatal("hook ran before the package was at its final path")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("hook did not run")
	}
	waitFor(t, "staging removed", func() bool { return !exists(filepath.Join(d.mod, ".staging", "job-1")) })
	in.Close() // waits for the worker and the removal cleanup
	if exists(final) || exists(filepath.Join(d.mod, "chat")) {
		t.Fatal("a cancelled job left its package (or its parent) at the final path")
	}
	if len(led.Records()) != 0 || led.Pending("job-1") || led.begun() != 1 {
		t.Fatalf("a cancelled install was recorded (records %d, pending %v, begun %d)", len(led.Records()), led.Pending("job-1"), led.begun())
	}
	if len(in.Report().Jobs) != 0 {
		t.Fatal("cancelled job reported")
	}
}

func TestNewRefusesSymlinkedStaging(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "chat"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("chat", filepath.Join(dir, ".staging")); err != nil {
		t.Fatal(err)
	}
	if in, err := New(Options{ModelsDir: dir}); err == nil {
		in.Close()
		t.Fatal("a symlinked .staging was accepted")
	}
}

func TestAdmissionRefusesLayoutConflicts(t *testing.T) {
	_, srv := newFakeSource(t)
	in, _ := newLifecycle(t, Options{})
	job := modelCopy(t, srv, "job-p", "qwen3", tfile{"a", []byte("x")}, tfile{"A/b", []byte("y")})
	in.Apply(docOf(job))
	if r, _ := jobReport(in, "job-p"); r.ErrorCode != CodeInvalidJob {
		t.Fatalf("prefix rel paths: %+v", r)
	}
	bin := binaryCopy(t, srv, "job-d", tarGz(t))
	var entries []pkgfmt.Entry
	_ = json.Unmarshal(bin.Entries, &entries)
	dup := entries[0]
	dup.Path = strings.ToUpper(dup.Path)
	bin.Entries, _ = json.Marshal(append(entries, dup))
	in.Apply(docOf(job, bin))
	if r, _ := jobReport(in, "job-d"); r.ErrorCode != CodeInvalidJob {
		t.Fatalf("duplicate listing paths: %+v", r)
	}
}

func TestSpaceLookupFailureIsSpaceUnknown(t *testing.T) {
	_, srv := newFakeSource(t)
	free := func(string) (uint64, error) { return 0, errors.New("statfs failed") }
	in, d := newLifecycle(t, Options{Free: free, VolumeOf: func(string) string { return "vol" }})
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", []byte("x")})))
	if r, _ := jobReport(in, "job-1"); r.ErrorCode != CodeSpaceUnknown || r.ErrorMessage == "" {
		t.Fatalf("report = %+v", r)
	}
	if exists(filepath.Join(d.mod, ".staging", "job-1")) {
		t.Fatal("refused job wrote staging")
	}
}

func TestFailedReadmissionLeavesStagingToPendingCleanup(t *testing.T) {
	_, srv := newFakeSource(t)
	in, d := newLifecycle(t, Options{})
	staged := filepath.Join(d.mod, ".staging", "job-1", "files", "0")
	if err := os.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	in.mu.Lock()
	in.removing["job-1"] = make(chan struct{}) // an earlier job-1 is still being removed
	in.mu.Unlock()
	job := modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", []byte("x")})
	job.Package.Category = "nope"
	st := in.admit(job, 99)
	if st.terminal == nil || st.terminal.ErrorCode != CodeInvalidJob {
		t.Fatalf("admission = %+v", st.terminal)
	}
	if !exists(staged) {
		t.Fatal("failed re-admission removed staging owned by the pending cleanup")
	}
	in.mu.Lock()
	delete(in.removing, "job-1")
	in.mu.Unlock()
}

// TestCapsReportEffectiveInstalledOptIn pins that the sample reports the
// installed-binaries opt-in only where it can take effect: on AND a binaries
// dir configured.
func TestCapsReportEffectiveInstalledOptIn(t *testing.T) {
	base := t.TempDir()
	for name, c := range map[string]struct {
		opts Options
		want bool
	}{
		"on with binaries dir":    {Options{BinariesDir: filepath.Join(base, "b1"), AllowInstalledBinaries: true}, true},
		"off with binaries dir":   {Options{BinariesDir: filepath.Join(base, "b2")}, false},
		"on with models dir only": {Options{ModelsDir: filepath.Join(base, "m1"), AllowInstalledBinaries: true}, false},
	} {
		in, err := New(c.opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := in.Caps().AllowInstalledBinaries; got != c.want {
			t.Errorf("%s: AllowInstalledBinaries = %v, want %v", name, got, c.want)
		}
		in.Close()
	}
}

// TestCapsReportScriptSettings: Caps carries the platform as configured and
// allow_scripts only while scripts can run (opt-in on, a binaries dir, and
// not running as uid 0).
func TestCapsReportScriptSettings(t *testing.T) {
	base := t.TempDir()
	notRoot := func() bool { return false }
	for name, c := range map[string]struct {
		opts Options
		want bool
	}{
		"on with binaries dir":    {Options{BinariesDir: filepath.Join(base, "b1"), AllowScripts: true, IsRoot: notRoot}, true},
		"off":                     {Options{BinariesDir: filepath.Join(base, "b2"), IsRoot: notRoot}, false},
		"on with models dir only": {Options{ModelsDir: filepath.Join(base, "m1"), AllowScripts: true, IsRoot: notRoot}, false},
		"on as root":              {Options{BinariesDir: filepath.Join(base, "b3"), AllowScripts: true, IsRoot: func() bool { return true }}, false},
	} {
		c.opts.Platform = pkgfmt.PlatformLinuxX8664
		in, err := New(c.opts)
		if err != nil {
			t.Fatal(err)
		}
		caps := in.Caps()
		if caps.AllowScripts != c.want || caps.Platform != pkgfmt.PlatformLinuxX8664 {
			t.Errorf("%s: caps = %+v, want allow_scripts %v", name, caps, c.want)
		}
		in.Close()
	}
}

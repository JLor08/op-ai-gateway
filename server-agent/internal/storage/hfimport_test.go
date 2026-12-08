// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newRootDir(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

func openResumable(t *testing.T, root *os.Root, rel string) *resumable.File {
	t.Helper()
	f, err := resumable.OpenIn(root, rel)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

type hfEnv struct {
	s        *Server
	bin, mod string
}

func newHFEnvAt(t *testing.T, st *hfStub, bin, mod string, tune func(*Options)) *hfEnv {
	t.Helper()
	opts := Options{
		BinariesDir: bin, ModelsDir: mod, ListenPort: 8700, MaxConcurrent: 2,
		HFEndpoint: st.srv.URL, HFTokenEnv: "TEST_HF_TOKEN",
		freeSpace: func(string) (uint64, error) { return 1 << 50, nil },
		volumeOf:  func(string) string { return "vol" },
	}
	opts.hooks.hfBackoff = func(int) time.Duration { return time.Millisecond }
	if tune != nil {
		tune(&opts)
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &hfEnv{s: s, bin: bin, mod: mod}
}

func newHFEnv(t *testing.T, st *hfStub, tune func(*Options)) *hfEnv {
	t.Helper()
	return newHFEnvAt(t, st, t.TempDir(), t.TempDir(), tune)
}

func hfImportSpec(job string, files ...stubFile) transfer.HFImport {
	h := transfer.HFImport{
		JobID:   job,
		Package: transfer.PackageSpec{ID: "spk_" + job, Kind: "model", Category: "chat", Name: "tiny"},
		Repo:    stubRepo,
		Commit:  stubCommit,
	}
	for _, f := range files {
		h.Files = append(h.Files, f.spec())
	}
	return h
}

func applyHF(s *Server, etag string, imports []transfer.HFImport, lists ...transfer.HFListRequest) {
	s.Apply(transfer.Document{ETag: etag, Storage: &transfer.StorageSection{HFImports: imports, HFLists: lists}})
}

func TestHFImportVerifiesLFSAndBlob(t *testing.T) {
	lfs := stubFile{path: "model-Q4_K_M.gguf", content: randomBytes(t, 200<<10), lfs: true}
	small := stubFile{path: "sub/config.json", content: []byte(`{"arch":"tiny"}`)}

	t.Run("verified", func(t *testing.T) {
		st := newHFStub(t, lfs, small)
		e := newHFEnv(t, st, nil)
		applyHF(e.s, "e1", []transfer.HFImport{hfImportSpec("job-hf", lfs, small)})
		j := waitPhase(t, e.s, "job-hf", transfer.PhaseDone, transfer.PhaseFailed)
		if j.Phase != transfer.PhaseDone || j.Result == nil || len(j.Result.Files) != 2 {
			t.Fatalf("report: %+v", j)
		}
		for i, f := range []stubFile{lfs, small} {
			want := transfer.FileSpec{RelPath: f.path, Size: int64(len(f.content)), SHA256: sha(f.content)}
			if j.Result.Files[i] != want {
				t.Errorf("result file %d: %+v, want %+v", i, j.Result.Files[i], want)
			}
			got, err := os.ReadFile(filepath.Join(e.mod, "chat", "tiny", filepath.FromSlash(f.path)))
			if err != nil || !bytes.Equal(got, f.content) {
				t.Errorf("%s not installed: %v", f.path, err)
			}
		}
		m, ok, _ := readCatalogEntry(e.s.mod, "spk_job-hf")
		if !ok || m.Kind != "model" || m.Version != "" || len(m.Files) != 2 || m.Files[1].SHA256 != sha(small.content) {
			t.Fatalf("manifest: %+v", m)
		}
		waitFor(t, func() bool { return !exists(filepath.Join(e.mod, stagingDirName, "job-hf")) })
	})

	t.Run("wrong blob id", func(t *testing.T) {
		st := newHFStub(t, lfs, small)
		e := newHFEnv(t, st, nil)
		spec := hfImportSpec("job-bad", lfs, small)
		spec.Files[1].BlobID = gitBlobID([]byte("something else"))
		applyHF(e.s, "e1", []transfer.HFImport{spec})
		j := waitPhase(t, e.s, "job-bad", transfer.PhaseDone, transfer.PhaseFailed)
		if j.Phase != transfer.PhaseFailed || j.ErrorCode != errHFHashMismatch {
			t.Fatalf("report: %+v", j)
		}
		if exists(filepath.Join(e.mod, catalogDirName, "spk_job-bad.json")) || exists(filepath.Join(e.mod, "chat", "tiny")) {
			t.Fatal("a mismatching import entered the layout")
		}
		waitFor(t, func() bool { return !exists(filepath.Join(e.mod, stagingDirName, "job-bad")) })
	})

	t.Run("wrong LFS SHA-256", func(t *testing.T) {
		st := newHFStub(t, lfs, small)
		e := newHFEnv(t, st, nil)
		spec := hfImportSpec("job-lfs", lfs, small)
		spec.Files[0].LFSSHA256 = sha([]byte("other"))
		applyHF(e.s, "e1", []transfer.HFImport{spec})
		if j := waitPhase(t, e.s, "job-lfs", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseFailed || j.ErrorCode != errHFHashMismatch {
			t.Fatalf("report: %+v", j)
		}
	})
}

// The stub drops the connection mid-file; the retry resumes with a Range
// request from the checkpoint and the final hash is that of the whole file.
func TestHFImportResumesWithRange(t *testing.T) {
	f := stubFile{path: "model.gguf", content: randomBytes(t, 512<<10), lfs: true}
	st := newHFStub(t, f)
	const cut = 200 << 10
	st.resolve = func(w http.ResponseWriter, r *http.Request, f stubFile, n int) bool {
		if n != 1 {
			return false
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(f.content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(f.content[:cut])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // drop the connection
	}
	e := newHFEnv(t, st, func(o *Options) { o.hooks.hfCheckpointEvery = 16 << 10 })
	applyHF(e.s, "e1", []transfer.HFImport{hfImportSpec("job-r", f)})
	j := waitPhase(t, e.s, "job-r", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseDone || j.Result.Files[0].SHA256 != sha(f.content) {
		t.Fatalf("report: %+v", j)
	}
	var resolves []stubRequest
	for _, r := range st.reqs() {
		if strings.Contains(r.path, "/resolve/") {
			resolves = append(resolves, r)
		}
	}
	if len(resolves) != 2 || resolves[0].rng != "" {
		t.Fatalf("resolve requests: %+v", resolves)
	}
	off, ok := strings.CutPrefix(resolves[1].rng, "bytes=")
	n, err := strconv.Atoi(strings.TrimSuffix(off, "-"))
	if !ok || err != nil || n <= 0 || n > cut || !strings.HasSuffix(off, "-") {
		t.Fatalf("second request Range %q", resolves[1].rng)
	}
	got, _ := os.ReadFile(filepath.Join(e.mod, "chat", "tiny", "model.gguf"))
	if !bytes.Equal(got, f.content) {
		t.Fatal("installed bytes differ")
	}
}

// Close keeps a running import's checkpoint; the next start resumes it with
// a Range request instead of downloading again.
func TestHFImportResumesAfterRestart(t *testing.T) {
	f := stubFile{path: "model.gguf", content: randomBytes(t, 256<<10), lfs: true}
	st := newHFStub(t, f)
	const cut = 100 << 10
	st.resolve = func(w http.ResponseWriter, r *http.Request, f stubFile, n int) bool {
		if n != 1 {
			return false
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(f.content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(f.content[:cut])
		w.(http.Flusher).Flush()
		<-r.Context().Done() // stall until the agent goes away
		return true
	}
	bin, mod := t.TempDir(), t.TempDir()
	spec := hfImportSpec("job-s", f)
	e1 := newHFEnvAt(t, st, bin, mod, nil)
	applyHF(e1.s, "e1", []transfer.HFImport{spec})
	waitFor(t, func() bool { j, _ := jobReport(e1.s, "job-s"); return j.BytesDone == cut })
	e1.s.Close()

	e2 := newHFEnvAt(t, st, bin, mod, nil)
	applyHF(e2.s, "e1", []transfer.HFImport{spec})
	if j := waitPhase(t, e2.s, "job-s", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", j)
	}
	var last stubRequest
	for _, r := range st.reqs() {
		if strings.Contains(r.path, "/resolve/") {
			last = r
		}
	}
	if last.rng != "bytes="+strconv.Itoa(cut)+"-" {
		t.Fatalf("resume Range %q", last.rng)
	}
}

func TestHFTokenNeverInReport(t *testing.T) {
	const token = "hf_SECRET"
	t.Setenv("TEST_HF_TOKEN", token)
	logs := captureLogs(t)
	f := stubFile{path: "model.gguf", content: []byte("weights"), lfs: true}
	st := newHFStub(t, f)
	echo := func(w http.ResponseWriter, r *http.Request, status int) {
		w.Header().Set("X-Echo", r.Header.Get("Authorization"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte("denied for " + r.Header.Get("Authorization") + " at " + r.URL.String()))
	}
	st.api = func(w http.ResponseWriter, r *http.Request) bool { echo(w, r, http.StatusUnauthorized); return true }
	st.resolve = func(w http.ResponseWriter, r *http.Request, _ stubFile, _ int) bool {
		echo(w, r, http.StatusInternalServerError)
		return true
	}
	e := newHFEnv(t, st, nil)
	applyHF(e.s, "e1", []transfer.HFImport{hfImportSpec("job-t", f)}, transfer.HFListRequest{RequestID: "hfl_1", Repo: stubRepo, Revision: "main"})
	j := waitPhase(t, e.s, "job-t", transfer.PhaseFailed, transfer.PhaseDone)
	if j.Phase != transfer.PhaseFailed || j.ErrorCode != errHFUnavailable {
		t.Fatalf("import report: %+v", j)
	}
	waitFor(t, func() bool { return len(e.s.Report().HFLists) == 1 })
	rep := e.s.Report()
	if l := rep.HFLists[0]; l.ErrorCode != errHFUnauthorized {
		t.Fatalf("list result: %+v", l)
	}
	raw, _ := json.Marshal(rep)

	// The errors themselves, as a caller would see them.
	c := newHFClient(st.srv.URL, "TEST_HF_TOKEN")
	_, _, _, listErr := c.List(context.Background(), stubRepo, "main")
	root, _ := newRootDir(t)
	rf := openResumable(t, root, "f")
	defer rf.Close()
	dlErr := c.download(context.Background(), stubRepo, stubCommit, f.spec(), rf, func(int64) {})
	if listErr == nil || dlErr == nil {
		t.Fatalf("errors: %v / %v", listErr, dlErr)
	}

	// Transport failures: a closed server, and a redirect whose Location
	// cannot be parsed (net/http embeds it in its error text).
	closed := newHFStub(t)
	closedURL := closed.srv.URL
	closedHost := strings.TrimPrefix(closedURL, "http://")
	closed.srv.Close()
	_, _, _, closedErr := newHFClient(closedURL, "TEST_HF_TOKEN").List(context.Background(), stubRepo, "main")
	badLoc := newHFStub(t)
	badLoc.api = func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Location", "http://evil.example/%zz/"+token)
		w.WriteHeader(http.StatusFound)
		return true
	}
	_, _, _, locErr := newHFClient(badLoc.srv.URL, "TEST_HF_TOKEN").List(context.Background(), stubRepo, "main")
	var he *hfError
	if !errors.As(closedErr, &he) || he.code != errHFUnavailable || !errors.As(locErr, &he) || he.code != errHFUnavailable {
		t.Fatalf("transport errors: %v / %v", closedErr, locErr)
	}

	texts := map[string]string{
		"report": string(raw), "logs": logs.String(), "list error": listErr.Error(), "download error": dlErr.Error(),
		"closed-server error": closedErr.Error(), "bad-location error": locErr.Error(),
	}
	for name, text := range texts {
		if strings.Contains(text, token) {
			t.Errorf("%s contains the token: %s", name, text)
		}
		for _, u := range []string{st.srv.URL, "/resolve/", closedHost, "evil.example", strings.TrimPrefix(badLoc.srv.URL, "http://")} {
			if strings.Contains(text, u) {
				t.Errorf("%s contains URL or host text %q: %s", name, u, text)
			}
		}
	}
	if !strings.Contains(logs.String(), "kind=refused") {
		t.Errorf("the closed server's failure was not classified: %s", logs.String())
	}
	// The token was really sent, so its absence above means something.
	var sent bool
	for _, r := range st.reqs() {
		sent = sent || r.auth == "Bearer "+token
	}
	if !sent {
		t.Fatal("the stub never saw the token")
	}
}

func TestHFImportRefusesInvalidSpecs(t *testing.T) {
	f := stubFile{path: "a.gguf", content: []byte("a"), lfs: true}
	g := stubFile{path: "b.txt", content: []byte("b")}
	cases := map[string]struct {
		mut  func(*transfer.HFImport)
		code string
	}{
		"model with a version": {func(h *transfer.HFImport) { h.Package.Version = "v1" }, errHFInvalidRequest},
		"binary kind":          {func(h *transfer.HFImport) { h.Package.Kind = "binary"; h.Package.Version = "b1" }, errHFInvalidRequest},
		"invalid job id":       {func(h *transfer.HFImport) { h.JobID = "../x" }, errHFInvalidRequest},
		"invalid repo":         {func(h *transfer.HFImport) { h.Repo = "../../etc" }, errHFInvalidRepo},
		"branch, not a commit": {func(h *transfer.HFImport) { h.Commit = "main" }, errHFInvalidRepo},
		"no files":             {func(h *transfer.HFImport) { h.Files = nil }, errHFInvalidRequest},
		"repo path with ..":    {func(h *transfer.HFImport) { h.Files[0].Path = "../a.gguf" }, errHFInvalidRequest},
		"unsafe rel_path":      {func(h *transfer.HFImport) { h.Files[0].RelPath = "CON.gguf" }, errHFInvalidRequest},
		"duplicate rel_path":   {func(h *transfer.HFImport) { h.Files[1].RelPath = "A.GGUF" }, errHFInvalidRequest},
		"non-LFS without blob": {func(h *transfer.HFImport) { h.Files[1].BlobID = "" }, errHFInvalidRequest},
		"malformed LFS sha":    {func(h *transfer.HFImport) { h.Files[0].LFSSHA256 = "XYZ" }, errHFInvalidRequest},
		"negative size":        {func(h *transfer.HFImport) { h.Files[0].Size = -1 }, errHFInvalidRequest},
		"package files differ": {func(h *transfer.HFImport) { h.Package.Files = []transfer.FileSpec{{RelPath: "x", Size: 1}} }, errHFInvalidRequest},
		"category not in enum": {func(h *transfer.HFImport) { h.Package.Category = "music" }, errHFInvalidRequest},
		"invalid package id":   {func(h *transfer.HFImport) { h.Package.ID = "SPK" }, errHFInvalidRequest},
		"rel_path is also dir": {func(h *transfer.HFImport) { h.Files[1].RelPath = "a.gguf/b.txt" }, errHFInvalidRequest},
		"package files matched": {func(h *transfer.HFImport) {
			h.Package.Files = []transfer.FileSpec{{RelPath: "a.gguf", Size: 1}, {RelPath: "b.txt", Size: 1}}
		}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			st := newHFStub(t, f, g)
			e := newHFEnv(t, st, nil)
			spec := hfImportSpec("job-v", f, g)
			tc.mut(&spec)
			applyHF(e.s, "e1", []transfer.HFImport{spec})
			j := waitPhase(t, e.s, spec.JobID, transfer.PhaseDone, transfer.PhaseFailed)
			if tc.code == "" {
				if j.Phase != transfer.PhaseDone {
					t.Fatalf("report: %+v", j)
				}
				return
			}
			if j.Phase != transfer.PhaseFailed || j.ErrorCode != tc.code {
				t.Fatalf("report: %+v, want %s", j, tc.code)
			}
			if n := len(st.reqs()); n != 0 {
				t.Fatalf("%d requests for a refused import", n)
			}
			if exists(filepath.Join(e.mod, stagingDirName, spec.JobID)) {
				t.Fatal("staging created for a refused import")
			}
		})
	}
}

func TestHFImportNoSpaceFailsClosed(t *testing.T) {
	f := stubFile{path: "a.gguf", content: []byte("a"), lfs: true}
	for name, free := range map[string]func(string) (uint64, error){
		"full":    func(string) (uint64, error) { return 0, nil },
		"unknown": func(string) (uint64, error) { return 0, errors.New("statfs hung") },
	} {
		t.Run(name, func(t *testing.T) {
			st := newHFStub(t, f)
			e := newHFEnv(t, st, func(o *Options) { o.freeSpace = free })
			applyHF(e.s, "e1", []transfer.HFImport{hfImportSpec("job-n", f)})
			if j := waitPhase(t, e.s, "job-n", transfer.PhaseFailed, transfer.PhaseDone); j.Phase != transfer.PhaseFailed || j.ErrorCode != errHFNoSpace {
				t.Fatalf("report: %+v", j)
			}
		})
	}
}

// A body longer than the listed size fails the file without a single byte
// past the listed size reaching staging.
func TestHFDownloadNeverWritesPastListedSize(t *testing.T) {
	f := stubFile{path: "a.bin", content: []byte("exactly-ten"), lfs: true}
	st := newHFStub(t, f)
	st.resolve = func(w http.ResponseWriter, _ *http.Request, f stubFile, _ int) bool {
		// Chunked (no Content-Length): the size lie is found while reading.
		w.(http.Flusher).Flush()
		_, _ = w.Write(append(append([]byte{}, f.content...), []byte("-and-more")...))
		return true
	}
	c := newHFClient(st.srv.URL, "")
	root, dir := newRootDir(t)
	rf := openResumable(t, root, "f")
	defer rf.Close()
	err := c.download(context.Background(), stubRepo, stubCommit, f.spec(), rf, func(int64) {})
	var he *hfError
	if !errors.As(err, &he) || he.code != errHFSizeMismatch {
		t.Fatalf("err %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "f")); fi.Size() != int64(len(f.content)) {
		t.Fatalf("staged %d bytes, listed %d", fi.Size(), len(f.content))
	}
	// A declared Content-Length that disagrees is refused before reading.
	st.resolve = func(w http.ResponseWriter, _ *http.Request, _ stubFile, _ int) bool {
		w.Header().Set("Content-Length", "3")
		_, _ = w.Write([]byte("abc"))
		return true
	}
	rf2 := openResumable(t, root, "g")
	defer rf2.Close()
	if err := c.download(context.Background(), stubRepo, stubCommit, f.spec(), rf2, func(int64) {}); !errors.As(err, &he) || he.code != errHFSizeMismatch || rf2.Offset() != 0 {
		t.Fatalf("err %v, offset %d", err, rf2.Offset())
	}
}

// A 200 answer to a Range request restarts the file from 0; a non-LFS file
// always starts at 0.
func TestHFDownloadRestartsOn200AndForNonLFS(t *testing.T) {
	lfs := stubFile{path: "a.bin", content: randomBytes(t, 4096), lfs: true}
	plain := stubFile{path: "b.txt", content: []byte("plain text file")}
	st := newHFStub(t, lfs, plain)
	st.resolve = func(w http.ResponseWriter, _ *http.Request, f stubFile, _ int) bool {
		w.Header().Set("Content-Length", strconv.Itoa(len(f.content)))
		_, _ = w.Write(f.content) // ignores Range
		return true
	}
	c := newHFClient(st.srv.URL, "")
	root, _ := newRootDir(t)
	for _, f := range []stubFile{lfs, plain} {
		rf := openResumable(t, root, f.path)
		_, _ = rf.Write([]byte("stale"))
		_ = rf.Checkpoint()
		if err := c.download(context.Background(), stubRepo, stubCommit, f.spec(), rf, func(int64) {}); err != nil {
			t.Fatal(err)
		}
		if rf.Sum() != sha(f.content) {
			t.Fatalf("%s: stale prefix kept", f.path)
		}
		_ = rf.Close()
	}
	var ranges []string
	for _, r := range st.reqs() {
		ranges = append(ranges, r.rng)
	}
	if len(ranges) != 2 || ranges[0] != "bytes=5-" || ranges[1] != "" {
		t.Fatalf("ranges %q", ranges)
	}

	// A 206 that does not start at the requested offset is not appended:
	// the file starts over (retryable), and the retry asks without a range.
	st.resolve = func(w http.ResponseWriter, r *http.Request, f stubFile, _ int) bool {
		if r.Header.Get("Range") == "" {
			return false
		}
		w.Header().Set("Content-Range", "bytes 0-"+strconv.Itoa(len(f.content)-1)+"/"+strconv.Itoa(len(f.content)))
		w.Header().Set("Content-Length", strconv.Itoa(len(f.content)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(f.content)
		return true
	}
	rf := openResumable(t, root, "wrong-start")
	defer rf.Close()
	_, _ = rf.Write(lfs.content[:100])
	_ = rf.Checkpoint()
	err := c.download(context.Background(), stubRepo, stubCommit, lfs.spec(), rf, func(int64) {})
	var he *hfError
	if !errors.As(err, &he) || !he.retryable || rf.Offset() != 0 {
		t.Fatalf("wrong Content-Range start: err %v, offset %d", err, rf.Offset())
	}
	if err := c.download(context.Background(), stubRepo, stubCommit, lfs.spec(), rf, func(int64) {}); err != nil || rf.Sum() != sha(lfs.content) {
		t.Fatalf("retry: %v", err)
	}
	reqs := st.reqs()
	if r := reqs[len(reqs)-1]; r.rng != "" {
		t.Fatalf("retry after a wrong start sent Range %q", r.rng)
	}
}

// A stalled body (no bytes for the idle timeout) is a retryable failure, not
// a hang.
func TestHFDownloadIdleTimeout(t *testing.T) {
	f := stubFile{path: "a.bin", content: randomBytes(t, 1024), lfs: true}
	st := newHFStub(t, f)
	st.resolve = func(w http.ResponseWriter, r *http.Request, f stubFile, _ int) bool {
		w.Header().Set("Content-Length", strconv.Itoa(len(f.content)))
		_, _ = w.Write(f.content[:100])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return true
	}
	c := newHFClient(st.srv.URL, "")
	c.idle = 50 * time.Millisecond
	root, _ := newRootDir(t)
	rf := openResumable(t, root, "f")
	defer rf.Close()
	err := c.download(context.Background(), stubRepo, stubCommit, f.spec(), rf, func(int64) {})
	var he *hfError
	if !errors.As(err, &he) || !he.retryable || he.code != errHFUnavailable || rf.Offset() != 100 {
		t.Fatalf("err %v offset %d", err, rf.Offset())
	}
}

func TestHFRetryAfterIsHonouredAndCapped(t *testing.T) {
	if d := retryAfter("7"); d != 7*time.Second {
		t.Fatalf("seconds: %v", d)
	}
	if d := retryAfter(time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)); d < 20*time.Second || d > 31*time.Second {
		t.Fatalf("date: %v", d)
	}
	if retryAfter("soon") != 0 || retryAfter("") != 0 || retryAfter("-3") != 0 {
		t.Fatal("invalid values must be 0")
	}
	e := newUploadEnv(t)
	if w := e.s.retryWait(1, &hfError{retryAfter: 24 * time.Hour}); w != hfRetryAfterMax {
		t.Fatalf("capped wait %v", w)
	}
	if w := e.s.retryWait(1, &hfError{retryAfter: 3 * time.Second}); w != 3*time.Second {
		t.Fatalf("retry-after wait %v", w)
	}
	if w := e.s.retryWait(3, &hfError{}); w != 4*time.Second {
		t.Fatalf("backoff wait %v", w)
	}
	if w := e.s.retryWait(30, &hfError{}); w != hfBackoffMax {
		t.Fatalf("backoff cap %v", w)
	}
}

func TestHFImportConcurrencyIsBounded(t *testing.T) {
	a := stubFile{path: "a.bin", content: []byte("aaaa"), lfs: true}
	st := newHFStub(t, a)
	release := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	first := ""
	others := 0 // resolve requests while the first one is held
	st.resolve = func(_ http.ResponseWriter, r *http.Request, _ stubFile, n int) bool {
		if n == 1 {
			mu.Lock()
			first = r.URL.Path
			mu.Unlock()
			<-release
			return false
		}
		select {
		case <-release:
		default:
			mu.Lock()
			others++
			mu.Unlock()
		}
		return false
	}
	e := newHFEnv(t, st, func(o *Options) { o.MaxConcurrent = 1 })
	defer once.Do(func() { close(release) })
	s1, s2 := hfImportSpec("job-1", a), hfImportSpec("job-2", a)
	s2.Package.Name = "other"
	applyHF(e.s, "e1", []transfer.HFImport{s1, s2})
	waitFor(t, func() bool {
		j1, _ := jobReport(e.s, "job-1")
		j2, _ := jobReport(e.s, "job-2")
		return (j1.Phase == transfer.PhaseTransferring && j2.Phase == transfer.PhaseQueued) ||
			(j2.Phase == transfer.PhaseTransferring && j1.Phase == transfer.PhaseQueued)
	})
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return first != "" })
	// Give a (wrongly) unbounded second worker every chance to reach the stub.
	for range 20 {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		n := others
		mu.Unlock()
		if n != 0 {
			t.Fatalf("%d other download(s) started while MaxConcurrent 1 was taken", n)
		}
	}
	once.Do(func() { close(release) })
	waitPhase(t, e.s, "job-1", transfer.PhaseDone)
	waitPhase(t, e.s, "job-2", transfer.PhaseDone)
}

func TestHFImportLeavingDocumentAbortsAndCleans(t *testing.T) {
	f := stubFile{path: "a.bin", content: randomBytes(t, 64<<10), lfs: true}
	st := newHFStub(t, f)
	st.resolve = func(w http.ResponseWriter, r *http.Request, f stubFile, _ int) bool {
		w.Header().Set("Content-Length", strconv.Itoa(len(f.content)))
		_, _ = w.Write(f.content[:1000])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return true
	}
	e := newHFEnv(t, st, nil)
	applyHF(e.s, "e1", []transfer.HFImport{hfImportSpec("job-l", f)})
	waitFor(t, func() bool { j, _ := jobReport(e.s, "job-l"); return j.BytesDone == 1000 })
	applyHF(e.s, "e2", nil)
	waitFor(t, func() bool { return !exists(filepath.Join(e.mod, stagingDirName, "job-l")) })
	if _, ok := jobReport(e.s, "job-l"); ok {
		t.Fatal("a job that left is still reported")
	}
}

func TestHFListRunsOncePerRequestUntilItLeaves(t *testing.T) {
	st := newHFStub(t, stubFile{path: "a.txt", content: []byte("a")})
	e := newHFEnv(t, st, nil)
	req := transfer.HFListRequest{RequestID: "hfl_1", Repo: stubRepo, Revision: "main"}
	applyHF(e.s, "e1", nil, req)
	waitFor(t, func() bool { return len(e.s.Report().HFLists) == 1 })
	applyHF(e.s, "e2", nil, req, req)
	res := e.s.Report().HFLists
	if len(res) != 1 || res[0].Commit != stubCommit || len(res[0].Files) != 1 || res[0].ErrorCode != "" {
		t.Fatalf("result: %+v", res)
	}
	var revs int
	for _, r := range st.reqs() {
		if strings.Contains(r.path, "/revision/") {
			revs++
		}
	}
	if revs != 1 {
		t.Fatalf("listed %d times", revs)
	}
	applyHF(e.s, "e3", nil)
	if res := e.s.Report().HFLists; len(res) != 0 {
		t.Fatalf("result kept after the request left: %+v", res)
	}
	// Invalid repos are answered without a request.
	applyHF(e.s, "e4", nil, transfer.HFListRequest{RequestID: "hfl_2", Repo: "../x", Revision: "main"})
	waitFor(t, func() bool { return len(e.s.Report().HFLists) == 1 })
	if r := e.s.Report().HFLists[0]; r.ErrorCode != errHFInvalidRepo {
		t.Fatalf("result: %+v", r)
	}
}

func TestHFListsInFlightAreBounded(t *testing.T) {
	st := newHFStub(t, stubFile{path: "a.txt", content: []byte("a")})
	var mu sync.Mutex
	inFlight, peak := 0, 0
	release := make(chan struct{})
	st.api = func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/revision/") {
			return false
		}
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		<-release
		mu.Lock()
		inFlight--
		mu.Unlock()
		return false
	}
	e := newHFEnv(t, st, nil)
	var reqs []transfer.HFListRequest
	for i := range 5 {
		reqs = append(reqs, transfer.HFListRequest{RequestID: "hfl_" + strconv.Itoa(i), Repo: stubRepo, Revision: "main"})
	}
	applyHF(e.s, "e1", nil, reqs...)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return inFlight == hfMaxListsInFlight })
	time.Sleep(50 * time.Millisecond)
	close(release)
	waitFor(t, func() bool { return len(e.s.Report().HFLists) == 5 })
	mu.Lock()
	defer mu.Unlock()
	if peak != hfMaxListsInFlight {
		t.Fatalf("peak %d list calls in flight", peak)
	}
}

// An import interrupted between its renames and its manifest is completed
// from its intent on the next start, like an upload.
func TestHFImportInterruptedInstallIsCompletedFromIntent(t *testing.T) {
	a := stubFile{path: "a.gguf", content: []byte("first"), lfs: true}
	b := stubFile{path: "sub/b.json", content: []byte("second")}
	st := newHFStub(t, a, b)
	bin, mod := t.TempDir(), t.TempDir()
	spec := hfImportSpec("job-i", a, b)
	e1 := newHFEnvAt(t, st, bin, mod, func(o *Options) {
		o.hooks.crashAfterRename = func(_ string, i int) bool { return i == 0 }
	})
	applyHF(e1.s, "e1", []transfer.HFImport{spec})
	waitPhase(t, e1.s, "job-i", transfer.PhaseInstalling)
	waitFor(t, func() bool { return exists(filepath.Join(mod, "chat", "tiny", "a.gguf")) })
	e1.s.Close()
	before := len(st.reqs())

	e2 := newHFEnvAt(t, st, bin, mod, func(o *Options) { o.freeSpace = func(string) (uint64, error) { return 0, nil } })
	applyHF(e2.s, "e1", []transfer.HFImport{spec})
	j := waitPhase(t, e2.s, "job-i", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseDone || len(j.Result.Files) != 2 {
		t.Fatalf("report: %+v", j)
	}
	if len(st.reqs()) != before {
		t.Fatal("the recovery downloaded again")
	}
}

// ---- Task 8 carry-overs (N1-N5) ----

// N1: a recovery whose job left while it waited for the lock moves nothing.
func TestRecoverInstallRefusesGoneJob(t *testing.T) {
	e := newUploadEnv(t)
	j := &installJob{
		ctx: context.Background(), jobID: "job-g", root: e.s.mod, pkgDir: "chat/qwen", staging: stagingDirName + "/job-g",
		spec: transfer.PackageSpec{ID: "spk_job-g", Kind: "model", Category: "chat", Name: "qwen"}, ioCode: errUploadIOFailed,
		files: []installFile{{rel: "a", staged: stagingDirName + "/job-g/files/0", size: 1}},
		gone:  func() bool { return true },
	}
	write(t, filepath.Join(e.mod, stagingDirName, "job-g", "files", "0"), 1)
	in := &installIntent{PackageID: "spk_job-g", Kind: "model", Category: "chat", Name: "qwen", Files: []intentFile{{RelPath: "a", Size: 1, SHA256: sha([]byte{0})}}}
	var f *jobFailure
	e.s.installLocked(func() { _, f = e.s.recoverInstall(j, in) })
	if f == nil || exists(filepath.Join(e.mod, "chat", "qwen", "a")) {
		t.Fatalf("gone job recovered: %v", f)
	}
}

// N2: a job that left the document while the agent was down after a partial
// install: the startup sweep removes exactly the layout files the intent
// describes, then the staging. A foreign file stays.
func TestStartupSweepUndoesPartialInstallOfOrphan(t *testing.T) {
	files := map[string][]byte{"a.gguf": []byte("first"), "sub/b.bin": []byte("second")}
	order := []string{"a.gguf", "sub/b.bin"}
	bin, mod := t.TempDir(), t.TempDir()
	sess := modelSession("job-o", files, order, true)
	e1 := newUploadEnvAt(t, bin, mod, nil)
	e1.s.opts.hooks.crashAfterRename = func(_ string, i int) bool { return i == 1 }
	applyUploads(e1.s, "e1", sess)
	for i, rel := range order {
		put(t, e1.s, "job-o", i, 0, files[rel], testSecret)
	}
	waitFor(t, func() bool { return exists(filepath.Join(mod, "chat", "qwen", "sub", "b.bin")) })
	waitPhase(t, e1.s, "job-o", transfer.PhaseInstalling)
	e1.s.Close()
	// Same size, other bytes: not this job's; it must survive.
	if err := os.WriteFile(filepath.Join(mod, "chat", "qwen", "a.gguf"), []byte("FIRST"), 0o644); err != nil {
		t.Fatal(err)
	}

	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e2") // the job is gone
	waitFor(t, func() bool { return !exists(filepath.Join(mod, stagingDirName, "job-o")) })
	if exists(filepath.Join(mod, "chat", "qwen", "sub", "b.bin")) || exists(filepath.Join(mod, "chat", "qwen", "sub")) {
		t.Fatal("the partial install was not undone")
	}
	if got, _ := os.ReadFile(filepath.Join(mod, "chat", "qwen", "a.gguf")); string(got) != "FIRST" {
		t.Fatal("a file that does not match the intent was removed")
	}
}

// N2: a manifest for the package keeps the layout untouched (the install
// completed before the stop).
func TestDiscardKeepsLayoutOfInstalledPackage(t *testing.T) {
	e := newUploadEnv(t)
	addModel(t, e.s, e.mod, "spk_job-m", "qwen", map[string]int{"a": 3})
	in := installIntent{PackageID: "spk_job-m", Kind: "model", Category: "chat", Name: "qwen", Files: []intentFile{{RelPath: "a", Size: 3, SHA256: sha(make([]byte, 3))}}}
	raw, _ := json.Marshal(in)
	write(t, filepath.Join(e.mod, stagingDirName, "job-m", "x"), 1)
	if err := os.WriteFile(filepath.Join(e.mod, stagingDirName, "job-m", intentFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e.s.discardStaging(e.s.mod, "job-m")
	waitFor(t, func() bool { return !exists(filepath.Join(e.mod, stagingDirName, "job-m")) })
	if !exists(filepath.Join(e.mod, "chat", "qwen", "a")) {
		t.Fatal("an installed package's file was removed")
	}
}

// N3: recovery enforces a model's whole-directory ownership.
func TestUploadRecoveryRefusesForeignFileInModelDir(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	data := []byte("original")
	sess := modelSession("job-3", map[string][]byte{"a": data, "b": []byte("bb")}, []string{"a", "b"}, true)
	e1 := newUploadEnvAt(t, bin, mod, nil)
	e1.s.opts.hooks.crashAfterRename = func(_ string, i int) bool { return i == 0 }
	applyUploads(e1.s, "e1", sess)
	put(t, e1.s, "job-3", 0, 0, data, testSecret)
	put(t, e1.s, "job-3", 1, 0, []byte("bb"), testSecret)
	waitPhase(t, e1.s, "job-3", transfer.PhaseInstalling)
	e1.s.Close()
	write(t, filepath.Join(mod, "chat", "qwen", "foreign.bin"), 4)
	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e1", sess)
	if j := waitPhase(t, e2.s, "job-3", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseFailed || j.ErrorCode != errPackagePathExists {
		t.Fatalf("report: %+v", j)
	}
	if exists(filepath.Join(mod, catalogDirName, "spk_job-3.json")) {
		t.Fatal("manifest written over a foreign directory")
	}
}

// N4: hashing stops as soon as its context is done.
func TestHashFileStopsOnCancelledContext(t *testing.T) {
	root, dir := newRootDir(t)
	if err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 3*hashBufSize), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hashFile(ctx, root, "big", sha256.New()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	sum, err := hashFile(context.Background(), root, "big", sha256.New())
	if err != nil || sum != sha(make([]byte, 3*hashBufSize)) {
		t.Fatalf("sum %s err %v", sum, err)
	}
}

// N5: an intent that does not describe the session fails it.
func TestUploadMismatchingIntentFailsSession(t *testing.T) {
	e := newUploadEnv(t)
	data := []byte("abc")
	sess := modelSession("job-5", map[string][]byte{"a": data}, []string{"a"}, true)
	for name, in := range map[string]installIntent{
		"other package": {PackageID: "spk_other", Kind: "model", Category: "chat", Name: "qwen", Files: []intentFile{{RelPath: "a", Size: 3, SHA256: sha(data)}}},
		"other size":    {PackageID: "spk_job-5", Kind: "model", Category: "chat", Name: "qwen", Files: []intentFile{{RelPath: "a", Size: 4, SHA256: sha(data)}}},
		"other name":    {PackageID: "spk_job-5", Kind: "model", Category: "chat", Name: "llama", Files: []intentFile{{RelPath: "a", Size: 3, SHA256: sha(data)}}},
	} {
		t.Run(name, func(t *testing.T) {
			e = newUploadEnv(t)
			raw, _ := json.Marshal(in)
			if err := os.MkdirAll(filepath.Join(e.mod, stagingDirName, "job-5"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(e.mod, stagingDirName, "job-5", intentFileName), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			applyUploads(e.s, "e1", sess)
			if j := waitPhase(t, e.s, "job-5", transfer.PhaseFailed, transfer.PhaseDone); j.Phase != transfer.PhaseFailed || j.ErrorCode != errUploadIOFailed {
				t.Fatalf("report: %+v", j)
			}
		})
	}
}

// M3: a delete waits for the install lock in the background; Apply returns
// at once and the job reports queued until the delete ran.
func TestDeleteDoesNotBlockApply(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a": 1})
	s.installMu.Lock()
	done := make(chan struct{})
	go func() {
		s.Apply(transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Deletes: []transfer.PackageDelete{{JobID: "job-d", PackageID: "m1"}}}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.installMu.Unlock()
		t.Fatal("Apply blocked behind the install lock")
	}
	if j, ok := jobReport(s, "job-d"); !ok || j.Phase != transfer.PhaseQueued {
		t.Fatalf("report while waiting: %+v", j)
	}
	s.installMu.Unlock()
	waitPhase(t, s, "job-d", transfer.PhaseDone)
	if exists(filepath.Join(mod, "chat", "one", "a")) {
		t.Fatal("package not deleted")
	}
}

// M4: a manifest listing the file with other case keeps a matching orphan
// file in place (the undo completes, the staging goes).
func TestUndoKeepsFilesOfCaseVariantManifests(t *testing.T) {
	e := newUploadEnv(t)
	data := []byte("abc")
	writeOrphanIntent(t, e, data)
	if err := writeCatalogEntry(e.s.mod, catalogEntry{ID: "spk_other", Kind: "model", Category: "chat", Name: "qwen", Files: []catalogFile{{RelPath: "A.GGUF", Size: 3}}}); err != nil {
		t.Fatal(err)
	}
	e.s.discardStaging(e.s.mod, "job-u")
	waitFor(t, func() bool { return !exists(filepath.Join(e.mod, stagingDirName, "job-u")) })
	if !exists(filepath.Join(e.mod, "chat", "qwen", "a.gguf")) {
		t.Fatal("a claimed file was removed")
	}
}

// An unreadable manifest defers the undo: the layout file, the staging and
// its intent stay (one warning), and once the manifest reads again the next
// start's sweep completes the undo.
func TestUndoWithUnreadableManifestIsRetriedLater(t *testing.T) {
	logs := captureLogs(t)
	bin, mod := t.TempDir(), t.TempDir()
	e := newUploadEnvAt(t, bin, mod, nil)
	data := []byte("abc")
	writeOrphanIntent(t, e, data)
	bad := filepath.Join(mod, catalogDirName, "spk_other.json")
	if err := os.WriteFile(bad, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		e.s.discardStaging(e.s.mod, "job-u")
	}
	e.s.Close() // waits for the background undos
	for _, p := range []string{filepath.Join(mod, "chat", "qwen", "a.gguf"), filepath.Join(mod, stagingDirName, "job-u", intentFileName)} {
		if !exists(p) {
			t.Fatalf("%s removed although the claimed files are unknown", p)
		}
	}
	if n := strings.Count(logs.String(), "keeping a partial install"); n != 1 {
		t.Fatalf("%d warnings, want 1: %s", n, logs.String())
	}

	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e1") // first Apply: the sweep retries
	waitFor(t, func() bool { return !exists(filepath.Join(mod, stagingDirName, "job-u")) })
	if exists(filepath.Join(mod, "chat", "qwen", "a.gguf")) {
		t.Fatal("the retried undo did not remove the partial install")
	}
}

// writeOrphanIntent places a.gguf (data) in chat/qwen and an orphan staging
// job-u whose intent describes it.
func writeOrphanIntent(t *testing.T, e *uploadEnv, data []byte) {
	t.Helper()
	in := installIntent{PackageID: "spk_job-u", Kind: "model", Category: "chat", Name: "qwen", Files: []intentFile{{RelPath: "a.gguf", Size: int64(len(data)), SHA256: sha(data)}}}
	raw, _ := json.Marshal(in)
	if err := os.MkdirAll(filepath.Join(e.mod, "chat", "qwen"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.mod, "chat", "qwen", "a.gguf"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.mod, stagingDirName, "job-u"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.mod, stagingDirName, "job-u", intentFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testSecret = "the-session-secret"

func secretHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type uploadEnv struct {
	s        *Server
	bin, mod string
}

func newUploadEnvAt(t *testing.T, bin, mod string, free func(string) (uint64, error)) *uploadEnv {
	t.Helper()
	if free == nil {
		free = func(string) (uint64, error) { return 1 << 50, nil }
	}
	s, err := New(Options{BinariesDir: bin, ModelsDir: mod, ListenPort: 8700, freeSpace: free, volumeOf: func(string) string { return "vol" }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &uploadEnv{s: s, bin: bin, mod: mod}
}

func newUploadEnv(t *testing.T) *uploadEnv {
	t.Helper()
	return newUploadEnvAt(t, t.TempDir(), t.TempDir(), nil)
}

func modelSession(job string, files map[string][]byte, order []string, expected bool) transfer.UploadSession {
	u := transfer.UploadSession{
		JobID:        job,
		SecretSHA256: secretHash(testSecret),
		Package:      transfer.PackageSpec{ID: "spk_" + job, Kind: "model", Category: "chat", Name: "qwen"},
	}
	if expected {
		u.ExpectedSHA256 = map[string]string{}
	}
	for _, rel := range order {
		u.Package.Files = append(u.Package.Files, transfer.FileSpec{RelPath: rel, Size: int64(len(files[rel]))})
		if expected {
			u.ExpectedSHA256[rel] = sha(files[rel])
		}
	}
	return u
}

func binarySession(job string, archive []byte) transfer.UploadSession {
	return transfer.UploadSession{
		JobID:          job,
		SecretSHA256:   secretHash(testSecret),
		Package:        transfer.PackageSpec{ID: "spk_" + job, Kind: "binary", Name: "llama", Version: "b1", ArchiveFormat: "zip", Files: []transfer.FileSpec{{RelPath: "b1.zip", Size: int64(len(archive))}}},
		ExpectedSHA256: map[string]string{"b1.zip": sha(archive)},
	}
}

func applyUploads(s *Server, etag string, sessions ...transfer.UploadSession) {
	s.Apply(transfer.Document{ETag: etag, Storage: &transfer.StorageSection{Uploads: sessions}})
}

type putResult struct {
	status int
	body   map[string]any
}

func (r putResult) num(k string) int64 {
	v, _ := r.body[k].(float64)
	return int64(v)
}

func (r putResult) str(k string) string {
	v, _ := r.body[k].(string)
	return v
}

func do(t *testing.T, s *Server, req *http.Request) putResult {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	out := putResult{status: rec.Code, body: map[string]any{}}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

func put(t *testing.T, s *Server, job string, idx int, off int64, body []byte, secret string) putResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/v1/uploads/%s/files/%d?offset=%d", job, idx, off), bytes.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	return do(t, s, req)
}

func status(t *testing.T, s *Server, job, secret string) (int, uploadStatus) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/uploads/"+job, nil)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	var st uploadStatus
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	return rec.Code, st
}

func jobReport(s *Server, job string) (transfer.JobReport, bool) {
	for _, j := range s.Report().Jobs {
		if j.JobID == job {
			return j, true
		}
	}
	return transfer.JobReport{}, false
}

func waitPhase(t *testing.T, s *Server, job string, phases ...string) transfer.JobReport {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		j, ok := jobReport(s, job)
		for _, p := range phases {
			if ok && j.Phase == p {
				return j
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s: phase %q, want one of %v (%+v)", job, j.Phase, phases, j)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestUploadResendOfLastChunkIsIdempotent(t *testing.T) {
	e := newUploadEnv(t)
	data := []byte("0123456789")
	applyUploads(e.s, "e1", modelSession("job-1", map[string][]byte{"a.gguf": data}, []string{"a.gguf"}, true))

	r := put(t, e.s, "job-1", 0, 0, data[:4], testSecret)
	if r.status != 200 || r.num("received_bytes") != 4 {
		t.Fatalf("first chunk: %+v", r)
	}
	// The response was lost; the same chunk again is a no-op.
	r = put(t, e.s, "job-1", 0, 0, data[:4], testSecret)
	if r.status != 200 || r.num("received_bytes") != 4 {
		t.Fatalf("re-send: %+v", r)
	}
	// A different-length chunk at offset 0 is not a re-send.
	r = put(t, e.s, "job-1", 0, 0, data[:3], testSecret)
	if r.status != 409 || r.str("code") != "upload.offset_mismatch" || r.num("received_bytes") != 4 {
		t.Fatalf("different length: %+v", r)
	}
	// Same length, different bytes: not a re-send either.
	r = put(t, e.s, "job-1", 0, 0, []byte("xxxx"), testSecret)
	if r.status != 409 || r.str("code") != "upload.offset_mismatch" {
		t.Fatalf("different bytes: %+v", r)
	}
	if j, _ := jobReport(e.s, "job-1"); j.Phase != transfer.PhaseTransferring || j.BytesDone != 4 || j.BytesTotal != 10 || j.CurrentFile != "a.gguf" {
		t.Fatalf("progress: %+v", j)
	}
	r = put(t, e.s, "job-1", 0, 4, data[4:], testSecret)
	if r.status != 200 || r.num("received_bytes") != 10 || r.body["complete"] != true {
		t.Fatalf("last chunk: %+v", r)
	}
	// The final chunk re-sent after completion is still a no-op.
	if r = put(t, e.s, "job-1", 0, 4, data[4:], testSecret); r.status != 200 || r.num("received_bytes") != 10 {
		t.Fatalf("final re-send: %+v", r)
	}
	j := waitPhase(t, e.s, "job-1", transfer.PhaseDone)
	got, err := os.ReadFile(filepath.Join(e.mod, "chat", "qwen", "a.gguf"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("installed file: %q %v", got, err)
	}
	if j.Result == nil || len(j.Result.Files) != 1 || j.Result.Files[0].SHA256 != sha(data) {
		t.Fatalf("result: %+v", j.Result)
	}
}

func TestUploadResumesAfterAgentRestart(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	data := bytes.Repeat([]byte("abcdefgh"), 1000)
	sess := modelSession("job-r", map[string][]byte{"m.gguf": data}, []string{"m.gguf"}, true)

	e1 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e1.s, "e1", sess)
	if r := put(t, e1.s, "job-r", 0, 0, data[:3000], testSecret); r.status != 200 {
		t.Fatalf("chunk 1: %+v", r)
	}
	if r := put(t, e1.s, "job-r", 0, 3000, data[3000:5000], testSecret); r.status != 200 {
		t.Fatalf("chunk 2: %+v", r)
	}
	e1.s.Close()
	// Garbage past the checkpoint (a torn write) must not survive the restart.
	staged := filepath.Join(mod, stagingDirName, "job-r", "files", "0")
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("torn"))
	_ = f.Close()

	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e1", sess)
	code, st := status(t, e2.s, "job-r", testSecret)
	if code != 200 || st.State != "receiving" || len(st.Files) != 1 || st.Files[0].ReceivedBytes != 5000 {
		t.Fatalf("restored status: %d %+v", code, st)
	}
	if r := put(t, e2.s, "job-r", 0, 5000, data[5000:], testSecret); r.status != 200 || r.body["complete"] != true {
		t.Fatalf("final chunk: %+v", r)
	}
	j := waitPhase(t, e2.s, "job-r", transfer.PhaseDone)
	got, _ := os.ReadFile(filepath.Join(mod, "chat", "qwen", "m.gguf"))
	if sha(got) != sha(data) || j.Result.Files[0].SHA256 != sha(data) {
		t.Fatal("final hash differs from a single pass")
	}

	// A third start with the job still in the document finds the manifest
	// and reports done again instead of asking for the bytes anew.
	e2.s.Close()
	e3 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e3.s, "e1", sess)
	if j := waitPhase(t, e3.s, "job-r", transfer.PhaseDone); j.Result == nil || j.Result.Files[0].SHA256 != sha(data) {
		t.Fatalf("restart after finalize: %+v", j)
	}
}

func TestUploadRejectsWrongSecretAndUnknownSession(t *testing.T) {
	e := newUploadEnv(t)
	applyUploads(e.s, "e1", modelSession("job-1", map[string][]byte{"a": []byte("x")}, []string{"a"}, false))
	if r := put(t, e.s, "job-nope", 0, 0, []byte("x"), testSecret); r.status != 404 || r.str("code") != "upload.session_unknown" {
		t.Fatalf("unknown session: %+v", r)
	}
	if code, _ := status(t, e.s, "job-nope", testSecret); code != 404 {
		t.Fatalf("unknown status: %d", code)
	}
	for _, secret := range []string{"", "wrong", secretHash(testSecret)} {
		r := put(t, e.s, "job-1", 0, 0, []byte("x"), secret)
		if r.status != 401 || r.str("code") != "upload.unauthorized" || len(r.body) != 1 {
			t.Fatalf("secret %q: %+v", secret, r)
		}
		if code, st := status(t, e.s, "job-1", secret); code != 401 || st.Files != nil {
			t.Fatalf("status with secret %q: %d %+v", secret, code, st)
		}
		// Auth is checked before anything about the request is judged.
		if r := put(t, e.s, "job-1", 99, -1, []byte("x"), secret); r.status != 401 {
			t.Fatalf("bad request with secret %q: %+v", secret, r)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/uploads/job-1", nil)
	req.Header.Set("Authorization", "Basic "+testSecret)
	if r := do(t, e.s, req); r.status != 401 {
		t.Fatalf("basic scheme: %+v", r)
	}
	if code, st := status(t, e.s, "job-1", testSecret); code != 200 || st.State != "receiving" {
		t.Fatalf("right secret: %d %+v", code, st)
	}
	if r := put(t, e.s, "job-1", 0, 0, []byte("x"), testSecret); r.status != 200 {
		t.Fatalf("right secret put: %+v", r)
	}
}

func TestUploadMultiFileModelPackage(t *testing.T) {
	e := newUploadEnv(t)
	files := map[string][]byte{"a.gguf": []byte("first file"), "sub/b.bin": []byte("second")}
	order := []string{"a.gguf", "sub/b.bin"}
	applyUploads(e.s, "e1", modelSession("job-m", files, order, true))
	if r := put(t, e.s, "job-m", 0, 0, files["a.gguf"], testSecret); r.status != 200 || r.body["complete"] != true {
		t.Fatalf("file 0: %+v", r)
	}
	if j, _ := jobReport(e.s, "job-m"); j.Phase != transfer.PhaseTransferring {
		t.Fatalf("ready after one file: %+v", j)
	}
	if exists(filepath.Join(e.mod, "chat", "qwen")) {
		t.Fatal("layout written before every file was complete")
	}
	if r := put(t, e.s, "job-m", 1, 0, files["sub/b.bin"], testSecret); r.status != 200 {
		t.Fatalf("file 1: %+v", r)
	}
	j := waitPhase(t, e.s, "job-m", transfer.PhaseDone)
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(e.mod, "chat", "qwen", filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: %q %v", rel, got, err)
		}
	}
	if len(j.Result.Files) != 2 || j.Result.Files[1].RelPath != "sub/b.bin" || j.Result.Files[1].SHA256 != sha(files["sub/b.bin"]) {
		t.Fatalf("result: %+v", j.Result)
	}
	waitFor(t, func() bool { return !exists(filepath.Join(e.mod, stagingDirName, "job-m")) })
	m, ok, err := readCatalogEntry(e.s.mod, "spk_job-m")
	if err != nil || !ok || len(m.Files) != 2 || m.Files[0].MTimeNS == 0 {
		t.Fatalf("manifest: %+v %v %v", m, ok, err)
	}
	if code, st := status(t, e.s, "job-m", testSecret); code != 200 || st.State != "done" {
		t.Fatalf("status: %+v", st)
	}
	inv, _ := e.s.PendingInventory()
	if inv == nil || len(*inv) != 1 || (*inv)[0].PackageID != "spk_job-m" {
		t.Fatalf("inventory: %v", inv)
	}
}

func TestUploadExpectedHashMismatchFails(t *testing.T) {
	e := newUploadEnv(t)
	sess := modelSession("job-h", map[string][]byte{"a": []byte("expected")}, []string{"a"}, true)
	applyUploads(e.s, "e1", sess)
	r := put(t, e.s, "job-h", 0, 0, []byte("tampered"), testSecret)
	if r.status != 409 || r.str("code") != "upload.hash_mismatch" {
		t.Fatalf("mismatch put: %+v", r)
	}
	j := waitPhase(t, e.s, "job-h", transfer.PhaseFailed)
	if j.ErrorCode != "upload.hash_mismatch" {
		t.Fatalf("report: %+v", j)
	}
	if exists(filepath.Join(e.mod, stagingDirName, "job-h")) || exists(filepath.Join(e.mod, "chat", "qwen")) {
		t.Fatal("staging or layout left after a failed upload")
	}
	// It keeps reporting failed, and refuses further chunks.
	applyUploads(e.s, "e2", sess)
	if j := waitPhase(t, e.s, "job-h", transfer.PhaseFailed); j.ErrorCode != "upload.hash_mismatch" {
		t.Fatalf("second report: %+v", j)
	}
	if r := put(t, e.s, "job-h", 0, 0, []byte("x"), testSecret); r.status != 409 || r.str("code") != "upload.session_failed" || r.str("error_code") != "upload.hash_mismatch" {
		t.Fatalf("put after failure: %+v", r)
	}
	if code, st := status(t, e.s, "job-h", testSecret); code != 200 || st.State != "failed" || st.ErrorCode != "upload.hash_mismatch" {
		t.Fatalf("status: %+v", st)
	}
}

func zipOf(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadInvalidArchiveFailsJobAndCleansStaging(t *testing.T) {
	e := newUploadEnv(t)
	archive := zipOf(t, map[string]string{"../x": "evil"})
	applyUploads(e.s, "e1", binarySession("job-z", archive))
	if r := put(t, e.s, "job-z", 0, 0, archive, testSecret); r.status != 200 {
		t.Fatalf("put: %+v", r)
	}
	j := waitPhase(t, e.s, "job-z", transfer.PhaseFailed)
	if j.ErrorCode != "archive.unsafe_path" {
		t.Fatalf("report: %+v", j)
	}
	names, _ := os.ReadDir(e.bin)
	for _, n := range names {
		if n.Name() != stagingDirName && n.Name() != catalogDirName {
			t.Fatalf("binaries dir holds %q", n.Name())
		}
	}
	waitFor(t, func() bool { return !exists(filepath.Join(e.bin, stagingDirName, "job-z")) })
	if exists(filepath.Join(filepath.Dir(e.bin), "x")) {
		t.Fatal("archive entry escaped")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUploadBinaryArchiveInstalls(t *testing.T) {
	e := newUploadEnv(t)
	archive := zipOf(t, map[string]string{"bin/llama-server": "elf"})
	applyUploads(e.s, "e1", binarySession("job-b", archive))
	if r := put(t, e.s, "job-b", 0, 0, archive, testSecret); r.status != 200 {
		t.Fatalf("put: %+v", r)
	}
	j := waitPhase(t, e.s, "job-b", transfer.PhaseDone)
	if got, err := os.ReadFile(filepath.Join(e.bin, "llama", "b1.zip")); err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("archive not installed: %v", err)
	}
	if j.Result.UnpackedBytes != 3 || !strings.Contains(string(j.Result.Entries), "bin/llama-server") {
		t.Fatalf("result: %+v", j.Result)
	}
	m, ok, _ := readCatalogEntry(e.s.bin, "spk_job-b")
	if !ok || m.ArchiveFormat != "zip" || len(m.Files) != 1 || m.Files[0].RelPath != "b1.zip" || m.UnpackedBytes != 3 {
		t.Fatalf("manifest: %+v", m)
	}
	// The installed manifest is deletable by Task 7's rules.
	applyDelete(t, e.s, "job-del", "spk_job-b")
	if exists(filepath.Join(e.bin, "llama", "b1.zip")) {
		t.Fatal("installed binary not deletable")
	}
}

func TestUploadNoSpaceFailsAtSessionStart(t *testing.T) {
	for name, free := range map[string]func(string) (uint64, error){
		"short":   func(string) (uint64, error) { return 10, nil },
		"unknown": func(string) (uint64, error) { return 0, errors.New("statfs failed") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnvAt(t, t.TempDir(), t.TempDir(), free)
			applyUploads(e.s, "e1", modelSession("job-s", map[string][]byte{"a": []byte("abc")}, []string{"a"}, false))
			j, _ := jobReport(e.s, "job-s")
			if j.Phase != transfer.PhaseFailed || j.ErrorCode != "upload.no_space" {
				t.Fatalf("report: %+v", j)
			}
			if exists(filepath.Join(e.mod, stagingDirName, "job-s")) {
				t.Fatal("staging left behind")
			}
			if r := put(t, e.s, "job-s", 0, 0, []byte("a"), testSecret); r.status != 409 || r.str("error_code") != "upload.no_space" {
				t.Fatalf("put: %+v", r)
			}
		})
	}
}

// TestSharedReservationsCountOtherWriters: with an external tracker
// a claim made by another writer on the host (the copy-target installer) is
// counted against the storage server's own jobs.
func TestSharedReservationsCountOtherWriters(t *testing.T) {
	free := func(string) (uint64, error) { return 3 << 30, nil }
	shared := diskspace.NewReservations(free, func(string) string { return "vol" })
	if err := shared.Reserve("copy:other", "/elsewhere", 2<<30); err != nil {
		t.Fatal(err)
	}
	mod := t.TempDir()
	s, err := New(Options{ModelsDir: mod, ListenPort: 8700, Reservations: shared})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	applyUploads(s, "e1", modelSession("job-s", map[string][]byte{"a": []byte("abc")}, []string{"a"}, false))
	if j, _ := jobReport(s, "job-s"); j.Phase != transfer.PhaseFailed || j.ErrorCode != "upload.no_space" {
		t.Fatalf("report with the shared claim: %+v", j)
	}
	shared.Release("copy:other")
	applyUploads(s, "e2", modelSession("job-t", map[string][]byte{"a": []byte("abc")}, []string{"a"}, false))
	if j, _ := jobReport(s, "job-t"); j.Phase == transfer.PhaseFailed {
		t.Fatalf("report after the shared claim was released: %+v", j)
	}
}

func TestUploadSizeAndChunkLimits(t *testing.T) {
	e := newUploadEnv(t)
	applyUploads(e.s, "e1", modelSession("job-l", map[string][]byte{"a": []byte("12345")}, []string{"a"}, false))
	if r := put(t, e.s, "job-l", 0, 0, []byte("123456"), testSecret); r.status != 409 || r.str("code") != "upload.size_exceeded" {
		t.Fatalf("too long: %+v", r)
	}
	// Unknown length that turns out too long: nothing is kept.
	req := httptest.NewRequest(http.MethodPut, "/v1/uploads/job-l/files/0?offset=0", strings.NewReader("1234567"))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+testSecret)
	if r := do(t, e.s, req); r.status != 409 || r.str("code") != "upload.size_exceeded" {
		t.Fatalf("chunked too long: %+v", r)
	}
	big := httptest.NewRequest(http.MethodPut, "/v1/uploads/job-l/files/0?offset=0", bytes.NewReader(make([]byte, UploadChunkBytes+1)))
	big.Header.Set("Authorization", "Bearer "+testSecret)
	if r := do(t, e.s, big); r.status != 413 || r.str("code") != "upload.chunk_too_large" {
		t.Fatalf("chunk too large: %+v", r)
	}
	for _, path := range []string{"/v1/uploads/job-l/files/1?offset=0", "/v1/uploads/job-l/files/x?offset=0", "/v1/uploads/job-l/files/0", "/v1/uploads/job-l/files/0?offset=-1"} {
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader("1"))
		req.Header.Set("Authorization", "Bearer "+testSecret)
		if r := do(t, e.s, req); r.status != 400 || r.str("code") != "upload.invalid_request" {
			t.Fatalf("%s: %+v", path, r)
		}
	}
	if code, st := status(t, e.s, "job-l", testSecret); code != 200 || st.Files[0].ReceivedBytes != 0 {
		t.Fatalf("bytes kept from refused chunks: %+v", st)
	}
	if r := put(t, e.s, "job-l", 0, 0, []byte("12345"), testSecret); r.status != 200 || r.body["complete"] != true {
		t.Fatalf("exact: %+v", r)
	}
}

func TestUploadInvalidSessionSpecs(t *testing.T) {
	cases := map[string]func(*transfer.UploadSession){
		"binary rel_path not its archive": func(u *transfer.UploadSession) {
			u.Package = transfer.PackageSpec{ID: "spk_x", Kind: "binary", Name: "llama", Version: "b1", ArchiveFormat: "zip", Files: []transfer.FileSpec{{RelPath: "other.zip", Size: 1}}}
			u.ExpectedSHA256 = nil
		},
		"unsafe rel_path": func(u *transfer.UploadSession) { u.Package.Files[0].RelPath = "../x" },
		"case duplicate": func(u *transfer.UploadSession) {
			u.Package.Files = []transfer.FileSpec{{RelPath: "A.gguf", Size: 1}, {RelPath: "a.gguf", Size: 1}}
			u.ExpectedSHA256 = nil
		},
		"file is a dir": func(u *transfer.UploadSession) {
			u.Package.Files = []transfer.FileSpec{{RelPath: "lib", Size: 1}, {RelPath: "LIB/x", Size: 1}}
			u.ExpectedSHA256 = nil
		},
		"bad secret hash":    func(u *transfer.UploadSession) { u.SecretSHA256 = "zz" },
		"bad expected hash":  func(u *transfer.UploadSession) { u.ExpectedSHA256["a"] = "ABC" },
		"stray expected":     func(u *transfer.UploadSession) { u.ExpectedSHA256["b"] = sha(nil) },
		"zero size":          func(u *transfer.UploadSession) { u.Package.Files[0].Size = 0 },
		"bad package id":     func(u *transfer.UploadSession) { u.Package.ID = "../p" },
		"unknown category":   func(u *transfer.UploadSession) { u.Package.Category = "music" },
		"model with version": func(u *transfer.UploadSession) { u.Package.Version = "v1" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnv(t)
			sess := modelSession("job-v", map[string][]byte{"a": []byte("x")}, []string{"a"}, true)
			mutate(&sess)
			applyUploads(e.s, "e1", sess)
			j, _ := jobReport(e.s, "job-v")
			if j.Phase != transfer.PhaseFailed || j.ErrorCode != "upload.invalid_session" {
				t.Fatalf("report: %+v", j)
			}
			for _, d := range []string{e.bin, e.mod} {
				if exists(filepath.Join(d, stagingDirName, "job-v")) {
					t.Fatal("staging created for an invalid session")
				}
			}
		})
	}
	// An invalid job id is reported failed and creates no staging anywhere.
	e := newUploadEnv(t)
	sess := modelSession("x", map[string][]byte{"a": []byte("x")}, []string{"a"}, false)
	sess.JobID = "../evil"
	applyUploads(e.s, "e1", sess)
	if j, _ := jobReport(e.s, "../evil"); j.Phase != transfer.PhaseFailed {
		t.Fatalf("invalid job id: %+v", j)
	}
}

func TestUploadRefusesExistingDestination(t *testing.T) {
	e := newUploadEnv(t)
	write(t, filepath.Join(e.mod, "chat", "qwen", "foreign.txt"), 1)
	applyUploads(e.s, "e1", modelSession("job-x", map[string][]byte{"a": []byte("x")}, []string{"a"}, false))
	// Refused at session setup, before a byte is received.
	if j, _ := jobReport(e.s, "job-x"); j.Phase != transfer.PhaseFailed || j.ErrorCode != "storage.package_path_exists" {
		t.Fatalf("report: %+v", j)
	}
	if r := put(t, e.s, "job-x", 0, 0, []byte("x"), testSecret); r.status != 409 || r.str("error_code") != "storage.package_path_exists" {
		t.Fatalf("put: %+v", r)
	}
	if exists(filepath.Join(e.mod, "chat", "qwen", "a")) || !exists(filepath.Join(e.mod, "chat", "qwen", "foreign.txt")) {
		t.Fatal("existing package directory was modified")
	}
	if exists(filepath.Join(e.mod, stagingDirName, "job-x")) {
		t.Fatal("staging created for a refused session")
	}

	// A binary: the version's archive exists; a sibling version is fine.
	write(t, filepath.Join(e.bin, "llama", "b1.zip"), 1)
	archive := zipOf(t, map[string]string{"f": "x"})
	applyUploads(e.s, "e2", binarySession("job-y", archive))
	if j, _ := jobReport(e.s, "job-y"); j.ErrorCode != "storage.package_path_exists" {
		t.Fatalf("binary report: %+v", j)
	}
	if fi, _ := os.Stat(filepath.Join(e.bin, "llama", "b1.zip")); fi == nil || fi.Size() != 1 {
		t.Fatal("existing archive overwritten")
	}
	sib := binarySession("job-z", archive)
	sib.Package.Version, sib.Package.Files[0].RelPath = "b2", "b2.zip"
	sib.ExpectedSHA256 = map[string]string{"b2.zip": sha(archive)}
	applyUploads(e.s, "e3", sib)
	put(t, e.s, "job-z", 0, 0, archive, testSecret)
	waitPhase(t, e.s, "job-z", transfer.PhaseDone)
}

// Two sessions for the same <category>/<name> both pass setup (nothing is
// installed yet); their installs are serialized and the second one finds the
// place taken. The winner's bytes and manifest stay intact.
func TestUploadConcurrentInstallsIntoOnePathOneWins(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	e := newUploadEnvAt(t, bin, mod, nil)
	// Widen the check-to-rename window: without the install lock both
	// installs would pass their checks before either moved a file.
	e.s.opts.hooks.afterDestCheck = func(string) { time.Sleep(50 * time.Millisecond) }
	a, b := []byte("AAAAAAAA"), []byte("BBBBBBBB")
	s1 := modelSession("job-1", map[string][]byte{"model.gguf": a}, []string{"model.gguf"}, true)
	s2 := modelSession("job-2", map[string][]byte{"model.gguf": b}, []string{"model.gguf"}, true)
	applyUploads(e.s, "e1", s1, s2)
	var wg sync.WaitGroup
	for _, c := range []struct {
		job  string
		data []byte
	}{{"job-1", a}, {"job-2", b}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			put(t, e.s, c.job, 0, 0, c.data, testSecret)
		}()
	}
	wg.Wait()
	j1 := waitPhase(t, e.s, "job-1", transfer.PhaseDone, transfer.PhaseFailed)
	j2 := waitPhase(t, e.s, "job-2", transfer.PhaseDone, transfer.PhaseFailed)
	winner, loser, data := j1, j2, a
	if j2.Phase == transfer.PhaseDone {
		winner, loser, data = j2, j1, b
	}
	if winner.Phase != transfer.PhaseDone || loser.Phase != transfer.PhaseFailed || loser.ErrorCode != "storage.package_path_exists" {
		t.Fatalf("outcomes: %+v / %+v", j1, j2)
	}
	got, _ := os.ReadFile(filepath.Join(mod, "chat", "qwen", "model.gguf"))
	if !bytes.Equal(got, data) {
		t.Fatalf("installed bytes %q are not the winner's %q", got, data)
	}
	m, ok, _ := readCatalogEntry(e.s.mod, "spk_"+winner.JobID)
	if !ok || m.Files[0].SHA256 != sha(data) {
		t.Fatalf("winner manifest: %+v", m)
	}
	if _, ok, _ := readCatalogEntry(e.s.mod, "spk_"+loser.JobID); ok {
		t.Fatal("loser wrote a manifest")
	}
}

// The agent stops between the renames and the manifest. A restart finds the
// install intent and completes the install without new bytes.
func TestUploadInterruptedInstallIsCompletedFromIntent(t *testing.T) {
	files := map[string][]byte{"a.gguf": []byte("first"), "sub/b.bin": []byte("second")}
	order := []string{"a.gguf", "sub/b.bin"}
	for name, crashAt := range map[string]int{"after all renames": 1, "after the first rename": 0} {
		t.Run(name, func(t *testing.T) {
			bin, mod := t.TempDir(), t.TempDir()
			sess := modelSession("job-i", files, order, true)
			e1 := newUploadEnvAt(t, bin, mod, nil)
			e1.s.opts.hooks.crashAfterRename = func(_ string, i int) bool { return i == crashAt }
			applyUploads(e1.s, "e1", sess)
			for i, rel := range order {
				put(t, e1.s, "job-i", i, 0, files[rel], testSecret)
			}
			waitPhase(t, e1.s, "job-i", transfer.PhaseInstalling)
			e1.s.Close()
			if exists(filepath.Join(mod, catalogDirName, "spk_job-i.json")) {
				t.Fatal("manifest written despite the simulated crash")
			}

			e2 := newUploadEnvAt(t, bin, mod, func(string) (uint64, error) { return 0, nil })
			applyUploads(e2.s, "e1", sess)
			j := waitPhase(t, e2.s, "job-i", transfer.PhaseDone, transfer.PhaseFailed)
			if j.Phase != transfer.PhaseDone || len(j.Result.Files) != 2 {
				t.Fatalf("recovery: %+v", j)
			}
			for rel, want := range files {
				if got, _ := os.ReadFile(filepath.Join(mod, "chat", "qwen", filepath.FromSlash(rel))); !bytes.Equal(got, want) {
					t.Fatalf("%s: %q", rel, got)
				}
			}
			if m, ok, _ := readCatalogEntry(e2.s.mod, "spk_job-i"); !ok || len(m.Files) != 2 {
				t.Fatalf("manifest: %+v", m)
			}
			waitFor(t, func() bool { return !exists(filepath.Join(mod, stagingDirName, "job-i")) })
		})
	}
}

func TestUploadInterruptedInstallWithForeignDestinationFails(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	data := []byte("original")
	sess := modelSession("job-f", map[string][]byte{"a": data}, []string{"a"}, true)
	e1 := newUploadEnvAt(t, bin, mod, nil)
	e1.s.opts.hooks.crashAfterRename = func(string, int) bool { return true }
	applyUploads(e1.s, "e1", sess)
	put(t, e1.s, "job-f", 0, 0, data, testSecret)
	waitPhase(t, e1.s, "job-f", transfer.PhaseInstalling)
	e1.s.Close()
	// Same size, other bytes: not ours.
	if err := os.WriteFile(filepath.Join(mod, "chat", "qwen", "a"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e1", sess)
	if j := waitPhase(t, e2.s, "job-f", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseFailed || j.ErrorCode != "storage.package_path_exists" {
		t.Fatalf("report: %+v", j)
	}
	if exists(filepath.Join(mod, catalogDirName, "spk_job-f.json")) {
		t.Fatal("manifest written over foreign bytes")
	}
}

// A fully staged upload needs no space for its renames: a start on a full
// volume finalizes it instead of failing with upload.no_space.
func TestUploadFullyStagedNeedsNoReservation(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	files := map[string][]byte{"a": []byte("abc"), "b": []byte("defg")}
	sess := modelSession("job-n", files, []string{"a", "b"}, true)
	// Stage both files as an earlier run would have (checkpointed).
	root, err := os.OpenRoot(mod)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll(stagingDirName+"/job-n/files", 0o700); err != nil {
		t.Fatal(err)
	}
	for i, rel := range []string{"a", "b"} {
		rf, err := resumable.OpenIn(root, fmt.Sprintf("%s/job-n/files/%d", stagingDirName, i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rf.Write(files[rel]); err != nil {
			t.Fatal(err)
		}
		if err := rf.Checkpoint(); err != nil {
			t.Fatal(err)
		}
		_ = rf.Close()
	}
	_ = root.Close()
	e := newUploadEnvAt(t, bin, mod, func(string) (uint64, error) { return 0, nil })
	applyUploads(e.s, "e1", sess)
	if j := waitPhase(t, e.s, "job-n", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", j)
	}
}

// A chunk being written while another file fails the session is answered
// with upload.session_failed, not 200.
func TestUploadChunkAfterConcurrentFailureReportsSessionFailed(t *testing.T) {
	e := newUploadEnv(t)
	applyUploads(e.s, "e1", modelSession("job-p", map[string][]byte{"a": []byte("abcdef"), "b": []byte("x")}, []string{"a", "b"}, false))
	e.s.mu.Lock()
	u := e.s.uploads["job-p"]
	e.s.mu.Unlock()
	if !u.begin() {
		t.Fatal("begin")
	}
	body := &failingDuringRead{r: bytes.NewReader([]byte("abc")), fail: func() {
		u.mu.Lock()
		u.failLocked(errUploadHashMismatch, "other file")
		u.mu.Unlock()
	}}
	res, _ := e.s.putChunk(u, u.files[0], 0, body, 3)
	u.end()
	if res.status != 409 || res.code != "upload.session_failed" || res.jobCode != "upload.hash_mismatch" {
		t.Fatalf("got %+v", res)
	}
}

type failingDuringRead struct {
	r    io.Reader
	fail func()
	once sync.Once
}

func (f *failingDuringRead) Read(p []byte) (int, error) {
	f.once.Do(f.fail)
	return f.r.Read(p)
}

func TestUploadSessionWithoutSecretRefusesEveryBearer(t *testing.T) {
	e := newUploadEnv(t)
	sess := modelSession("job-w", map[string][]byte{"a": []byte("x")}, []string{"a"}, false)
	sess.SecretSHA256 = ""
	applyUploads(e.s, "e1", sess)
	for _, tok := range []string{testSecret, "", "x"} {
		if code, _ := status(t, e.s, "job-w", tok); code != 401 {
			t.Fatalf("token %q: %d", tok, code)
		}
	}
}

func TestRateMeter(t *testing.T) {
	var m rateMeter
	t0 := time.Unix(1000, 0)
	if m.value(t0) != 0 {
		t.Fatal("rate before any chunk")
	}
	// First chunk: 1 MB over its own 1 s transfer.
	m.add(t0, t0.Add(time.Second), 1_000_000)
	if v := m.value(t0.Add(time.Second)); v != 1_000_000 {
		t.Fatalf("seed: %d", v)
	}
	now := t0.Add(time.Second)
	// Then 2 MB/s for 15 s: the EWMA approaches 2 MB/s.
	for i := 0; i < 15; i++ {
		start := now
		now = now.Add(time.Second)
		m.add(start, now, 2_000_000)
	}
	v := m.value(now)
	if v < 1_900_000 || v > 2_000_000 {
		t.Fatalf("converged: %d", v)
	}
	// Within the idle grace nothing decays; well past it the rate fades.
	if m.value(now.Add(rateIdleGrace)) != v {
		t.Fatal("decayed within the grace")
	}
	if late := m.value(now.Add(30 * time.Second)); late*20 > v {
		t.Fatalf("no decay while idle: %d", late)
	}
}

func TestUploadReportCarriesRate(t *testing.T) {
	e := newUploadEnv(t)
	applyUploads(e.s, "e1", modelSession("job-t", map[string][]byte{"a": make([]byte, 1000)}, []string{"a"}, false))
	if j, _ := jobReport(e.s, "job-t"); j.RateBPS != 0 {
		t.Fatalf("rate before data: %+v", j)
	}
	put(t, e.s, "job-t", 0, 0, make([]byte, 500), testSecret)
	if j, _ := jobReport(e.s, "job-t"); j.Phase != transfer.PhaseTransferring || j.RateBPS <= 0 {
		t.Fatalf("rate while receiving: %+v", j)
	}
	put(t, e.s, "job-t", 0, 500, make([]byte, 500), testSecret)
	if j := waitPhase(t, e.s, "job-t", transfer.PhaseDone); j.RateBPS != 0 {
		t.Fatalf("rate after done: %+v", j)
	}
}

func TestUploadLeavingDocumentDropsStagingAndRefusesPuts(t *testing.T) {
	e := newUploadEnv(t)
	applyUploads(e.s, "e1", modelSession("job-g", map[string][]byte{"a": []byte("abcdef")}, []string{"a"}, false))
	if r := put(t, e.s, "job-g", 0, 0, []byte("abc"), testSecret); r.status != 200 {
		t.Fatalf("put: %+v", r)
	}
	applyUploads(e.s, "e2")
	if exists(filepath.Join(e.mod, stagingDirName, "job-g")) {
		t.Fatal("staging survived the session leaving")
	}
	if r := put(t, e.s, "job-g", 0, 3, []byte("def"), testSecret); r.status != 404 {
		t.Fatalf("put after leaving: %+v", r)
	}
	if exists(filepath.Join(e.mod, stagingDirName, "job-g")) {
		t.Fatal("a late PUT resurrected staging")
	}
	if _, ok := jobReport(e.s, "job-g"); ok {
		t.Fatal("job still reported")
	}
}

// A PUT in flight while the session leaves finishes, and the staging goes
// only after it; nothing it wrote survives.
func TestUploadPutRacingLeaveDoesNotResurrectStaging(t *testing.T) {
	e := newUploadEnv(t)
	applyUploads(e.s, "e1", modelSession("job-q", map[string][]byte{"a": make([]byte, 1<<20)}, []string{"a"}, false))
	e.s.mu.Lock()
	u := e.s.uploads["job-q"]
	e.s.mu.Unlock()
	if !u.begin() { // a PUT that already started
		t.Fatal("begin")
	}
	applyUploads(e.s, "e2")
	if !exists(filepath.Join(e.mod, stagingDirName, "job-q")) {
		t.Fatal("staging removed under a running operation")
	}
	f := u.files[0]
	f.slot <- struct{}{}
	res, _ := e.s.putChunk(u, f, 0, bytes.NewReader([]byte("abc")), 3)
	<-f.slot
	if res.status != 200 {
		t.Fatalf("in-flight chunk: %+v", res)
	}
	u.end()
	if exists(filepath.Join(e.mod, stagingDirName, "job-q")) {
		t.Fatal("staging survived after the last operation ended")
	}
}

func TestUploadConcurrentPutsToOneFileDoNotInterleave(t *testing.T) {
	e := newUploadEnv(t)
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	applyUploads(e.s, "e1", modelSession("job-c", map[string][]byte{"a": data}, []string{"a"}, true))
	const chunk = 4096
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				_, st := status(t, e.s, "job-c", testSecret)
				if st.State != "receiving" || st.Files[0].Complete {
					return
				}
				off := st.Files[0].ReceivedBytes
				end := min(off+chunk, int64(len(data)))
				put(t, e.s, "job-c", 0, off, data[off:end], testSecret)
			}
		}()
	}
	wg.Wait()
	waitPhase(t, e.s, "job-c", transfer.PhaseDone)
	got, _ := os.ReadFile(filepath.Join(e.mod, "chat", "qwen", "a"))
	if !bytes.Equal(got, data) {
		t.Fatal("concurrent PUTs corrupted the file")
	}
}

func TestUploadStagingNamesDoNotCollide(t *testing.T) {
	e := newUploadEnv(t)
	files := map[string][]byte{"x": []byte("data of x"), "x.state": []byte("data of x.state"), "x.part": []byte("p"), "a": []byte("a"), "a.part/b": []byte("b"), "a.part.state/x": []byte("c")}
	order := []string{"x", "x.state", "x.part", "a", "a.part/b", "a.part.state/x"}
	applyUploads(e.s, "e1", modelSession("job-n", files, order, true))
	for i, rel := range order {
		if r := put(t, e.s, "job-n", i, 0, files[rel], testSecret); r.status != 200 {
			t.Fatalf("%s: %+v", rel, r)
		}
	}
	waitPhase(t, e.s, "job-n", transfer.PhaseDone)
	for rel, want := range files {
		if got, _ := os.ReadFile(filepath.Join(e.mod, "chat", "qwen", rel)); !bytes.Equal(got, want) {
			t.Fatalf("%s: %q", rel, got)
		}
	}
}

func TestUploadChunkedBodyOverLimitIs413(t *testing.T) {
	e := newUploadEnv(t)
	sess := modelSession("job-k", map[string][]byte{"a": nil}, []string{"a"}, false)
	sess.Package.Files[0].Size = UploadChunkBytes * 2
	applyUploads(e.s, "e1", sess)
	req := httptest.NewRequest(http.MethodPut, "/v1/uploads/job-k/files/0?offset=0", bytes.NewReader(make([]byte, UploadChunkBytes+1)))
	req.ContentLength = -1 // no length: only the body cap can catch it
	req.Header.Set("Authorization", "Bearer "+testSecret)
	if r := do(t, e.s, req); r.status != 413 || r.str("code") != "upload.chunk_too_large" {
		t.Fatalf("got %+v", r)
	}
	if _, st := status(t, e.s, "job-k", testSecret); st.Files[0].ReceivedBytes != 0 {
		t.Fatalf("bytes of a refused chunk were kept: %+v", st)
	}
}

func TestIsNoSpace(t *testing.T) {
	if !isNoSpace(&os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}) {
		t.Fatal("ENOSPC not recognised")
	}
	if isNoSpace(&os.PathError{Op: "write", Path: "x", Err: syscall.EIO}) || isNoSpace(errors.New("x")) {
		t.Fatal("other errors taken for a full disk")
	}
}

func TestRemoveEmptyDirsKeepsForeignFiles(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	write(t, filepath.Join(dir, "chat", "m", "keep", "foreign"), 1)
	if err := os.MkdirAll(filepath.Join(dir, "chat", "m", "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	removeEmptyDirs(root, "chat/m", []string{"chat/m/a/b/f", "chat/m/keep/g"})
	if exists(filepath.Join(dir, "chat", "m", "a")) || !exists(filepath.Join(dir, "chat", "m", "keep", "foreign")) {
		t.Fatal("wrong directories removed")
	}
}

func TestUploadReportsDescriptorAndReReportCarriesIt(t *testing.T) {
	e := newUploadEnv(t)
	desc := `{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":["bin/run"],"network":true}`
	archive := zipOf(t, map[string]string{"op-package.json": desc, "install.sh": "#!/bin/sh\n", "bin/run": "x"})
	applyUploads(e.s, "e1", binarySession("job-d", archive))
	if r := put(t, e.s, "job-d", 0, 0, archive, testSecret); r.status != 200 {
		t.Fatalf("put: %+v", r)
	}
	j := waitPhase(t, e.s, "job-d", transfer.PhaseDone)
	want := &pkgfmt.Descriptor{Platform: pkgfmt.PlatformLinuxX8664, InstallScript: "install.sh", Entrypoints: []string{"bin/run"}, Network: true}
	if !reflect.DeepEqual(j.Result.Descriptor, want) {
		t.Fatalf("result descriptor: %+v", j.Result.Descriptor)
	}
	m, ok, _ := readCatalogEntry(e.s.bin, "spk_job-d")
	if !ok || !reflect.DeepEqual(m.Descriptor, want) {
		t.Fatalf("manifest descriptor: %+v", m.Descriptor)
	}
	// An idempotent re-report (restart after the install) carries it again.
	u := e.s.newUploadSession(binarySession("job-d", archive))
	if u.state != uploadDone || !reflect.DeepEqual(u.result.Descriptor, want) {
		t.Fatalf("re-report: state %v result %+v", u.state, u.result)
	}
}

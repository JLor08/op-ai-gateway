// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"testing"
)

func newTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	bin, mod := t.TempDir(), t.TempDir()
	s, err := New(Options{BinariesDir: bin, ModelsDir: mod, ListenPort: 8700, MaxConcurrent: 2, MaxTransferMbps: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, bin, mod
}

func write(t *testing.T, p string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

func addModel(t *testing.T, s *Server, mod, id, name string, files map[string]int) {
	t.Helper()
	e := catalogEntry{ID: id, Kind: "model", Category: "chat", Name: name}
	for rel, n := range files {
		write(t, filepath.Join(mod, "chat", name, filepath.FromSlash(rel)), n)
		e.Files = append(e.Files, catalogFile{RelPath: rel, Size: int64(n)})
	}
	if err := writeCatalogEntry(s.mod, e); err != nil {
		t.Fatal(err)
	}
}

func TestInventoryReportsMissingAndTruncated(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a.gguf": 10})
	addModel(t, s, mod, "m2", "two", map[string]int{"b.gguf": 10})
	s.rescan()
	p, delivered := s.PendingInventory()
	if p == nil || len(*p) != 2 {
		t.Fatalf("first pending: %v", p)
	}
	delivered()
	if p, _ := s.PendingInventory(); p != nil {
		t.Fatal("pending after delivery without change")
	}
	if err := os.Remove(filepath.Join(mod, "chat", "one", "a.gguf")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(mod, "chat", "two", "b.gguf"), 4)
	s.rescan()
	p, delivered = s.PendingInventory()
	if p == nil {
		t.Fatal("change not reported")
	}
	got := map[string]int64{}
	for _, pk := range *p {
		got[pk.PackageID] = pk.Files[0].Size
	}
	if got["m1"] != -1 || got["m2"] != 4 {
		t.Fatalf("sizes: %v", got)
	}
	delivered()
	s.ResendInventory()
	if p, _ := s.PendingInventory(); p == nil {
		t.Fatal("resend did not re-arm")
	}
}

// applyDelete applies a document holding one delete and waits for its
// outcome (deletes run in the background).
func applyDelete(t *testing.T, s *Server, job, pkg string) {
	t.Helper()
	s.Apply(transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Deletes: []transfer.PackageDelete{{JobID: job, PackageID: pkg}}}})
	waitPhase(t, s, job, transfer.PhaseDone, transfer.PhaseFailed)
}

func TestDeleteRemovesOnlyManifestFiles(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a.gguf": 5, "sub/b.bin": 5})
	foreign := filepath.Join(mod, "chat", "one", "keep.txt")
	write(t, foreign, 1)
	applyDelete(t, s, "job-1", "m1")
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign file removed: %v", err)
	}
	for _, p := range []string{"a.gguf", "sub"} {
		if _, err := os.Lstat(filepath.Join(mod, "chat", "one", p)); err == nil {
			t.Errorf("%s survived", p)
		}
	}
	if _, err := os.Stat(filepath.Join(mod, catalogDirName, "m1.json")); err == nil {
		t.Fatal("manifest survived")
	}
	r := s.Report()
	if len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", r)
	}
}

func TestDeleteRemovesEmptyDirsUpToBoundary(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a/b/c.bin": 5})
	write(t, filepath.Join(mod, "chat", "other", "x"), 1)
	applyDelete(t, s, "job-1", "m1")
	if _, err := os.Lstat(filepath.Join(mod, "chat", "one")); err == nil {
		t.Fatal("package dir survived")
	}
	if _, err := os.Stat(filepath.Join(mod, "chat")); err != nil {
		t.Fatal("category dir above the boundary was removed")
	}
	if _, err := os.Stat(filepath.Join(mod, catalogDirName, "m1.json")); err == nil {
		t.Fatal("manifest survived")
	}
}

func TestDeleteBinaryPackage(t *testing.T) {
	s, bin, _ := newTestServer(t)
	write(t, filepath.Join(bin, "llama.cpp", "b1.zip"), 3)
	write(t, filepath.Join(bin, "llama.cpp", "b2.zip"), 3)
	if err := writeCatalogEntry(s.bin, catalogEntry{ID: "b1", Kind: "binary", Name: "llama.cpp", Version: "b1", ArchiveFormat: "zip", Files: []catalogFile{{RelPath: "b1.zip"}}}); err != nil {
		t.Fatal(err)
	}
	applyDelete(t, s, "job-1", "b1")
	if _, err := os.Stat(filepath.Join(bin, "llama.cpp", "b1.zip")); err == nil {
		t.Fatal("b1 survived")
	}
	if _, err := os.Stat(filepath.Join(bin, "llama.cpp", "b2.zip")); err != nil {
		t.Fatal("sibling version removed")
	}
}

func TestDeleteUnknownPackageIsDone(t *testing.T) {
	s, _, _ := newTestServer(t)
	applyDelete(t, s, "job-1", "ghost")
	r := s.Report()
	if len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", r)
	}
	// An invalid id fails rather than touching a path.
	applyDelete(t, s, "job-2", "../x")
	found := false
	for _, j := range s.Report().Jobs {
		if j.JobID == "job-2" {
			found = true
			if j.Phase != transfer.PhaseFailed || j.ErrorCode != "storage.delete_failed" {
				t.Fatalf("invalid id: %+v", j)
			}
		}
	}
	if !found {
		t.Fatal("job-2 missing from the report")
	}
	// A job leaving the document leaves the report.
	s.Apply(transfer.Document{ETag: "e2", Storage: &transfer.StorageSection{}})
	if len(s.Report().Jobs) != 0 {
		t.Fatal("outcome kept after job left document")
	}
}

func TestDeleteRefusesTamperedManifest(t *testing.T) {
	s, _, mod := newTestServer(t)
	victim := filepath.Join(filepath.Dir(mod), "victim.txt")
	write(t, victim, 1)
	e := catalogEntry{ID: "evil", Kind: "model", Category: "chat", Name: "x", Files: []catalogFile{{RelPath: "../../../victim"}}}
	if err := writeCatalogEntry(s.mod, e); err != nil {
		t.Fatal(err)
	}
	applyDelete(t, s, "job-1", "evil")
	if r := s.Report(); len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseFailed {
		t.Fatalf("tampered manifest not refused: %+v", r)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("file outside the package removed")
	}
}

func TestStorageStartupRemovesOnlyOrphanStaging(t *testing.T) {
	s, _, mod := newTestServer(t)
	write(t, filepath.Join(mod, stagingDirName, "job-keep", "f"), 1)
	write(t, filepath.Join(mod, stagingDirName, "job-orphan", "f"), 1)
	write(t, filepath.Join(mod, stagingDirName, "NotAJobID", "f"), 1)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(mod, stagingDirName, "job-link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	write(t, filepath.Join(outside, "precious"), 1)
	doc := transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Uploads: []transfer.UploadSession{{JobID: "job-keep"}}}}
	s.Apply(doc)
	st := func(n string) bool { _, err := os.Lstat(filepath.Join(mod, stagingDirName, n)); return err == nil }
	if !st("job-keep") || st("job-orphan") || !st("NotAJobID") || !st("job-link") {
		t.Fatalf("keep=%v orphan=%v notjob=%v link=%v", st("job-keep"), st("job-orphan"), st("NotAJobID"), st("job-link"))
	}
	if _, err := os.Stat(filepath.Join(outside, "precious")); err != nil {
		t.Fatal("symlink target touched")
	}
	// A later orphan is not swept by Apply 2 sweeping, but a job leaving is.
	write(t, filepath.Join(mod, stagingDirName, "job-late", "f"), 1)
	s.Apply(doc)
	if !st("job-late") {
		t.Fatal("non-first Apply swept an unrelated directory")
	}
	s.Apply(transfer.Document{ETag: "e2", Storage: &transfer.StorageSection{}})
	if st("job-keep") {
		t.Fatal("staging of a job that left the document survived")
	}
}

func TestDeleteRefusesBinaryManifestNotPinnedToItsArchive(t *testing.T) {
	s, bin, _ := newTestServer(t)
	write(t, filepath.Join(bin, "llama", "b1.zip"), 1)
	write(t, filepath.Join(bin, "llama", "b2.zip"), 1)
	// Each manifest is deleted on its own and asserted right away, so the
	// outcome never depends on map iteration order.
	for _, c := range []struct {
		id    string
		files []catalogFile
	}{
		{"spk_extra", []catalogFile{{RelPath: "b1.zip"}, {RelPath: "b2.zip"}}},
		{"spk_other", []catalogFile{{RelPath: "b2.zip"}}},
		{"spk_sub", []catalogFile{{RelPath: "sub/b1.zip"}}},
	} {
		e := catalogEntry{ID: c.id, Kind: "binary", Name: "llama", Version: "b1", ArchiveFormat: "zip", Files: c.files}
		if err := writeCatalogEntry(s.bin, e); err != nil {
			t.Fatal(err)
		}
		applyDelete(t, s, "sjb_"+c.id, c.id)
		r := s.Report()
		if len(r.Jobs) != 1 || r.Jobs[0].JobID != "sjb_"+c.id || r.Jobs[0].Phase != transfer.PhaseFailed {
			t.Errorf("%s: %+v", c.id, r.Jobs)
		}
		for _, f := range []string{"b1.zip", "b2.zip"} {
			if _, err := os.Stat(filepath.Join(bin, "llama", f)); err != nil {
				t.Fatalf("%s: %s removed", c.id, f)
			}
		}
	}
}

func TestGatewayIDsAreValid(t *testing.T) {
	for _, id := range []string{"spk_0123456789abcdef0123456789abcdef", "sjb_0123456789abcdef0123456789abcdef", "job-1", "a"} {
		if !ValidID(id) {
			t.Errorf("%q refused", id)
		}
	}
	long := make([]byte, 65)
	for i := range long {
		long[i] = 'a'
	}
	for _, id := range []string{"../x", "A", ".x", "", "_x", "-x", "a/b", "a b", string(long)} {
		if ValidID(id) {
			t.Errorf("%q accepted", id)
		}
	}
}

func TestSjbStagingSweptAndSpkManifestWritten(t *testing.T) {
	s, _, mod := newTestServer(t)
	orphan := "sjb_0123456789abcdef0123456789abcdef"
	write(t, filepath.Join(mod, stagingDirName, orphan, "f"), 1)
	s.Apply(transfer.Document{ETag: "e", Storage: &transfer.StorageSection{}})
	if _, err := os.Lstat(filepath.Join(mod, stagingDirName, orphan)); err == nil {
		t.Fatal("sjb_ staging not swept")
	}
	id := "spk_0123456789abcdef0123456789abcdef"
	if err := writeCatalogEntry(s.mod, catalogEntry{ID: id, Kind: "model", Category: "chat", Name: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := readCatalogEntry(s.mod, id); err != nil || !ok {
		t.Fatalf("spk_ manifest: %v %v", ok, err)
	}
}

func TestStorageServerThroughDriverSweepsFromCache(t *testing.T) {
	s, _, mod := newTestServer(t)
	keep, orphan := "sjb_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sjb_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	write(t, filepath.Join(mod, stagingDirName, keep, "f"), 1)
	write(t, filepath.Join(mod, stagingDirName, orphan, "f"), 1)
	cache := filepath.Join(t.TempDir(), "transfers.json")
	doc := `{"etag":"e1","storage":{"uploads":[{"job_id":"` + keep + `","secret_sha256":"x","package":{}}],"hf_lists":[],"hf_imports":[],"deletes":[]}}`
	if err := os.WriteFile(cache, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	// The gateway is unreachable: only the cached document exists.
	src := transfer.NewGatewaySource("http://127.0.0.1:1", "tok", nil, cache, nil)
	d := transfer.NewDriver(src, func(context.Context) bool { return true }, s)
	d.Sync(context.Background(), nil)
	if !d.Applied() {
		t.Fatal("cached document not applied")
	}
	st := func(n string) bool { _, err := os.Lstat(filepath.Join(mod, stagingDirName, n)); return err == nil }
	if !st(keep) || st(orphan) {
		t.Fatalf("keep=%v orphan=%v", st(keep), st(orphan))
	}
}

func TestCapsReflectConfig(t *testing.T) {
	t.Setenv("TEST_HF_TOKEN_X", "secret")
	loaded := false
	s, err := New(Options{ModelsDir: t.TempDir(), ListenPort: 9000, HFTokenEnv: "TEST_HF_TOKEN_X", MaxConcurrent: 3, MaxTransferMbps: 50, LeafLoaded: func() bool { return loaded }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := s.Caps()
	if c.BinariesDir || !c.ModelsDir || c.ListenPort != 9000 || c.Listening || c.TLS || !c.HFTokenConfigured || c.MaxConcurrentTransfers != 3 || c.MaxTransferMbps != 50 {
		t.Fatalf("caps: %+v", c)
	}
	// TLS reports what the listener serves, not merely that a leaf exists:
	// no listener runs here.
	loaded = true
	if s.Caps().TLS {
		t.Fatal("tls reported without a TLS listener")
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("empty options accepted")
	}
}

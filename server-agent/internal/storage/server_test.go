// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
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

func applyDelete(s *Server, job, pkg string) {
	s.Apply(transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Deletes: []transfer.PackageDelete{{JobID: job, PackageID: pkg}}}})
}

func TestDeleteRemovesOnlyManifestFiles(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a.gguf": 5, "sub/b.bin": 5})
	foreign := filepath.Join(mod, "chat", "one", "keep.txt")
	write(t, foreign, 1)
	applyDelete(s, "job-1", "m1")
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
	applyDelete(s, "job-1", "m1")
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
	applyDelete(s, "job-1", "b1")
	if _, err := os.Stat(filepath.Join(bin, "llama.cpp", "b1.zip")); err == nil {
		t.Fatal("b1 survived")
	}
	if _, err := os.Stat(filepath.Join(bin, "llama.cpp", "b2.zip")); err != nil {
		t.Fatal("sibling version removed")
	}
}

func TestDeleteUnknownPackageIsDone(t *testing.T) {
	s, _, _ := newTestServer(t)
	applyDelete(s, "job-1", "ghost")
	r := s.Report()
	if len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", r)
	}
	// An invalid id fails rather than touching a path.
	applyDelete(s, "job-2", "../x")
	for _, j := range s.Report().Jobs {
		if j.JobID == "job-2" && (j.Phase != transfer.PhaseFailed || j.ErrorCode != "storage.delete_failed") {
			t.Fatalf("invalid id: %+v", j)
		}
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
	applyDelete(s, "job-1", "evil")
	if r := s.Report(); r.Jobs[0].Phase != transfer.PhaseFailed {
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
	loaded = true
	if !s.Caps().TLS {
		t.Fatal("tls not live")
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("empty options accepted")
	}
}

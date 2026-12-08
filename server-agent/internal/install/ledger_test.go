// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type ledgerEnv struct {
	state, bins, models string
}

func newLedgerEnv(t *testing.T) ledgerEnv {
	t.Helper()
	root := t.TempDir()
	e := ledgerEnv{filepath.Join(root, "state"), filepath.Join(root, "bins"), filepath.Join(root, "models")}
	for _, d := range []string{e.state, e.bins, e.models} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e ledgerEnv) ledgerPath() string { return filepath.Join(e.state, "ledger.json") }

func (e ledgerEnv) open(t *testing.T) *Ledger {
	t.Helper()
	return OpenLedger(e.ledgerPath(), e.bins, e.models, t.Logf)
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// writePackage writes a binary package (exe + lib) below dir/name and returns
// its record.
func writePackage(t *testing.T, dir, job string, at time.Time) Record {
	t.Helper()
	pkg := filepath.Join(dir, "llama", "v1")
	if err := os.MkdirAll(filepath.Join(pkg, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe, lib := []byte("exe-bytes-"+job), []byte("lib-bytes-"+job)
	if err := os.WriteFile(filepath.Join(pkg, "bin", "server"), exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "lib.so"), lib, 0o644); err != nil {
		t.Fatal(err)
	}
	return Record{
		JobID: job, PackageID: "p-" + job, Kind: "binary", Category: "llama", Name: "llama", Version: "v1",
		Digest: "d", Path: pkg, InstalledAt: at,
		Files: []RecordFile{
			{RelPath: "bin/server", Size: int64(len(exe)), SHA256: shaHex(exe), Executable: true},
			{RelPath: "lib.so", Size: int64(len(lib)), SHA256: shaHex(lib)},
		},
	}
}

func TestLedgerAddPersistsAndReloads(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(e.ledgerPath())
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
		}
	}
	got := e.open(t).Records()
	if len(got) != 1 || got[0].JobID != "j1" || got[0].Path != rec.Path || len(got[0].Files) != 2 || !got[0].Files[0].Executable {
		t.Fatalf("reloaded = %+v", got)
	}
	if err := l.Remove("j1"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.open(t).Records()); n != 0 {
		t.Fatalf("after Remove %d records", n)
	}
}

func TestLedgerCorruptAllowsNothing(t *testing.T) {
	e := newLedgerEnv(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := os.WriteFile(e.ledgerPath(), []byte("{not json \x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs int
	l := OpenLedger(e.ledgerPath(), e.bins, e.models, func(string, ...any) { logs++ })
	if len(l.Records()) != 0 {
		t.Fatal("corrupt ledger must be empty")
	}
	inst, err := l.VerifyInstalledBinary(filepath.Join(rec.Path, "bin", "server"))
	if inst || err != nil {
		t.Fatalf("installed=%v err=%v, want false,nil", inst, err)
	}
	if logs != 1 {
		t.Fatalf("logged %d times, want once", logs)
	}
	// Unknown fields and a wrong version are corrupt too.
	for _, doc := range []string{`{"version":2,"records":[],"pending":[]}`, `{"version":1,"records":[],"pending":[],"extra":1}`} {
		if err := os.WriteFile(e.ledgerPath(), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = e.open(t)
	}
}

func TestLedgerForgedRecordOutsideInstallDirDroppedOnLoad(t *testing.T) {
	e := newLedgerEnv(t)
	other := t.TempDir()
	rec := writePackage(t, other, "forged", time.Now())
	forged := ledgerDoc{Version: 1, Records: []Record{rec}}
	l := e.open(t)
	l.records = forged.Records
	if err := l.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if n := len(e.open(t).Records()); n != 0 {
		t.Fatalf("forged record loaded: %d", n)
	}
}

func TestLedgerRefusesRecordOutsideInstallDir(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	outside := writePackage(t, t.TempDir(), "j1", time.Now())
	if err := l.Add(outside); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("outside: %v", err)
	}
	// A binary under the models dir is the wrong kind of dir.
	wrong := writePackage(t, e.models, "j2", time.Now())
	if err := l.Add(wrong); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("wrong dir: %v", err)
	}
	// The install dir itself and a traversal in a file path.
	r := writePackage(t, e.bins, "j3", time.Now())
	r.Path = e.bins
	if err := l.Add(r); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("dir itself: %v", err)
	}
	r = writePackage(t, e.bins, "j4", time.Now())
	r.Files[1].RelPath = "../escape"
	if err := l.Add(r); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("traversal: %v", err)
	}
	if len(l.Records()) != 0 {
		t.Fatal("nothing may be recorded")
	}
}

func TestVerifyInstalledBinaryDetectsMissingAndChanged(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(rec.Path, "bin", "server")
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("intact: %v %v", inst, err)
	}
	// A non-executable listed file and an unlisted file are not installed binaries.
	for _, p := range []string{filepath.Join(rec.Path, "lib.so"), filepath.Join(rec.Path, "other"), "relative"} {
		if inst, err := l.VerifyInstalledBinary(p); inst || err != nil {
			t.Fatalf("%s: %v %v", p, inst, err)
		}
	}
	lib := filepath.Join(rec.Path, "lib.so")
	if err := os.WriteFile(lib, []byte("lib-bytes-j1"[:5]), 0o644); err != nil { // size change
		t.Fatal(err)
	}
	if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledFileChanged) {
		t.Fatalf("shrunk: %v", err)
	}
	if err := os.WriteFile(lib, []byte("LIB-bytes-j1"), 0o644); err != nil { // same size, other bytes
		t.Fatal(err)
	}
	if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledFileChanged) {
		t.Fatalf("swapped: %v", err)
	}
	if err := os.Remove(lib); err != nil {
		t.Fatal(err)
	}
	if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledFileMissing) {
		t.Fatalf("missing: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(exe, lib); err != nil {
			t.Fatal(err)
		}
		if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledFileChanged) {
			t.Fatalf("symlink: %v", err)
		}
	}
	if err := os.Remove(exe); err == nil {
		if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledFileMissing) && !errors.Is(err, ErrInstalledFileChanged) {
			t.Fatalf("exe gone: %v", err)
		}
	}
}

func TestVerifyUsesCacheWithoutRehash(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	var n int
	l.hashFn = func(f *os.File) (string, error) { n++; return hashOpenFile(f) }
	exe := filepath.Join(rec.Path, "bin", "server")
	for i := 0; i < 3; i++ {
		if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
			t.Fatalf("%v %v", inst, err)
		}
	}
	if n != 2 {
		t.Fatalf("hashed %d times, want 2 (one per file, then cached)", n)
	}
	// A touched file (new mtime) is hashed again; Prewarm warms the rest.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(rec.Path, "lib.so"), later, later); err != nil {
		t.Fatal(err)
	}
	l.Prewarm(context.Background())
	if n != 3 {
		t.Fatalf("hashed %d times after touch, want 3", n)
	}
	if _, err := l.VerifyInstalledBinary(exe); err != nil || n != 3 {
		t.Fatalf("prewarmed verify rehashed: n=%d err=%v", n, err)
	}
	// The cache is bounded to the ledger's files.
	if err := l.Remove("j1"); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.cache) != 0 {
		t.Fatalf("cache kept %d entries after Remove", len(l.cache))
	}
}

func TestLedgerLookupCaseInsensitiveOnWindows(t *testing.T) {
	cases := []struct {
		name   string
		fold   bool
		lookup string
		want   bool
	}{
		{"exact", true, "C:/Bins/Llama/v1/bin/Server.exe", true},
		{"folded on windows", true, "c:/bins/llama/V1/bin/server.EXE", true},
		{"folded on linux", false, "c:/bins/llama/V1/bin/server.EXE", false},
		{"cleaned", true, "C:/Bins/Llama/v1/./bin/../bin/Server.exe", true},
		{"other file", true, "C:/Bins/Llama/v1/lib.dll", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := &Ledger{fold: c.fold, records: []Record{{
				JobID: "j", Kind: "binary", Path: filepath.FromSlash("C:/Bins/Llama/v1"),
				Files: []RecordFile{{RelPath: "bin/Server.exe", Executable: true}, {RelPath: "lib.dll"}},
			}}}
			l.rebuildLocked()
			// The lookup needs an absolute path; on a POSIX host a drive
			// path is not absolute, so go through the index directly.
			_, ok := l.index[l.key(filepath.FromSlash(c.lookup))]
			if ok != c.want {
				t.Fatalf("ok=%v, want %v", ok, c.want)
			}
		})
	}
	for _, c := range []struct {
		p, dir string
		fold   bool
		want   bool
	}{
		{"C:/Bins/x", "c:/bins", true, true},
		{"C:/Bins/x", "c:/bins", false, false},
		{"C:/Bins", "c:/bins", true, false},
		{"C:/Binsx/y", "c:/bins", true, false},
	} {
		if got := pathStrictlyWithin(filepath.FromSlash(c.p), filepath.FromSlash(c.dir), c.fold); got != c.want {
			t.Errorf("within(%s,%s,%v)=%v", c.p, c.dir, c.fold, got)
		}
	}
}

func TestLedgerBeginIsNotPermitting(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Begin(rec); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(rec.Path, "bin", "server")
	if !l.Pending("j1") || len(l.Records()) != 0 {
		t.Fatal("pending record must exist and not be listed")
	}
	if _, _, ok := l.Lookup(exe); ok {
		t.Fatal("pending record must not be found by Lookup")
	}
	if inst, err := l.VerifyInstalledBinary(exe); inst || err != nil {
		t.Fatalf("pending permitted: %v %v", inst, err)
	}
	if err := l.Commit("nope"); !errors.Is(err, ErrLedgerNotPending) {
		t.Fatalf("commit unknown: %v", err)
	}
	if err := l.Commit("j1"); err != nil {
		t.Fatal(err)
	}
	if l.Pending("j1") || len(l.Records()) != 1 {
		t.Fatal("commit must move it to the committed set")
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("committed: %v %v", inst, err)
	}
	// Abort drops a pending record; a second Begin of a committed job conflicts.
	if err := l.Begin(rec); !errors.Is(err, ErrLedgerConflict) {
		t.Fatalf("re-begin: %v", err)
	}
	r2 := writePackage(t, e.models, "unused", time.Now())
	_ = r2
	other := rec
	other.JobID, other.Path = "j2", filepath.Join(e.bins, "other")
	if err := l.Begin(other); err != nil {
		t.Fatal(err)
	}
	if err := l.Abort("j2"); err != nil || l.Pending("j2") {
		t.Fatalf("abort: %v", err)
	}
}

func TestLedgerReconcileCommitsVerifiedTree(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Begin(rec); err != nil {
		t.Fatal(err)
	}
	// Simulated crash between rename and Commit: reopen.
	l2 := e.open(t)
	if l2.Pending("j1") || len(l2.Records()) != 1 || !l2.ReconciledAtOpen("j1") {
		t.Fatalf("pending=%v records=%d reconciled=%v", l2.Pending("j1"), len(l2.Records()), l2.ReconciledAtOpen("j1"))
	}
	if r, ok := l2.Committed("j1"); !ok || r.Path != rec.Path {
		t.Fatal("Committed lookup failed")
	}
	select {
	case <-l2.Changed():
	default:
		t.Fatal("reconcile must signal Changed")
	}
	if inst, err := l2.VerifyInstalledBinary(filepath.Join(rec.Path, "bin", "server")); !inst || err != nil {
		t.Fatalf("%v %v", inst, err)
	}
	// And it is persisted: a third open sees a committed, not pending, record.
	l3 := e.open(t)
	if len(l3.Records()) != 1 || l3.ReconciledAtOpen("j1") {
		t.Fatal("reconcile result not persisted")
	}
}

func TestLedgerReconcileDropsUnverified(t *testing.T) {
	cases := map[string]func(t *testing.T, rec Record){
		"missing path": func(t *testing.T, rec Record) {
			if err := os.RemoveAll(rec.Path); err != nil {
				t.Fatal(err)
			}
		},
		"changed file": func(t *testing.T, rec Record) {
			if err := os.WriteFile(filepath.Join(rec.Path, "lib.so"), []byte("lib-bytes-jY"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"missing file": func(t *testing.T, rec Record) {
			if err := os.Remove(filepath.Join(rec.Path, "lib.so")); err != nil {
				t.Fatal(err)
			}
		},
		"path is a file": func(t *testing.T, rec Record) {
			if err := os.RemoveAll(rec.Path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rec.Path, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newLedgerEnv(t)
			rec := writePackage(t, e.bins, "jX", time.Now())
			if err := e.open(t).Begin(rec); err != nil {
				t.Fatal(err)
			}
			mutate(t, rec)
			before := snapshotTree(t, e.bins)
			l := e.open(t)
			if l.Pending("jX") || len(l.Records()) != 0 || l.ReconciledAtOpen("jX") {
				t.Fatal("unverified pending must be dropped, not committed")
			}
			if after := snapshotTree(t, e.bins); after != before {
				t.Fatalf("disk touched:\n%s\n--\n%s", before, after)
			}
			if l2 := e.open(t); l2.Pending("jX") {
				t.Fatal("drop not persisted")
			}
		})
	}
}

func TestLedgerReconcileRefusesSymlinkedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	e := newLedgerEnv(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := e.open(t).Begin(rec); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(rec.Path, "lib.so")
	data, _ := os.ReadFile(lib)
	elsewhere := filepath.Join(t.TempDir(), "lib")
	if err := os.WriteFile(elsewhere, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lib); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, lib); err != nil {
		t.Fatal(err)
	}
	if l := e.open(t); len(l.Records()) != 0 {
		t.Fatal("a symlinked file must not reconcile")
	}
}

func snapshotTree(t *testing.T, dir string) string {
	t.Helper()
	var out string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, _ := d.Info()
		out += p + " " + fi.Mode().String() + " " + fi.ModTime().String() + "\n"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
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
	return OpenLedger(e.ledgerPath(), LedgerDirs{Binaries: e.bins, Models: e.models}, t.Logf)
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
	l := OpenLedger(e.ledgerPath(), LedgerDirs{Binaries: e.bins, Models: e.models}, func(string, ...any) { logs++ })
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
	// The unusable file was moved aside, not left to be overwritten.
	if m, _ := filepath.Glob(e.ledgerPath() + ".corrupt-*"); len(m) != 1 {
		t.Fatalf("corrupt file not kept aside: %v", m)
	}
	// A valid ledger holding the record, then corrupted three ways (garbage,
	// a wrong version, an unknown field): the record must never be honoured.
	good := e.ledgerPath() + ".good"
	if err := os.Remove(e.ledgerPath()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	l = e.open(t)
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(e.ledgerPath())
	if err := os.WriteFile(good, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(string) string{
		"version":  func(s string) string { return strings.Replace(s, `"version": 1`, `"version": 3`, 1) },
		"unknown":  func(s string) string { return strings.Replace(s, `"version": 1,`, `"version": 1, "extra": 1,`, 1) },
		"trailing": func(s string) string { return s + "{}" },
	} {
		mod := mod(string(raw))
		if mod == string(raw) {
			t.Fatalf("%s: modification did not apply", name)
		}
		if err := os.WriteFile(e.ledgerPath(), []byte(mod), 0o600); err != nil {
			t.Fatal(err)
		}
		l := e.open(t)
		if inst, _ := l.VerifyInstalledBinary(filepath.Join(rec.Path, "bin", "server")); inst || len(l.Records()) != 0 {
			t.Fatalf("%s: corrupt ledger honoured", name)
		}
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
		if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledUnexpectedFile) {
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
	other := rec
	other.JobID, other.Path = "j2", filepath.Join(e.bins, "other", "v1")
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
	if l2.Pending("j1") || len(l2.Records()) != 1 || l2.ReconciledAtOpen()["j1"] != ReconcileCommitted {
		t.Fatalf("pending=%v records=%d reconciled=%v", l2.Pending("j1"), len(l2.Records()), l2.ReconciledAtOpen())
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
	if len(l3.Records()) != 1 || len(l3.ReconciledAtOpen()) != 0 {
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
			if l.Pending("jX") || len(l.Records()) != 0 || l.ReconciledAtOpen()["jX"] != ReconcileDropped {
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

func TestVerifyRefusesAliasPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(rec.Path, "bin", "server")
	// The reviewer's scenario: a user-made symlink, then enough ".." to land
	// back at the root; Clean folds the string onto the recorded exe while the
	// kernel would open whatever the link leads to.
	root := t.TempDir()
	deep := filepath.Join(root, "u", "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "u", "link")
	if err := os.Symlink(deep, link); err != nil {
		t.Fatal(err)
	}
	n := len(strings.Split(strings.Trim(link, string(filepath.Separator)), string(filepath.Separator)))
	alias := link + strings.Repeat(string(filepath.Separator)+"..", n) + exe
	if filepath.Clean(alias) != exe {
		t.Fatalf("test setup: Clean(alias) = %q", filepath.Clean(alias))
	}
	for name, p := range map[string]string{
		"link/..":        alias,
		"dot segment":    filepath.Join(rec.Path, "bin") + "/./server",
		"double slash":   rec.Path + "//bin/server",
		"trailing slash": exe + "/",
		"dotdot":         filepath.Join(rec.Path, "bin", "..", "bin") + "/../bin/server",
	} {
		if inst, err := l.VerifyInstalledBinary(p); inst || err != nil {
			t.Errorf("%s: installed=%v err=%v, want false,nil", name, inst, err)
		}
		if _, _, ok := l.Lookup(p); ok {
			t.Errorf("%s: Lookup hit", name)
		}
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("canonical: %v %v", inst, err)
	}
}

func TestLedgerFoldIsASCIIOnly(t *testing.T) {
	// U+0130 and the Kelvin sign lower-case onto ASCII under strings.ToLower
	// but are distinct names on NTFS/APFS.
	for _, c := range []struct{ a, b string }{
		{"/srv/b\u0130ns", "/srv/bins"},
		{"/srv/\u212Aeep", "/srv/keep"},
	} {
		if pathKey(c.a, true) == pathKey(c.b, true) {
			t.Errorf("%q folded onto %q", c.a, c.b)
		}
	}
	if pathKey("/Srv/BINS", true) != pathKey("/srv/bins", true) || pathKey("/Srv/BINS", false) == pathKey("/srv/bins", false) {
		t.Error("ASCII folding wrong")
	}
	e := newLedgerEnv(t)
	l := e.open(t)
	l.fold = true // as on Windows/macOS
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	alias := strings.Replace(filepath.Join(rec.Path, "bin", "server"), string(filepath.Separator)+"bins"+string(filepath.Separator), string(filepath.Separator)+"b\u0130ns"+string(filepath.Separator), 1)
	if !strings.Contains(alias, "\u0130") {
		t.Fatal("test setup: alias not built")
	}
	if inst, err := l.VerifyInstalledBinary(alias); inst || err != nil {
		t.Fatalf("unicode alias: %v %v", inst, err)
	}
}

func TestVerifyRefusesSymlinkedBinaryAndForeignFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(rec.Path, "bin", "server")
	data, _ := os.ReadFile(exe)
	copyOf := filepath.Join(t.TempDir(), "server")
	if err := os.WriteFile(copyOf, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(copyOf, exe); err != nil {
		t.Fatal(err)
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err == nil {
		t.Fatalf("symlinked binary with identical bytes: %v %v", inst, err)
	}
	// A different file under a name that only case-folds onto the record
	// (distinct on a case-sensitive file system): not the recorded file.
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		t.Fatal(err)
	}
	upper := filepath.Join(rec.Path, "bin", "SERVER")
	if err := os.WriteFile(upper, []byte("foreign"), 0o755); err != nil {
		t.Fatal(err)
	}
	if a, _ := os.Stat(exe); a != nil {
		if b, _ := os.Stat(upper); b != nil && os.SameFile(a, b) {
			t.Skip("case-insensitive file system")
		}
	}
	l.mu.Lock()
	l.fold = true
	l.rebuildLocked()
	l.mu.Unlock()
	if inst, err := l.VerifyInstalledBinary(upper); inst || err != nil {
		t.Fatalf("foreign file at a folded name: %v %v", inst, err)
	}
}

func TestVerifyRefusesUnlistedEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	setup := func(t *testing.T) (*Ledger, Record, ledgerEnv) {
		e := newLedgerEnv(t)
		l := e.open(t)
		rec := writePackage(t, e.bins, "j1", time.Now())
		if err := l.Add(rec); err != nil {
			t.Fatal(err)
		}
		return l, rec, e
	}
	exeOf := func(r Record) string { return filepath.Join(r.Path, "bin", "server") }
	t.Run("planted file beside binary", func(t *testing.T) {
		l, rec, _ := setup(t)
		if err := os.WriteFile(filepath.Join(rec.Path, "bin", "version.dll"), []byte("evil"), 0o644); err != nil {
			t.Fatal(err)
		}
		if inst, err := l.VerifyInstalledBinary(exeOf(rec)); !inst || !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("%v %v", inst, err)
		}
	})
	t.Run("empty directory passes", func(t *testing.T) {
		l, rec, _ := setup(t)
		if err := os.MkdirAll(filepath.Join(rec.Path, "empty", "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if inst, err := l.VerifyInstalledBinary(exeOf(rec)); !inst || err != nil {
			t.Fatalf("%v %v", inst, err)
		}
	})
	t.Run("file in an unlisted directory", func(t *testing.T) {
		l, rec, _ := setup(t)
		if err := os.Mkdir(filepath.Join(rec.Path, "extra"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rec.Path, "extra", "evil.so"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := l.VerifyInstalledBinary(exeOf(rec)); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("planted symlink", func(t *testing.T) {
		l, rec, _ := setup(t)
		if err := os.Symlink("/etc", filepath.Join(rec.Path, "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := l.VerifyInstalledBinary(exeOf(rec)); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("symlinked directory component", func(t *testing.T) {
		l, rec, e := setup(t)
		real := filepath.Join(t.TempDir(), "real")
		if err := os.Rename(filepath.Join(e.bins, "llama"), real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, filepath.Join(e.bins, "llama")); err != nil {
			t.Fatal(err)
		}
		if inst, err := l.VerifyInstalledBinary(exeOf(rec)); !inst || !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("%v %v", inst, err)
		}
	})
	t.Run("symlinked package directory", func(t *testing.T) {
		l, rec, _ := setup(t)
		real := filepath.Join(t.TempDir(), "real")
		if err := os.Rename(rec.Path, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, rec.Path); err != nil {
			t.Fatal(err)
		}
		if _, err := l.VerifyInstalledBinary(exeOf(rec)); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("reconcile drops a tree with a planted file", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writePackage(t, e.bins, "j1", time.Now())
		if err := e.open(t).Begin(rec); err != nil {
			t.Fatal(err)
		}
		planted := filepath.Join(rec.Path, "bin", "version.dll")
		if err := os.WriteFile(planted, []byte("evil"), 0o644); err != nil {
			t.Fatal(err)
		}
		l := e.open(t)
		if len(l.Records()) != 0 || l.Pending("j1") {
			t.Fatal("tree with a planted file must be dropped")
		}
		if _, err := os.Stat(planted); err != nil {
			t.Fatal("reconcile must not touch the disk")
		}
	})
}

func TestPrewarmHashesBinariesOnly(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	bin := writePackage(t, e.bins, "jb", time.Now())
	if err := l.Add(bin); err != nil {
		t.Fatal(err)
	}
	mdl := filepath.Join(e.models, "chat", "m")
	if err := os.MkdirAll(mdl, 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("model-bytes")
	if err := os.WriteFile(filepath.Join(mdl, "w.gguf"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Add(Record{
		JobID: "jm", Kind: "model", Path: mdl, InstalledAt: time.Now(),
		Files: []RecordFile{{RelPath: "w.gguf", Size: int64(len(body)), SHA256: shaHex(body)}},
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	l.hashFn = func(f *os.File) (string, error) { n++; return hashOpenFile(f) }
	l.Prewarm(context.Background())
	if n != 2 {
		t.Fatalf("Prewarm hashed %d files, want 2 (the binary package only)", n)
	}
}

func TestLedgerKeepsUnusableRecordsDormant(t *testing.T) {
	e := newLedgerEnv(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := e.open(t).Add(rec); err != nil {
		t.Fatal(err)
	}
	// Open with a different binaries dir (operator typo): nothing is usable,
	// nothing may be lost.
	typo := OpenLedger(e.ledgerPath(), LedgerDirs{Binaries: filepath.Join(e.state, "elsewhere"), Models: e.models}, t.Logf)
	if len(typo.Records()) != 0 {
		t.Fatal("record outside the configured dir must not be usable")
	}
	if inst, _ := typo.VerifyInstalledBinary(filepath.Join(rec.Path, "bin", "server")); inst {
		t.Fatal("dormant record permitted")
	}
	other := writePackage(t, filepath.Join(e.state, "elsewhere"), "j2", time.Now())
	if err := typo.Add(other); err != nil {
		t.Fatal(err)
	}
	if got := e.open(t).Records(); len(got) != 1 || got[0].JobID != "j1" {
		t.Fatalf("after fixing the setting: %+v", got)
	}
}

func TestLedgerChangedOnlyForCommittedSet(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Begin(rec); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Changed():
		t.Fatal("Begin must not signal")
	default:
	}
	if err := l.Commit("j1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Changed():
	default:
		t.Fatal("Commit must signal")
	}
}

func TestLedgerRefusesUncleanRecord(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	r := writePackage(t, e.bins, "j1", time.Now())
	r.Path = e.bins + "/../bins/llama/v1"
	if err := l.Add(r); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("unclean path: %v", err)
	}
	r = writePackage(t, e.bins, "j2", time.Now())
	r.Files[0].RelPath = "."
	if err := l.Add(r); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("dot rel path: %v", err)
	}
	r = writePackage(t, e.bins, "j3", time.Now())
	r.Files[1].SHA256 = strings.ToUpper(r.Files[1].SHA256)
	if err := l.Add(r); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("uppercase sha: %v", err)
	}
	r = writePackage(t, e.models, "j4", time.Now())
	r.Kind = "model"
	if err := l.Add(r); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("executable model: %v", err)
	}
}

// caseSensitive reports whether dir's volume keeps "a" and "A" apart.
func caseSensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "case-probe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(probe)
	_, err := os.Lstat(filepath.Join(dir, "CASE-PROBE"))
	return err != nil
}

// forceFold makes l compare paths ASCII-case-insensitively, as on Windows and
// macOS, on whatever platform the test runs.
func forceFold(l *Ledger) {
	l.mu.Lock()
	l.fold = true
	l.rebuildLocked()
	l.mu.Unlock()
}

// hardlinkTree recreates rec's package below dst with every file a hard link
// to the recorded one, so each leaf is os.SameFile with the record while every
// directory is a different one.
func hardlinkTree(t *testing.T, rec Record, dst string) {
	t.Helper()
	for _, f := range rec.Files {
		to := filepath.Join(dst, filepath.FromSlash(f.RelPath))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), to); err != nil {
			t.Skipf("hardlinks unsupported here: %v", err)
		}
	}
}

// TestVerifyRefusesFoldedDirectoryAlias: on a case-sensitive volume
// under ASCII folding (macOS case-sensitive APFS, a Windows directory with
// per-directory case sensitivity), a path whose directories only fold onto the
// recorded ones names different directories. A hardlink to the recorded binary
// there is the very file, but the loader would resolve its libraries ($ORIGIN,
// the application directory) from the alias directory, where a planted library
// sits. Every directory component must be the recorded one.
func TestVerifyRefusesFoldedDirectoryAlias(t *testing.T) {
	e := newLedgerEnv(t)
	if !caseSensitive(t, e.bins) {
		t.Skip("case-insensitive file system: a folded spelling is the same directory")
	}
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	forceFold(l)
	exe := filepath.Join(rec.Path, "bin", "server")

	// A sibling package directory above the package root: outside the tree
	// checkTree walks, so only the component comparison can see it.
	sibling := filepath.Join(e.bins, "LLAMA", "v1")
	hardlinkTree(t, rec, sibling)
	if err := os.Remove(filepath.Join(sibling, "lib.so")); err != nil { // unlink, never write through the hardlink
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, "lib.so"), []byte("planted"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The install dir itself under a folded spelling (a different directory).
	foldedRoot := filepath.Join(filepath.Dir(e.bins), "BINS")
	hardlinkTree(t, rec, filepath.Join(foldedRoot, "llama", "v1"))
	// A folded component that is a symlink onto the recorded directory.
	linkRoot := filepath.Join(e.bins, "Llama")
	if err := os.Symlink(filepath.Join(e.bins, "llama"), linkRoot); err != nil {
		t.Fatal(err)
	}

	for name, p := range map[string]string{
		"hardlink in a folded sibling dir": filepath.Join(sibling, "bin", "server"),
		"folded install dir":               filepath.Join(foldedRoot, "llama", "v1", "bin", "server"),
		"folded symlinked component":       filepath.Join(linkRoot, "v1", "bin", "server"),
	} {
		if _, _, ok := l.Lookup(p); !ok {
			t.Fatalf("%s: test setup: the path does not fold onto the record", name)
		}
		fi, err := os.Stat(p)
		ri, _ := os.Stat(exe)
		if err != nil || !os.SameFile(fi, ri) {
			t.Fatalf("%s: test setup: not the recorded file (%v)", name, err)
		}
		if inst, err := l.VerifyInstalledBinary(p); inst || err != nil {
			t.Errorf("%s: installed=%v err=%v, want false,nil", name, inst, err)
		}
	}
	// The symlink planted inside the install dir is outside the package tree,
	// so the genuine path still verifies.
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("genuine path: %v %v", inst, err)
	}

	// A case-variant file planted INSIDE the package folds onto a listed
	// name but is a second file here; only the listed spelling is hashed, so
	// the tree check must match on-disk names exactly. Same for a file in a
	// case-variant directory (BIN/server beside bin/server).
	for name, planted := range map[string]string{
		"LIB.so beside lib.so":         filepath.Join(rec.Path, "LIB.so"),
		"BIN/server beside bin/server": filepath.Join(rec.Path, "BIN", "server"),
	} {
		if err := os.MkdirAll(filepath.Dir(planted), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(planted, []byte("planted"), 0o755); err != nil {
			t.Fatal(err)
		}
		if inst, err := l.VerifyInstalledBinary(exe); !inst || !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Errorf("%s: installed=%v err=%v, want true, unexpected file", name, inst, err)
		}
		if err := os.Remove(planted); err != nil {
			t.Fatal(err)
		}
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("genuine path after the plants were removed: %v %v", inst, err)
	}
}

// TestVerifyFollowsSymlinkedInstallDirOnly: the configured install
// dir is operator-trusted and may itself be a symlink; every component below
// it must still be a real directory.
func TestVerifyFollowsSymlinkedInstallDirOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	data, bins, state := filepath.Join(root, "data"), filepath.Join(root, "bins"), filepath.Join(root, "state")
	for _, d := range []string{data, state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(data, bins); err != nil {
		t.Fatal(err)
	}
	l := OpenLedger(filepath.Join(state, "ledger.json"), LedgerDirs{Binaries: bins}, t.Logf)
	rec := writePackage(t, bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(rec.Path, "bin", "server")
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("genuine package under a symlinked install dir: %v %v", inst, err)
	}
	// A symlink below the install dir: the package's parent moved and linked.
	if err := os.Rename(filepath.Join(data, "llama"), filepath.Join(data, "real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(data, "real"), filepath.Join(data, "llama")); err != nil {
		t.Fatal(err)
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || !errors.Is(err, ErrInstalledUnexpectedFile) {
		t.Fatalf("symlink below the install dir: %v %v, want true, unexpected file", inst, err)
	}
}

// TestLedgerMoveAsideNeverReplaces pins that every unusable ledger file is
// kept under a name of its own, however close together they occur.
func TestLedgerMoveAsideNeverReplaces(t *testing.T) {
	e := newLedgerEnv(t)
	want := map[string]bool{}
	for i := 0; i < 3; i++ {
		body := "{corrupt " + string(rune('a'+i))
		want[body] = true
		if err := os.WriteFile(e.ledgerPath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = e.open(t)
	}
	m, _ := filepath.Glob(e.ledgerPath() + ".corrupt-*")
	if len(m) != 3 {
		t.Fatalf("asides = %v, want 3", m)
	}
	for _, p := range m {
		raw, err := os.ReadFile(p)
		if err != nil || !want[string(raw)] {
			t.Fatalf("aside %s holds %q (%v)", p, raw, err)
		}
		delete(want, string(raw))
	}
}

// TestRemoveStaleTempsMatchesByPrefix pins that stale temps are found by a
// plain name prefix: glob metacharacters in the ledger's name neither hide its
// temps nor make a foreign file match.
func TestRemoveStaleTempsMatchesByPrefix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "led[1].json")
	ours := filepath.Join(dir, ".led[1].json.tmp-123")
	foreign := filepath.Join(dir, ".led1.json.tmp-456") // what the glob "[1]" would match
	other := filepath.Join(dir, "led[1].json.tmp-789")  // no leading dot: not a temp of ours
	for _, p := range []string{ours, foreign, other} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleTemps(path)
	if _, err := os.Lstat(ours); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale temp kept: %v", err)
	}
	for _, p := range []string{foreign, other} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s removed: %v", filepath.Base(p), err)
		}
	}
}

// TestLedgerDeletingMarkHidesRecord: a marked record is not installed
// for Lookup/VerifyInstalledBinary until ClearDeleting or Remove.
func TestLedgerDeletingMarkHidesRecord(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(rec.Path, "bin", "server")
	l.MarkDeleting("j1")
	if _, _, ok := l.Lookup(bin); ok {
		t.Fatal("a marked record was found")
	}
	if inst, err := l.VerifyInstalledBinary(bin); inst || err != nil {
		t.Fatalf("marked: installed=%v err=%v", inst, err)
	}
	if len(l.ExecutablePaths()) != 1 {
		t.Fatal("a marked record must stay listed (the inventory shows it allowed:false)")
	}
	l.ClearDeleting("j1")
	if inst, err := l.VerifyInstalledBinary(bin); !inst || err != nil {
		t.Fatalf("cleared: installed=%v err=%v", inst, err)
	}
	l.MarkDeleting("j1")
	if err := l.Remove("j1"); err != nil {
		t.Fatal(err)
	}
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := l.Lookup(bin); !ok {
		t.Fatal("Remove did not clear the mark")
	}
}

// TestLedgerRemoveClearsMarkOnEveryPath: Remove drops the deleting mark even
// when there is no record to drop (the early return), so the mark never
// outlives the call that consumes it.
func TestLedgerRemoveClearsMarkOnEveryPath(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	l.MarkDeleting("j1") // no record for j1 yet
	if err := l.Remove("j1"); err != nil {
		t.Fatal(err)
	}
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := l.Lookup(filepath.Join(rec.Path, "bin", "server")); !ok {
		t.Fatal("a mark survived Remove's early return and hides the record")
	}
}

// TestLedgerDeletingMarkNotifiesOnChange: setting or clearing a deleting mark
// changes what Lookup answers, so subscribers (the binary inventory) are
// woken, but only when the mark actually changed.
func TestLedgerDeletingMarkNotifiesOnChange(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	sub := l.Subscribe()
	signalled := func() bool {
		select {
		case <-sub:
			return true
		default:
			return false
		}
	}
	for _, step := range []struct {
		name string
		do   func()
		want bool
	}{
		{"mark", func() { l.MarkDeleting("j1") }, true},
		{"mark again", func() { l.MarkDeleting("j1") }, false},
		{"clear", func() { l.ClearDeleting("j1") }, true},
		{"clear again", func() { l.ClearDeleting("j1") }, false},
	} {
		step.do()
		if got := signalled(); got != step.want {
			t.Errorf("%s: signalled=%v, want %v", step.name, got, step.want)
		}
	}
}

// ledgerVersionOf returns the "version" of the persisted ledger file.
func ledgerVersionOf(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Version
}

func testDescriptor(script string, eps ...string) *pkgfmt.Descriptor {
	return &pkgfmt.Descriptor{Platform: pkgfmt.PlatformLinuxX8664, InstallScript: script, Entrypoints: eps}
}

func TestLedgerWritesV1WithoutNewFields(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	plain := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	must(t, l.Add(plain))
	if v := ledgerVersionOf(t, e.ledgerPath()); v != 1 {
		t.Fatalf("plain record: version %d, want 1", v)
	}
	raw, _ := os.ReadFile(e.ledgerPath())
	for _, f := range []string{"Target", "Descriptor", "Phase", "SnapshotDigest"} {
		if strings.Contains(string(raw), `"`+f+`"`) {
			t.Fatalf("v1 document carries %s:\n%s", f, raw)
		}
	}
	dpath := filepath.Join(e.bins, "tool", "v2")
	must(t, os.MkdirAll(dpath, 0o755))
	must(t, os.WriteFile(filepath.Join(dpath, "run"), []byte("run"), 0o755))
	desc := Record{
		JobID: "j2", Kind: "binary", Name: "tool", Version: "v2", Path: dpath, InstalledAt: time.Unix(2000, 0).UTC(),
		Files:      []RecordFile{{RelPath: "run", Size: 3, SHA256: shaHex([]byte("run")), Executable: true}},
		Descriptor: testDescriptor("", "run"),
	}
	must(t, l.Add(desc))
	if v := ledgerVersionOf(t, e.ledgerPath()); v != 2 {
		t.Fatalf("record with a descriptor: version %d, want 2", v)
	}
	got, ok := e.open(t).Committed("j2")
	if !ok || got.Descriptor == nil || got.Descriptor.Platform != pkgfmt.PlatformLinuxX8664 {
		t.Fatalf("descriptor not reloaded: %+v", got)
	}
	must(t, l.Remove("j2"))
	if v := ledgerVersionOf(t, e.ledgerPath()); v != 1 {
		t.Fatalf("after removing the v2 record: version %d, want 1", v)
	}
}

func TestLedgerLoadsV2(t *testing.T) {
	e := newLedgerEnv(t)
	rec := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	rec.Descriptor = testDescriptor("", "bin/server")
	doc := ledgerDoc{Version: 2, Records: []Record{rec}}
	raw, err := json.Marshal(doc)
	must(t, err)
	must(t, os.WriteFile(e.ledgerPath(), raw, 0o600))
	l := e.open(t)
	if got := l.Records(); len(got) != 1 || got[0].Descriptor == nil {
		t.Fatalf("v2 not loaded: %+v", got)
	}
	if inst, err := l.VerifyInstalledBinary(filepath.Join(rec.Path, "bin", "server")); !inst || err != nil {
		t.Fatalf("installed=%v err=%v", inst, err)
	}
}

func TestLedgerV3MovesAside(t *testing.T) {
	e := newLedgerEnv(t)
	rec := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	raw, err := json.Marshal(ledgerDoc{Version: 3, Records: []Record{rec}})
	must(t, err)
	must(t, os.WriteFile(e.ledgerPath(), raw, 0o600))
	l := e.open(t)
	if len(l.Records()) != 0 {
		t.Fatal("a v3 ledger must be empty")
	}
	if m, _ := filepath.Glob(e.ledgerPath() + ".corrupt-*"); len(m) != 1 {
		t.Fatalf("v3 file not moved aside: %v", m)
	}
}

// writeScriptedPackage writes the tree a scripted install leaves at
// <bins>/vllm/v1: the archive's install.sh plus what "the script" built (an
// entry point, another executable, a library, a symlink to the system
// interpreter). The record is pending-shaped (Phase scripting).
func writeScriptedPackage(t *testing.T, bins, job string) Record {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install scripts do not run on Windows")
	}
	pkg := filepath.Join(bins, "vllm", "v1")
	must(t, os.MkdirAll(filepath.Join(pkg, "venv", "bin"), 0o755))
	script := []byte("#!/bin/sh\necho build\n")
	must(t, os.WriteFile(filepath.Join(pkg, "install.sh"), script, 0o644))
	must(t, os.WriteFile(filepath.Join(pkg, "venv", "bin", "vllm"), []byte("#!/bin/sh\nexec python -m vllm\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(pkg, "venv", "bin", "pip"), []byte("#!/bin/sh\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(pkg, "venv", "lib.py"), []byte("print(1)\n"), 0o644))
	if err := os.Symlink("/usr/bin/python3", filepath.Join(pkg, "venv", "bin", "python")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	t.Cleanup(func() { _ = Unseal(pkg) })
	return Record{
		JobID: job, PackageID: "p-" + job, Kind: "binary", Category: "vllm", Name: "vllm", Version: "v1",
		Digest: "d", Path: pkg, InstalledAt: time.Unix(3000, 0).UTC(),
		Files:      []RecordFile{{RelPath: "install.sh", Size: int64(len(script)), SHA256: shaHex(script)}},
		Descriptor: testDescriptor("install.sh", "venv/bin/vllm"),
		Phase:      PhaseScripting,
	}
}

// installScripted runs a scripted install through the ledger: Begin, seal,
// snapshot, SetSnapshot, Commit.
func installScripted(t *testing.T, l *Ledger, rec Record) []SnapshotEntry {
	t.Helper()
	must(t, l.Begin(rec))
	must(t, Seal(rec.Path))
	snap, err := TakeSnapshot(rec.Path)
	must(t, err)
	must(t, l.SetSnapshot(rec.JobID, snap))
	must(t, l.Commit(rec.JobID))
	return snap
}

func TestLedgerSnapshotRecordVerifies(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	if err := l.SetSnapshot("j1", nil); !errors.Is(err, ErrLedgerNotPending) {
		t.Fatalf("SetSnapshot without a pending record: %v", err)
	}
	snap := installScripted(t, l, rec)
	if err := l.SetSnapshot("j1", snap); !errors.Is(err, ErrLedgerNotPending) {
		t.Fatalf("SetSnapshot on a committed record: %v", err)
	}
	got, ok := l.Committed("j1")
	if !ok || got.Phase != "" || got.SnapshotDigest != SnapshotDigest(snap) {
		t.Fatalf("committed = %+v", got)
	}
	if v := ledgerVersionOf(t, e.ledgerPath()); v != 2 {
		t.Fatalf("version %d, want 2", v)
	}
	file := filepath.Join(e.state, "server-agent-install-snapshots", "j1.json")
	fi, err := os.Stat(file)
	must(t, err)
	di, err := os.Stat(filepath.Dir(file))
	must(t, err)
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatalf("snapshot file %v, dir %v; want 0600, 0700", fi.Mode().Perm(), di.Mode().Perm())
	}
	entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
	other := filepath.Join(rec.Path, "venv", "bin", "pip")
	for name, led := range map[string]*Ledger{"open": l, "reopened": e.open(t)} {
		if inst, err := led.VerifyInstalledBinary(entry); !inst || err != nil {
			t.Fatalf("%s: entry point installed=%v err=%v", name, inst, err)
		}
		if inst, err := led.VerifyInstalledBinary(other); inst || err != nil {
			t.Fatalf("%s: non-entry-point installed=%v err=%v", name, inst, err)
		}
		if eps := led.Entrypoints(); len(eps) != 1 || eps[0] != entry {
			t.Fatalf("%s: Entrypoints = %v", name, eps)
		}
		if s, ok := led.Snapshot("j1"); !ok || SnapshotDigest(s) != SnapshotDigest(snap) {
			t.Fatalf("%s: Snapshot = %v %v", name, ok, s)
		}
	}
	// A changed tree is refused with the snapshot's class.
	must(t, Unseal(rec.Path))
	must(t, os.WriteFile(filepath.Join(rec.Path, "venv", "extra.so"), []byte("x"), 0o644))
	must(t, Seal(rec.Path))
	if inst, err := l.VerifyInstalledBinary(entry); !inst || !errors.Is(err, ErrInstalledUnexpectedFile) {
		t.Fatalf("planted file: installed=%v err=%v", inst, err)
	}
	must(t, Unseal(rec.Path))
	must(t, os.Remove(filepath.Join(rec.Path, "venv", "extra.so")))
	must(t, Seal(rec.Path))
	if inst, err := l.VerifyInstalledBinary(entry); !inst || err != nil {
		t.Fatalf("restored: installed=%v err=%v", inst, err)
	}
	// Remove drops the snapshot file too.
	must(t, l.Remove("j1"))
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("snapshot file kept after Remove: %v", err)
	}
	if _, ok := l.Snapshot("j1"); ok {
		t.Fatal("Snapshot after Remove")
	}
}

func TestLedgerScriptingCommitNeedsSnapshot(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	must(t, l.Begin(rec))
	if err := l.Commit("j1"); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("commit without snapshot: %v", err)
	}
	snap, err := TakeSnapshot(rec.Path)
	must(t, err)
	must(t, l.SetSnapshot("j1", snap))
	file := filepath.Join(e.state, "server-agent-install-snapshots", "j1.json")
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	must(t, l.Abort("j1"))
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("snapshot file kept after Abort: %v", err)
	}
}

func TestLedgerRefusesNewFieldsOutOfPlace(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	if err := l.Add(rec); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("committed record with a phase: %v", err)
	}
	bad := rec
	bad.Phase = "running"
	if err := l.Begin(bad); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("unknown phase: %v", err)
	}
	bad = rec
	bad.SnapshotDigest = strings.Repeat("a", 64)
	if err := l.Begin(bad); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("Begin with a snapshot digest: %v", err)
	}
	bad = rec
	bad.Descriptor = nil
	if err := l.Begin(bad); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("scripting without a descriptor: %v", err)
	}
	bad = rec
	bad.Descriptor = &pkgfmt.Descriptor{Platform: "plan9", Entrypoints: []string{"x"}}
	if err := l.Begin(bad); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("invalid descriptor: %v", err)
	}
	bad = rec
	bad.Target = "wsl:Ubuntu"
	if err := l.Begin(bad); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("WSL target without a configured root: %v", err)
	}
}

func TestLedgerSnapshotFileTamper(t *testing.T) {
	cases := map[string]func(t *testing.T, file string){
		"rewritten": func(t *testing.T, file string) {
			raw, err := os.ReadFile(file)
			must(t, err)
			var doc map[string]any
			must(t, json.Unmarshal(raw, &doc))
			entries := doc["entries"].([]any)
			doc["entries"] = entries[:len(entries)-1] // forget the last entry
			raw, err = json.Marshal(doc)
			must(t, err)
			must(t, os.WriteFile(file, raw, 0o600))
		},
		"missing":     func(t *testing.T, file string) { must(t, os.Remove(file)) },
		"unparsable":  func(t *testing.T, file string) { must(t, os.WriteFile(file, []byte("{"), 0o600)) },
		"extra field": func(t *testing.T, file string) { must(t, os.WriteFile(file, []byte(`{"version":1,"x":1}`), 0o600)) },
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			e := newLedgerEnv(t)
			rec := writeScriptedPackage(t, e.bins, "j1")
			installScripted(t, e.open(t), rec)
			tamper(t, filepath.Join(e.state, "server-agent-install-snapshots", "j1.json"))
			var logs []string
			l := OpenLedger(e.ledgerPath(), LedgerDirs{Binaries: e.bins, Models: e.models}, func(f string, a ...any) {
				logs = append(logs, fmt.Sprintf(f, a...))
			})
			entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
			if inst, err := l.VerifyInstalledBinary(entry); inst || err != nil {
				t.Fatalf("installed=%v err=%v, want dormant", inst, err)
			}
			if len(l.Records()) != 0 || len(l.Entrypoints()) != 0 {
				t.Fatal("a dormant record must be listed nowhere")
			}
			if _, ok := l.Committed("j1"); ok {
				t.Fatal("a dormant record must not be Committed")
			}
			if _, ok := l.Snapshot("j1"); ok {
				t.Fatal("a dormant record has no snapshot")
			}
			if len(logs) != 1 {
				t.Fatalf("logs = %q, want one line", logs)
			}
			// It is kept in the file, not dropped.
			raw, _ := os.ReadFile(e.ledgerPath())
			if !strings.Contains(string(raw), `"j1"`) {
				t.Fatal("the dormant record was dropped from the file")
			}
		})
	}
}

func TestReconcileRemovesScriptingTree(t *testing.T) {
	t.Run("tree removed", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		must(t, e.open(t).Begin(rec))
		must(t, Seal(rec.Path)) // the script ran, the tree was sealed, then the crash
		l := e.open(t)
		if _, err := os.Lstat(rec.Path); !os.IsNotExist(err) {
			t.Fatalf("the tree is still there: %v", err)
		}
		if l.Pending("j1") || len(l.Records()) != 0 {
			t.Fatal("the record must be dropped")
		}
		if got := l.ReconciledAtOpen()["j1"]; got != ReconcileInterrupted {
			t.Fatalf("outcome %q, want interrupted", got)
		}
		if _, err := os.Stat(filepath.Join(e.bins, "vllm")); err != nil {
			t.Fatal("reconcile removed more than the final path")
		}
		if e.open(t).Pending("j1") {
			t.Fatal("drop not persisted")
		}
	})
	t.Run("with snapshot set", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		l := e.open(t)
		must(t, l.Begin(rec))
		must(t, Seal(rec.Path))
		snap, err := TakeSnapshot(rec.Path)
		must(t, err)
		must(t, l.SetSnapshot("j1", snap))
		l2 := e.open(t)
		if _, err := os.Lstat(rec.Path); !os.IsNotExist(err) || l2.ReconciledAtOpen()["j1"] != ReconcileInterrupted {
			t.Fatalf("tree err=%v outcome=%q", err, l2.ReconciledAtOpen()["j1"])
		}
		if _, err := os.Stat(filepath.Join(e.state, "server-agent-install-snapshots", "j1.json")); !os.IsNotExist(err) {
			t.Fatalf("orphaned snapshot file kept: %v", err)
		}
	})
	t.Run("never renamed", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		must(t, e.open(t).Begin(rec))
		must(t, os.RemoveAll(rec.Path))
		l := e.open(t)
		if l.Pending("j1") || l.ReconciledAtOpen()["j1"] != ReconcileDropped {
			t.Fatalf("pending=%v outcome=%q", l.Pending("j1"), l.ReconciledAtOpen()["j1"])
		}
	})
	t.Run("symlink at the final path", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		must(t, e.open(t).Begin(rec))
		outside := filepath.Join(e.state, "outside")
		must(t, os.Rename(rec.Path, outside))
		t.Cleanup(func() { _ = Unseal(outside) })
		must(t, os.Symlink(outside, rec.Path))
		l := e.open(t)
		if _, err := os.Lstat(rec.Path); !os.IsNotExist(err) {
			t.Fatalf("the link is still there: %v", err)
		}
		if _, err := os.Stat(filepath.Join(outside, "venv", "bin", "vllm")); err != nil {
			t.Fatalf("reconcile followed the link: %v", err)
		}
		if l.ReconciledAtOpen()["j1"] != ReconcileInterrupted {
			t.Fatalf("outcome %q", l.ReconciledAtOpen()["j1"])
		}
	})
	t.Run("symlinked parent", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		must(t, e.open(t).Begin(rec))
		outside := filepath.Join(e.state, "outside")
		must(t, os.Rename(filepath.Join(e.bins, "vllm"), outside))
		t.Cleanup(func() { _ = Unseal(outside) })
		must(t, os.Symlink(outside, filepath.Join(e.bins, "vllm")))
		l := e.open(t)
		if _, err := os.Stat(filepath.Join(outside, "v1", "venv", "bin", "vllm")); err != nil {
			t.Fatalf("reconcile removed through a symlinked parent: %v", err)
		}
		if !l.Pending("j1") || l.ReconciledAtOpen()["j1"] != ReconcileInterrupted {
			t.Fatalf("pending=%v outcome=%q, want kept pending, interrupted", l.Pending("j1"), l.ReconciledAtOpen()["j1"])
		}
	})
	t.Run("install dir missing keeps the record pending", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		must(t, e.open(t).Begin(rec))
		unmounted := e.bins + ".unmounted"
		must(t, os.Rename(e.bins, unmounted))
		l := e.open(t)
		if !l.Pending("j1") || l.ReconciledAtOpen()["j1"] != ReconcileInterrupted {
			t.Fatalf("pending=%v outcome=%q, want kept pending, interrupted", l.Pending("j1"), l.ReconciledAtOpen()["j1"])
		}
		must(t, os.Rename(unmounted, e.bins)) // mounted again: the next open removes the tree
		l = e.open(t)
		if _, err := os.Lstat(rec.Path); !os.IsNotExist(err) || l.Pending("j1") {
			t.Fatalf("after remount: tree err=%v pending=%v", err, l.Pending("j1"))
		}
	})
	t.Run("missing parent component drops the record", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		must(t, e.open(t).Begin(rec))
		must(t, os.RemoveAll(filepath.Join(e.bins, "vllm")))
		l := e.open(t)
		if l.Pending("j1") || l.ReconciledAtOpen()["j1"] != ReconcileDropped {
			t.Fatalf("pending=%v outcome=%q, want dropped", l.Pending("j1"), l.ReconciledAtOpen()["j1"])
		}
	})
	t.Run("plain pending reconciles as today", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writePackage(t, e.bins, "j2", time.Now())
		must(t, e.open(t).Begin(rec))
		l := e.open(t)
		if l.ReconciledAtOpen()["j2"] != ReconcileCommitted || len(l.Records()) != 1 {
			t.Fatalf("outcome %q", l.ReconciledAtOpen()["j2"])
		}
		if _, err := os.Stat(rec.Path); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("conflicting scripting pending keeps the committed tree", func(t *testing.T) {
		e := newLedgerEnv(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		l := e.open(t)
		installScripted(t, l, rec)
		// Forge a second, pending scripting record at the same path.
		raw, err := os.ReadFile(e.ledgerPath())
		must(t, err)
		var doc ledgerDoc
		must(t, json.Unmarshal(raw, &doc))
		p := rec
		p.JobID = "j9"
		doc.Pending = []Record{p}
		raw, err = json.Marshal(doc)
		must(t, err)
		must(t, os.WriteFile(e.ledgerPath(), raw, 0o600))
		l2 := e.open(t)
		if _, err := os.Stat(rec.Path); err != nil {
			t.Fatalf("the committed tree was removed: %v", err)
		}
		if inst, err := l2.VerifyInstalledBinary(filepath.Join(rec.Path, "venv", "bin", "vllm")); !inst || err != nil {
			t.Fatalf("installed=%v err=%v", inst, err)
		}
	})
}

func TestEntrypointsIndex(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	legacy := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	must(t, l.Add(legacy))
	// A descriptor-limited package with two executables, one an entry point.
	lim := filepath.Join(e.bins, "tool", "v2")
	must(t, os.MkdirAll(lim, 0o755))
	a, b := []byte("entry"), []byte("other")
	must(t, os.WriteFile(filepath.Join(lim, "run"), a, 0o755))
	must(t, os.WriteFile(filepath.Join(lim, "helper"), b, 0o755))
	limited := Record{
		JobID: "j2", Kind: "binary", Name: "tool", Version: "v2", Path: lim, InstalledAt: time.Unix(2000, 0).UTC(),
		Files: []RecordFile{
			{RelPath: "helper", Size: int64(len(b)), SHA256: shaHex(b), Executable: true},
			{RelPath: "run", Size: int64(len(a)), SHA256: shaHex(a), Executable: true},
		},
		Descriptor: testDescriptor("", "run"),
	}
	must(t, l.Add(limited))
	// A descriptor without entry points permits nothing (spec 5.5): no
	// legacy fallback to "every executable file".
	free := filepath.Join(e.bins, "free", "v3")
	must(t, os.MkdirAll(free, 0o755))
	must(t, os.WriteFile(filepath.Join(free, "x"), a, 0o755))
	must(t, l.Add(Record{
		JobID: "j3", Kind: "binary", Name: "free", Version: "v3", Path: free, InstalledAt: time.Unix(3000, 0).UTC(),
		Files:      []RecordFile{{RelPath: "x", Size: int64(len(a)), SHA256: shaHex(a), Executable: true}},
		Descriptor: testDescriptor(""),
	}))
	want := []string{filepath.Join(legacy.Path, "bin", "server"), filepath.Join(lim, "run")}
	sort.Strings(want)
	if got := l.Entrypoints(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Entrypoints = %v, want %v", got, want)
	}
	if got := l.ExecutablePaths(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ExecutablePaths = %v, want %v", got, want)
	}
	for _, p := range want {
		if inst, err := l.VerifyInstalledBinary(p); !inst || err != nil {
			t.Fatalf("%s: installed=%v err=%v", p, inst, err)
		}
	}
	if inst, err := l.VerifyInstalledBinary(filepath.Join(lim, "helper")); inst || err != nil {
		t.Fatalf("non-entry-point: installed=%v err=%v", inst, err)
	}
	if inst, err := l.VerifyInstalledBinary(filepath.Join(free, "x")); inst || err != nil {
		t.Fatalf("zero-entry-point descriptor: installed=%v err=%v", inst, err)
	}
}

// TestZeroEntrypointDescriptorPermitsNothing pins spec 5.5 natively: a
// script-less binary package whose descriptor declares no entry points has
// nothing startable. Lookup, both verifications, the warm check and the
// inventory all refuse or omit every one of its executables, while the
// same files without a descriptor keep the legacy rule.
func TestZeroEntrypointDescriptorPermitsNothing(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	dir := filepath.Join(e.bins, "plat", "v1")
	must(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
	a, b := []byte("server"), []byte("tool")
	must(t, os.WriteFile(filepath.Join(dir, "bin", "server"), a, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "bin", "tool"), b, 0o755))
	files := []RecordFile{
		{RelPath: "bin/server", Size: int64(len(a)), SHA256: shaHex(a), Executable: true},
		{RelPath: "bin/tool", Size: int64(len(b)), SHA256: shaHex(b), Executable: true},
	}
	must(t, l.Add(Record{
		JobID: "j1", Kind: "binary", Name: "plat", Version: "v1", Path: dir, InstalledAt: time.Unix(1000, 0).UTC(),
		Files: files, Descriptor: testDescriptor(""),
	}))
	if got := l.Entrypoints(); len(got) != 0 {
		t.Fatalf("Entrypoints = %v, want none", got)
	}
	for _, rel := range []string{"bin/server", "bin/tool"} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if _, _, ok := l.Lookup(p); ok {
			t.Fatalf("%s: Lookup found a zero-entry-point descriptor file", rel)
		}
		if inst, err := l.VerifyInstalledBinary(p); inst || err != nil {
			t.Fatalf("%s: VerifyInstalledBinary installed=%v err=%v", rel, inst, err)
		}
		if inst, err := l.CheckInstalledBinaryWarm(p); inst || err != nil {
			t.Fatalf("%s: CheckInstalledBinaryWarm installed=%v err=%v", rel, inst, err)
		}
	}
	// The same files without a descriptor keep the legacy rule.
	must(t, l.Remove("j1"))
	must(t, l.Add(Record{
		JobID: "j2", Kind: "binary", Name: "plat", Version: "v1", Path: dir, InstalledAt: time.Unix(2000, 0).UTC(),
		Files: files,
	}))
	if got := l.Entrypoints(); len(got) != 2 {
		t.Fatalf("legacy Entrypoints = %v, want both executables", got)
	}
	if inst, err := l.VerifyInstalledBinary(filepath.Join(dir, "bin", "tool")); !inst || err != nil {
		t.Fatalf("legacy: installed=%v err=%v", inst, err)
	}
}

func TestLedgerWSLRecords(t *testing.T) {
	e := newLedgerEnv(t)
	dirs := LedgerDirs{Binaries: e.bins, Models: e.models, WSLRoots: map[string]string{"Ubuntu": "/home/op/ai"}}
	l := OpenLedger(e.ledgerPath(), dirs, t.Logf)
	sha := strings.Repeat("a", 64)
	wsl := func(kind, p string) Record {
		return Record{
			JobID: "w", Kind: kind, Target: "wsl:Ubuntu", Path: p, InstalledAt: time.Unix(1, 0).UTC(),
			Files: []RecordFile{{RelPath: "a", Size: 1, SHA256: sha}},
		}
	}
	for _, ok := range []Record{
		wsl("binary", "/home/op/ai/binaries/vllm/v1"),
		wsl("model", "/home/op/ai/models/chat/qwen3"),
	} {
		if err := l.validate(ok, true); err != nil {
			t.Errorf("%s: %v", ok.Path, err)
		}
	}
	bad := []Record{
		wsl("binary", "/home/op/ai/binaries/vllm"),
		wsl("binary", "/home/op/ai/binaries/vllm/v1/x"),
		wsl("binary", "/home/op/ai/models/chat/qwen3"),
		wsl("model", "/home/op/ai/models/nocat/qwen3"),
		wsl("binary", "/home/op/ai/binaries/vllm/../v1"),
		wsl("binary", "/home/op/ai/binaries//vllm/v1"),
		wsl("binary", "home/op/ai/binaries/vllm/v1"),
		wsl("binary", "/home/op/other/binaries/vllm/v1"),
		wsl("binary", `/home/op/ai/binaries/vllm\x/v1`),
	}
	other := wsl("binary", "/home/op/ai/binaries/vllm/v1")
	other.Target = "wsl:Debian"
	empty := other
	empty.Target = "wsl:"
	weird := other
	weird.Target = "ssh:Ubuntu"
	bad = append(bad, other, empty, weird)
	for _, r := range bad {
		if err := l.validate(r, true); err == nil {
			t.Errorf("accepted %s %s %s", r.Target, r.Kind, r.Path)
		}
	}
	// A WSL pending record is left as it is at open. A committed WSL record
	// is listed (Records, with its target) but never indexed natively, and
	// one without descriptor entry points has no WSL entry point either.
	must(t, l.Begin(wsl("binary", "/home/op/ai/binaries/vllm/v1")))
	c := wsl("binary", "/home/op/ai/binaries/llama/v2")
	c.JobID = "w2"
	must(t, l.Add(c))
	l2 := OpenLedger(e.ledgerPath(), dirs, t.Logf)
	if !l2.Pending("w") || len(l2.ReconciledAtOpen()) != 0 {
		t.Fatalf("WSL pending reconciled: pending=%v %v", l2.Pending("w"), l2.ReconciledAtOpen())
	}
	if rs := l2.Records(); len(rs) != 1 || rs[0].JobID != "w2" || rs[0].Target != "wsl:Ubuntu" {
		t.Fatalf("Records = %+v, want the committed WSL record", rs)
	}
	if len(l2.Entrypoints()) != 0 || len(l2.WSLEntrypoints()) != 0 {
		t.Fatalf("entry points: native %v, WSL %v; want none", l2.Entrypoints(), l2.WSLEntrypoints())
	}
	if v := ledgerVersionOf(t, e.ledgerPath()); v != 2 {
		t.Fatalf("version %d, want 2", v)
	}
	// Without the root configured both are dormant, and still kept when the
	// ledger is next written.
	l3 := e.open(t)
	if l3.Pending("w") {
		t.Fatal("a WSL pending record without its root must be dormant")
	}
	must(t, l3.Add(writePackage(t, e.bins, "n1", time.Unix(5, 0).UTC())))
	raw, _ := os.ReadFile(e.ledgerPath())
	if !strings.Contains(string(raw), `"w2"`) {
		t.Fatal("dormant WSL record dropped")
	}
}

func TestLedgerCorruptKeepsSnapshotFiles(t *testing.T) {
	e := newLedgerEnv(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, e.open(t), rec)
	must(t, os.WriteFile(e.ledgerPath(), []byte("{"), 0o600))
	e.open(t)
	if _, err := os.Stat(filepath.Join(e.state, "server-agent-install-snapshots", "j1.json")); err != nil {
		t.Fatalf("a corrupt ledger's snapshot file was removed: %v", err)
	}
}

// forgeLedger writes a ledger document holding records and pending as they
// are, bypassing every check (a hand-edited or damaged ledger).
func forgeLedger(t *testing.T, e ledgerEnv, records, pending []Record) {
	t.Helper()
	raw, err := json.Marshal(ledgerDoc{Version: 2, Records: records, Pending: pending})
	must(t, err)
	must(t, os.WriteFile(e.ledgerPath(), raw, 0o600))
}

func TestLedgerNativeRecordShape(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	sha := strings.Repeat("a", 64)
	rec := func(kind, p string) Record {
		return Record{JobID: "j", Kind: kind, Path: p, Files: []RecordFile{{RelPath: "a", Size: 1, SHA256: sha}}}
	}
	for _, ok := range []Record{
		rec("binary", filepath.Join(e.bins, "vllm", "v1")),
		rec("model", filepath.Join(e.models, "chat", "qwen3")),
	} {
		if err := l.validate(ok, false); err != nil {
			t.Errorf("%s: %v", ok.Path, err)
		}
	}
	for _, bad := range []Record{
		rec("binary", filepath.Join(e.bins, "vllm")),
		rec("binary", filepath.Join(e.bins, "vllm", "v1", "sub")),
		rec("binary", filepath.Join(e.bins, ".staging", "v1")),
		rec("model", filepath.Join(e.models, "nocat", "qwen3")),
		rec("model", filepath.Join(e.models, "chat")),
	} {
		if err := l.validate(bad, false); err == nil {
			t.Errorf("accepted %s", bad.Path)
		}
	}
}

// TestReconcileNeverRemovesAnotherRecordsTree: the removal of an interrupted
// scripted install is refused (the disk left untouched, the record kept
// pending, the job interrupted) when its path is not the two-segment shape
// below the install dir, or equals or nests with the path of any other
// record, dormant ones included.
func TestReconcileNeverRemovesAnotherRecordsTree(t *testing.T) {
	type setup struct {
		records, pending []Record
		keep             []string // trees that must survive
	}
	cases := map[string]func(t *testing.T, e ledgerEnv) setup{
		"depth-1 path": func(t *testing.T, e ledgerEnv) setup {
			other := writeScriptedPackage(t, e.bins, "j1") // <bins>/vllm/v1, another job's tree
			p := other
			p.JobID, p.Path = "j2", filepath.Join(e.bins, "vllm")
			return setup{pending: []Record{p}, keep: []string{other.Path}}
		},
		"descendant of a dormant committed tree": func(t *testing.T, e ledgerEnv) setup {
			tree := writeScriptedPackage(t, e.bins, "j1")
			outer := tree
			outer.Phase, outer.Path = "", filepath.Join(e.bins, "vllm") // forged, invalid shape: dormant
			p := tree
			p.JobID = "j2"
			return setup{records: []Record{outer}, pending: []Record{p}, keep: []string{tree.Path}}
		},
		"ancestor of a dormant committed tree": func(t *testing.T, e ledgerEnv) setup {
			tree := writeScriptedPackage(t, e.bins, "j1")
			inner := tree
			inner.Phase, inner.Path = "", filepath.Join(tree.Path, "venv") // forged, invalid shape: dormant
			p := tree
			p.JobID = "j2"
			return setup{records: []Record{inner}, pending: []Record{p}, keep: []string{inner.Path}}
		},
		"path held by a dormant record": func(t *testing.T, e ledgerEnv) setup {
			tree := writeScriptedPackage(t, e.bins, "j1")
			held := tree
			held.Phase, held.SnapshotDigest = "", strings.Repeat("b", 64) // no snapshot file: dormant
			p := tree
			p.JobID = "j2"
			return setup{records: []Record{held}, pending: []Record{p}, keep: []string{tree.Path}}
		},
		"path nesting with another pending record": func(t *testing.T, e ledgerEnv) setup {
			tree := writeScriptedPackage(t, e.bins, "j1")
			inner := tree
			inner.JobID, inner.Phase, inner.Path = "j3", "", filepath.Join(tree.Path, "venv") // dormant pending
			p := tree
			p.JobID = "j2"
			return setup{pending: []Record{p, inner}, keep: []string{inner.Path}}
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			e := newLedgerEnv(t)
			su := mk(t, e)
			must(t, Seal(filepath.Join(e.bins, "vllm", "v1")))
			forgeLedger(t, e, su.records, su.pending)
			before := snapshotTree(t, e.bins)
			l := e.open(t)
			if after := snapshotTree(t, e.bins); after != before {
				t.Fatalf("disk touched:\n%s\n--\n%s", before, after)
			}
			for _, k := range su.keep {
				if _, err := os.Stat(k); err != nil {
					t.Fatalf("%s removed: %v", k, err)
				}
			}
			if got := l.ReconciledAtOpen()["j2"]; got != "" && got != ReconcileInterrupted {
				t.Fatalf("outcome %q", got)
			}
		})
	}
}

// countSnapshotHashes counts the snapshot verifier's file hashes for the rest
// of the test.
func countSnapshotHashes(t *testing.T) *int {
	t.Helper()
	n := new(int)
	orig := hashFile
	hashFile = func(p string) (string, int64, error) { *n++; return orig(p) }
	t.Cleanup(func() { hashFile = orig })
	return n
}

// TestCheckInstalledBinaryWarm pins the stat-only check the runtime makes on
// its event loop: a warm cache answers (true, nil) without hashing, a file
// the cache does not cover as it is now is ErrVerificationCold, a path that is
// not an entry point (or one being deleted) is not installed. Legacy and
// snapshot records alike.
func TestCheckInstalledBinaryWarm(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		e := newLedgerEnv(t)
		l := e.open(t)
		rec := writePackage(t, e.bins, "j1", time.Now())
		must(t, l.Add(rec))
		var n int
		l.hashFn = func(f *os.File) (string, error) { n++; return hashOpenFile(f) }
		exe := filepath.Join(rec.Path, "bin", "server")
		if inst, err := l.CheckInstalledBinaryWarm(exe); !inst || !errors.Is(err, ErrVerificationCold) || n != 0 {
			t.Fatalf("cold: installed=%v err=%v hashes=%d", inst, err, n)
		}
		if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil || n != 2 {
			t.Fatalf("verify: installed=%v err=%v hashes=%d", inst, err, n)
		}
		n = 0
		if inst, err := l.CheckInstalledBinaryWarm(exe); !inst || err != nil || n != 0 {
			t.Fatalf("warm hit: installed=%v err=%v hashes=%d", inst, err, n)
		}
		later := time.Now().Add(time.Hour)
		must(t, os.Chtimes(filepath.Join(rec.Path, "lib.so"), later, later))
		if inst, err := l.CheckInstalledBinaryWarm(exe); !inst || !errors.Is(err, ErrVerificationCold) || n != 0 {
			t.Fatalf("touched: installed=%v err=%v hashes=%d", inst, err, n)
		}
		if inst, err := l.CheckInstalledBinaryWarm(filepath.Join(rec.Path, "lib.so")); inst || err != nil {
			t.Fatalf("non-entry point: installed=%v err=%v", inst, err)
		}
		// A definitive stat-level failure is reported as such, not as cold.
		must(t, os.WriteFile(filepath.Join(rec.Path, "planted.so"), []byte("x"), 0o644))
		if _, err := l.CheckInstalledBinaryWarm(exe); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("planted file: %v", err)
		}
		must(t, os.Remove(filepath.Join(rec.Path, "planted.so")))
		l.Prewarm(context.Background())
		l.MarkDeleting("j1")
		if inst, err := l.CheckInstalledBinaryWarm(exe); inst || err != nil {
			t.Fatalf("marked deleting: installed=%v err=%v", inst, err)
		}
		if n != 1 {
			t.Fatalf("hashed %d files, want 1 (the touched file, by Prewarm)", n)
		}
	})
	t.Run("snapshot", func(t *testing.T) {
		e := newLedgerEnv(t)
		l := e.open(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		installScripted(t, l, rec)
		n := countSnapshotHashes(t)
		entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
		if inst, err := l.CheckInstalledBinaryWarm(entry); !inst || !errors.Is(err, ErrVerificationCold) || *n != 0 {
			t.Fatalf("cold: installed=%v err=%v hashes=%d", inst, err, *n)
		}
		if inst, err := l.VerifyInstalledBinary(entry); !inst || err != nil || *n == 0 {
			t.Fatalf("verify: installed=%v err=%v hashes=%d", inst, err, *n)
		}
		*n = 0
		if inst, err := l.CheckInstalledBinaryWarm(entry); !inst || err != nil || *n != 0 {
			t.Fatalf("warm hit: installed=%v err=%v hashes=%d", inst, err, *n)
		}
		lib := filepath.Join(rec.Path, "venv", "lib.py")
		later := time.Now().Add(time.Hour)
		must(t, os.Chtimes(lib, later, later))
		if inst, err := l.CheckInstalledBinaryWarm(entry); !inst || !errors.Is(err, ErrVerificationCold) || *n != 0 {
			t.Fatalf("touched: installed=%v err=%v hashes=%d", inst, err, *n)
		}
		if inst, err := l.CheckInstalledBinaryWarm(filepath.Join(rec.Path, "venv", "bin", "pip")); inst || err != nil {
			t.Fatalf("non-entry point: installed=%v err=%v", inst, err)
		}
		l.MarkDeleting("j1")
		if inst, err := l.CheckInstalledBinaryWarm(entry); inst || err != nil {
			t.Fatalf("marked deleting: installed=%v err=%v", inst, err)
		}
	})
}

// TestReverifyWarmsSnapshotRecords: Prewarm leaves snapshot records to
// Reverify, which hashes their trees into the snapshot cache, so the first
// start's warm check after the prewarm loop's pass hits.
func TestReverifyWarmsSnapshotRecords(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	n := countSnapshotHashes(t)
	l.Prewarm(context.Background())
	if *n != 0 {
		t.Fatalf("Prewarm hashed %d files of a snapshot record", *n)
	}
	entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
	if inst, err := l.CheckInstalledBinaryWarm(entry); !inst || !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("after Prewarm only: installed=%v err=%v", inst, err)
	}
	l.Reverify(context.Background())
	if *n == 0 {
		t.Fatal("Reverify hashed nothing of the snapshot record")
	}
	*n = 0
	if inst, err := l.CheckInstalledBinaryWarm(entry); !inst || err != nil || *n != 0 {
		t.Fatalf("after Reverify: installed=%v err=%v hashes=%d", inst, err, *n)
	}
	// A cancelled context hashes nothing.
	later := time.Now().Add(time.Hour)
	must(t, os.Chtimes(filepath.Join(rec.Path, "venv", "lib.py"), later, later))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.Reverify(ctx)
	l.Prewarm(ctx)
	if *n != 0 {
		t.Fatalf("a cancelled pass hashed %d files", *n)
	}
}

// signalled reports (and consumes) a pending signal on c.
func signalled(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// rewriteSealed replaces the content of the sealed file rel and restores its
// mode. Only that file's change time moves (Seal would touch every file's).
func rewriteSealed(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Lstat(p)
	must(t, err)
	must(t, os.Chmod(p, 0o644))
	must(t, os.WriteFile(p, data, 0o644))
	must(t, os.Chmod(p, fi.Mode().Perm()))
}

// TestReverifyReportsChange: after an on-disk edit, Reverify makes the
// inventory entry carry verification failed / "file changed" and a digest
// recomputed from the disk that differs from the record's; it notifies on the
// state change only; a restored tree is ok again.
func TestReverifyReportsChange(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	committed, _ := l.Committed("j1")
	in := ledgerInstaller(t, e, l, nil)
	sub := l.Subscribe()

	l.Reverify(context.Background())
	if !signalled(sub) {
		t.Fatal("the first result was not signalled")
	}
	got := inventoryEntry(t, in, "j1")
	if got.Verification == nil || got.Verification.State != VerificationOK || got.SnapshotDigest != committed.SnapshotDigest {
		t.Fatalf("intact tree: %+v %+v", got, got.Verification)
	}
	firstAt := got.Verification.At

	rewriteSealed(t, rec.Path, "venv/lib.py", []byte("print('changed')\n"))
	l.Reverify(context.Background())
	if !signalled(sub) {
		t.Fatal("ok -> failed was not signalled")
	}
	got = inventoryEntry(t, in, "j1")
	disk, err := TakeSnapshot(rec.Path)
	must(t, err)
	if got.Verification == nil || got.Verification.State != VerificationFailed || got.Verification.Class != "file changed" ||
		got.SnapshotDigest == "" || got.SnapshotDigest == committed.SnapshotDigest || got.SnapshotDigest != SnapshotDigest(disk) ||
		got.Verification.At.Before(firstAt) {
		t.Fatalf("changed tree: %+v %+v", got, got.Verification)
	}

	// An unchanged result: no signal, and nothing new for the inventory
	// (At still says since when the result holds).
	_, delivered := in.PendingInstalledPackages()
	delivered()
	l.Reverify(context.Background())
	if signalled(sub) {
		t.Fatal("an unchanged state was signalled")
	}
	if p, _ := in.PendingInstalledPackages(); p != nil {
		t.Fatalf("an unchanged result re-offered the inventory: %v", *p)
	}
	if v := l.Verifications()["j1"]; !v.At.Equal(got.Verification.At) {
		t.Fatalf("an unchanged result moved At: %v -> %v", got.Verification.At, v.At)
	}

	rewriteSealed(t, rec.Path, "venv/lib.py", []byte("print(1)\n"))
	l.Reverify(context.Background())
	if !signalled(sub) {
		t.Fatal("failed -> ok was not signalled")
	}
	if got := inventoryEntry(t, in, "j1"); got.Verification.State != VerificationOK || got.SnapshotDigest != committed.SnapshotDigest {
		t.Fatalf("restored tree: %+v %+v", got, got.Verification)
	}
}

// TestReverifyDigestChangeSignals: a failed tree whose content changes again
// keeps state and class but changes the recomputed digest: a real change,
// signalled and offered to the inventory with a new At.
func TestReverifyDigestChangeSignals(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	in := ledgerInstaller(t, e, l, nil)
	rewriteSealed(t, rec.Path, "venv/lib.py", []byte("one\n"))
	l.Reverify(context.Background())
	first := inventoryEntry(t, in, "j1")
	_, delivered := in.PendingInstalledPackages()
	delivered()
	sub := l.Subscribe()
	rewriteSealed(t, rec.Path, "venv/lib.py", []byte("two, longer\n"))
	l.Reverify(context.Background())
	if !signalled(sub) {
		t.Fatal("a digest change was not signalled")
	}
	p, _ := in.PendingInstalledPackages()
	if p == nil || len(*p) != 1 {
		t.Fatalf("inventory after a digest change = %v", p)
	}
	got := (*p)[0]
	if got.SnapshotDigest == first.SnapshotDigest || got.SnapshotDigest == "" || got.Verification.Class != "file changed" ||
		!got.Verification.At.After(first.Verification.At) {
		t.Fatalf("after a digest change: %+v %+v (before %+v)", got, got.Verification, first.Verification)
	}
}

// TestRepeatedVerifiesChangeNothing: verifications that confirm the stored
// result, through Reverify or a start's VerifyInstalledBinary (which the
// binary inventory's rescans call too), neither signal nor make the
// inventory resend, and keep At; a real change does both.
func TestRepeatedVerifiesChangeNothing(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	in := ledgerInstaller(t, e, l, nil)
	entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
	l.Reverify(context.Background())
	at := l.Verifications()["j1"].At
	gen := l.VerificationGen()
	_, delivered := in.PendingInstalledPackages()
	delivered()
	sub := l.Subscribe()
	quiet := func(what string) {
		t.Helper()
		if signalled(sub) {
			t.Fatalf("%s: signalled", what)
		}
		if p, _ := in.PendingInstalledPackages(); p != nil {
			t.Fatalf("%s: inventory re-offered", what)
		}
		if v := l.Verifications()["j1"]; !v.At.Equal(at) || l.VerificationGen() != gen {
			t.Fatalf("%s: At %v -> %v, gen %d -> %d", what, at, v.At, gen, l.VerificationGen())
		}
	}
	for i := 0; i < 2; i++ {
		time.Sleep(2 * time.Millisecond) // a later check time
		l.Reverify(context.Background())
		quiet("ok Reverify")
		if inst, err := l.VerifyInstalledBinary(entry); !inst || err != nil {
			t.Fatalf("installed=%v err=%v", inst, err)
		}
		quiet("ok VerifyInstalledBinary")
	}

	rewriteSealed(t, rec.Path, "venv/lib.py", []byte("print('changed')\n"))
	if _, err := l.VerifyInstalledBinary(entry); !errors.Is(err, ErrInstalledFileChanged) {
		t.Fatalf("changed tree: %v", err)
	}
	if !signalled(sub) {
		t.Fatal("ok -> failed by a start was not signalled")
	}
	p, delivered := in.PendingInstalledPackages()
	if p == nil || (*p)[0].Verification.State != VerificationFailed || !(*p)[0].Verification.At.After(at) {
		t.Fatalf("inventory after a failed start = %v", p)
	}
	delivered()
	at, gen = l.Verifications()["j1"].At, l.VerificationGen()
	for i := 0; i < 2; i++ {
		time.Sleep(2 * time.Millisecond)
		if _, err := l.VerifyInstalledBinary(entry); !errors.Is(err, ErrInstalledFileChanged) {
			t.Fatalf("changed tree: %v", err)
		}
		quiet("failed VerifyInstalledBinary")
	}
	// Reverify recomputes the digest the start could not: a change.
	l.Reverify(context.Background())
	if !signalled(sub) {
		t.Fatal("the recomputed digest was not signalled")
	}
	_, delivered = in.PendingInstalledPackages()
	delivered()
	at, gen = l.Verifications()["j1"].At, l.VerificationGen()
	for i := 0; i < 2; i++ {
		time.Sleep(2 * time.Millisecond)
		l.Reverify(context.Background())
		quiet("failed Reverify")
		if _, err := l.VerifyInstalledBinary(entry); !errors.Is(err, ErrInstalledFileChanged) {
			t.Fatalf("changed tree: %v", err)
		}
		quiet("failed VerifyInstalledBinary after Reverify")
	}
}

// TestReverifyHashesOnlyChangedFiles: Reverify goes through the snapshot
// hash cache: a second run hashes nothing, a changed file is the only one
// hashed again.
func TestReverifyHashesOnlyChangedFiles(t *testing.T) {
	for _, c := range []struct {
		name string
		data []byte
	}{{"same size", []byte("print(2)\n")}, {"other size", []byte("print('other size')\n")}} {
		t.Run(c.name, func(t *testing.T) {
			e := newLedgerEnv(t)
			l := e.open(t)
			rec := writeScriptedPackage(t, e.bins, "j1")
			installScripted(t, l, rec)
			n := countSnapshotHashes(t)
			l.Reverify(context.Background())
			if *n == 0 {
				t.Fatal("the first Reverify hashed nothing")
			}
			*n = 0
			l.Reverify(context.Background())
			if *n != 0 {
				t.Fatalf("a warm Reverify hashed %d files", *n)
			}
			rewriteSealed(t, rec.Path, "venv/lib.py", c.data)
			l.Reverify(context.Background())
			if *n != 1 {
				t.Fatalf("Reverify after one change hashed %d files, want 1", *n)
			}
			if v := l.Verifications()["j1"]; v.State != VerificationFailed || v.Class != "file changed" {
				t.Fatalf("verification = %+v", v)
			}
		})
	}
}

// TestReverifyStopsInsideTheWalk: a cancel takes effect between two files of
// one tree, and a cancelled run stores no result.
func TestReverifyStopsInsideTheWalk(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	orig := hashFile
	hashFile = func(p string) (string, int64, error) { n++; cancel(); return orig(p) }
	t.Cleanup(func() { hashFile = orig })
	l.Reverify(ctx)
	if n != 1 {
		t.Fatalf("a cancelled Reverify hashed %d files, want 1", n)
	}
	if _, ok := l.Verifications()["j1"]; ok {
		t.Fatal("a cancelled Reverify stored a result")
	}
}

// TestVerifyInstalledBinaryUpdatesVerification: a start's full verification
// of a snapshot record is a re-verification too: it stores the state (and,
// when the tree verified, the digest) and signals a state change.
func TestVerifyInstalledBinaryUpdatesVerification(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	committed, _ := l.Committed("j1")
	sub := l.Subscribe()
	entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
	if inst, err := l.VerifyInstalledBinary(entry); !inst || err != nil {
		t.Fatalf("installed=%v err=%v", inst, err)
	}
	v, ok := l.Verifications()["j1"]
	if !ok || v.State != VerificationOK || v.Digest != committed.SnapshotDigest || v.At.IsZero() || !signalled(sub) {
		t.Fatalf("after an ok start: %+v %v", v, ok)
	}
	rewriteSealed(t, rec.Path, "venv/lib.py", []byte("print('changed')\n"))
	// The warm check on the event loop never stores anything.
	if _, err := l.CheckInstalledBinaryWarm(entry); err == nil {
		t.Fatal("warm check passed a changed tree")
	}
	if v := l.Verifications()["j1"]; v.State != VerificationOK || signalled(sub) {
		t.Fatalf("the warm check stored a result: %+v", v)
	}
	if _, err := l.VerifyInstalledBinary(entry); !errors.Is(err, ErrInstalledFileChanged) {
		t.Fatalf("changed tree: %v", err)
	}
	if v := l.Verifications()["j1"]; v.State != VerificationFailed || v.Class != "file changed" || !signalled(sub) {
		t.Fatalf("after a failed start: %+v", v)
	}
	// A plain record never gets a verification state.
	plain := writePackage(t, e.bins, "j2", time.Now())
	must(t, l.Add(plain))
	if _, err := l.VerifyInstalledBinary(filepath.Join(plain.Path, "bin", "server")); err != nil {
		t.Fatal(err)
	}
	l.Reverify(context.Background())
	if _, ok := l.Verifications()["j2"]; ok {
		t.Fatal("a plain record has a verification state")
	}
	// Remove drops the state with the record.
	must(t, l.Remove("j1"))
	if _, ok := l.Verifications()["j1"]; ok {
		t.Fatal("a removed record kept its verification state")
	}
}

// TestVerificationClassAllowlisted: the reported class is one of the
// runtime's allowlisted classes, never a verifier's own wording.
func TestVerificationClassAllowlisted(t *testing.T) {
	for err, want := range map[error]string{
		ErrInstalledFileMissing:                            "file missing",
		ErrInstalledFileChanged:                            "file changed",
		ErrInstalledUnexpectedFile:                         "unexpected file",
		ErrInstalledLinkChanged:                            "link changed",
		fmt.Errorf("wrapped: %w", ErrInstalledFileChanged): "file changed",
		errors.New("open /secret/path: denied"):            "verification error",
		&verifyError{"x", "/some/path"}:                    "verification error",
	} {
		if got := verificationClass(err); got != want {
			t.Errorf("verificationClass(%v) = %q, want %q", err, got, want)
		}
	}
}

// TestRemovedRecordDropsFreshResult: a successful check leaves a fresh
// result for the entry point; removing the record drops it, and a record
// added again under the same job starts without one.
func TestRemovedRecordDropsFreshResult(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	must(t, l.Add(rec))
	exe := filepath.Join(rec.Path, "bin", "server")
	if inst, at, err := l.CheckInstalledEntrypoint(exe); !inst || !at.IsZero() || !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("before any check: %v %v %v", inst, at, err)
	}
	before := time.Now()
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("verify: %v %v", inst, err)
	}
	if inst, at, err := l.CheckInstalledEntrypoint(exe); !inst || err != nil || at.Before(before.Add(-time.Second)) || at.After(time.Now()) {
		t.Fatalf("after verify: %v %v %v", inst, at, err)
	}
	must(t, l.Remove("j1"))
	if inst, at, err := l.CheckInstalledEntrypoint(exe); inst || !at.IsZero() || err != nil {
		t.Fatalf("after Remove: %v %v %v", inst, at, err)
	}
	must(t, l.Add(rec))
	if inst, _, err := l.CheckInstalledEntrypoint(exe); !inst || !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("added again: %v %v, want cold", inst, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.fresh) != 0 {
		t.Fatalf("fresh kept %d entries", len(l.fresh))
	}
}

// TestEntrypointCheckIsStatOnly pins what the loop's check looks at: the
// deleting mark and the entry point's identity, nothing else -- no hashing,
// no walk (a file planted in the tree is the off-loop checks' to find).
func TestEntrypointCheckIsStatOnly(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	must(t, l.Add(rec))
	exe := filepath.Join(rec.Path, "bin", "server")
	if _, err := l.CheckInstalledBinaryWarm(exe); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("warm check on a cold cache: %v", err)
	}
	if _, _, err := l.CheckInstalledEntrypoint(exe); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("a cold warm check left a result: %v", err)
	}
	must(t, firstErr(l.VerifyInstalledBinary(exe)))
	var n int
	l.hashFn = func(f *os.File) (string, error) { n++; return hashOpenFile(f) }
	must(t, os.WriteFile(filepath.Join(rec.Path, "planted.so"), []byte("x"), 0o644))
	if inst, _, err := l.CheckInstalledEntrypoint(exe); !inst || err != nil || n != 0 {
		t.Fatalf("entry-point check: %v %v, hashes %d", inst, err, n)
	}
	// The warm check walks and finds it; its failure drops the result.
	if _, err := l.CheckInstalledBinaryWarm(exe); !errors.Is(err, ErrInstalledUnexpectedFile) {
		t.Fatalf("warm check: %v", err)
	}
	if _, _, err := l.CheckInstalledEntrypoint(exe); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("after a failed check: %v, want cold", err)
	}
	must(t, os.Remove(filepath.Join(rec.Path, "planted.so")))
	// A warm check that succeeds stores a result too, without hashing.
	if inst, err := l.CheckInstalledBinaryWarm(exe); !inst || err != nil || n != 0 {
		t.Fatalf("warm check: %v %v, hashes %d", inst, err, n)
	}
	if _, _, err := l.CheckInstalledEntrypoint(exe); err != nil {
		t.Fatalf("after a warm check: %v", err)
	}
	// A replaced entry point is "changed".
	data, err := os.ReadFile(exe)
	must(t, err)
	must(t, os.Remove(exe))
	must(t, os.WriteFile(exe, data, 0o755))
	if inst, at, err := l.CheckInstalledEntrypoint(exe); !inst || at.IsZero() || !errors.Is(err, ErrEntrypointChanged) {
		t.Fatalf("replaced entry point: %v %v %v", inst, at, err)
	}
	must(t, os.Remove(exe))
	if _, _, err := l.CheckInstalledEntrypoint(exe); !errors.Is(err, ErrEntrypointChanged) {
		t.Fatalf("missing entry point: %v", err)
	}
}

func firstErr(_ bool, err error) error { return err }

// TestFreshResultDroppedByMarkAndFailures: a delete mark drops the result (and
// clearing it does not bring it back); a check that began before a drop
// stores nothing; a delete that lands during a failing check makes the path
// not installed rather than a failure class.
func TestFreshResultDroppedByMarkAndFailures(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	must(t, l.Add(rec))
	exe := filepath.Join(rec.Path, "bin", "server")
	must(t, firstErr(l.VerifyInstalledBinary(exe)))
	l.MarkDeleting("j1")
	if inst, _, err := l.CheckInstalledEntrypoint(exe); inst || err != nil {
		t.Fatalf("marked: %v %v", inst, err)
	}
	l.ClearDeleting("j1")
	if _, _, err := l.CheckInstalledEntrypoint(exe); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("mark cleared: %v, want cold (the mark dropped the result)", err)
	}
	// A mark set and cleared while a check runs: that check stores nothing.
	later := time.Now().Add(time.Hour)
	must(t, os.Chtimes(filepath.Join(rec.Path, "lib.so"), later, later)) // forces a hash
	l.hashFn = func(f *os.File) (string, error) {
		l.MarkDeleting("j1")
		l.ClearDeleting("j1")
		return hashOpenFile(f)
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("verify: %v %v", inst, err)
	}
	if _, _, err := l.CheckInstalledEntrypoint(exe); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("a check that began before a drop stored a result: %v", err)
	}
	// A delete that marks the package while a check fails: not installed.
	must(t, os.Chtimes(filepath.Join(rec.Path, "lib.so"), later.Add(time.Hour), later.Add(time.Hour)))
	l.hashFn = func(*os.File) (string, error) {
		l.MarkDeleting("j1")
		return "", errors.New("gone")
	}
	if inst, err := l.VerifyInstalledBinary(exe); inst || err != nil {
		t.Fatalf("delete during a failing verify: %v %v, want not installed", inst, err)
	}
}

// TestReverifyFeedsFreshResults: a verified snapshot record's entry points
// get fresh results from Reverify (a start then needs no check of its own);
// a failed Reverify drops them.
func TestReverifyFeedsFreshResults(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	installScripted(t, l, rec)
	entry := filepath.Join(rec.Path, "venv", "bin", "vllm")
	if _, _, err := l.CheckInstalledEntrypoint(entry); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("before Reverify: %v", err)
	}
	l.Reverify(context.Background())
	if inst, at, err := l.CheckInstalledEntrypoint(entry); !inst || at.IsZero() || err != nil {
		t.Fatalf("after Reverify: %v %v %v", inst, at, err)
	}
	if inst, _, err := l.CheckInstalledEntrypoint(filepath.Join(rec.Path, "venv", "bin", "pip")); inst || err != nil {
		t.Fatalf("non-entry point: %v %v", inst, err)
	}
	must(t, Unseal(rec.Path))
	must(t, os.WriteFile(filepath.Join(rec.Path, "venv", "extra.so"), []byte("x"), 0o644))
	must(t, Seal(rec.Path))
	l.Reverify(context.Background())
	if _, _, err := l.CheckInstalledEntrypoint(entry); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("after a failed Reverify: %v, want cold", err)
	}
	// The prepared snapshot is built once per record.
	l.mu.Lock()
	p1 := l.snapPrep["j1"]
	l.mu.Unlock()
	l.Reverify(context.Background())
	l.mu.Lock()
	p2 := l.snapPrep["j1"]
	l.mu.Unlock()
	if p1 == nil || p1 != p2 {
		t.Fatalf("prepared snapshot rebuilt or missing: %p %p", p1, p2)
	}
	must(t, l.Remove("j1"))
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.snapPrep) != 0 || len(l.fresh) != 0 {
		t.Fatalf("after Remove: snapPrep %d, fresh %d", len(l.snapPrep), len(l.fresh))
	}
}

// TestFreshResultTimedAtCheckEnd: verifiedAt is when the check ended, not
// when it began, so a check that outlasts the freshness window is not stale
// on arrival.
func TestFreshResultTimedAtCheckEnd(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	must(t, l.Add(rec))
	exe := filepath.Join(rec.Path, "bin", "server")
	var inHash time.Time
	l.hashFn = func(f *os.File) (string, error) {
		time.Sleep(20 * time.Millisecond)
		inHash = time.Now()
		return hashOpenFile(f)
	}
	must(t, firstErr(l.VerifyInstalledBinary(exe)))
	_, at, err := l.CheckInstalledEntrypoint(exe)
	if err != nil {
		t.Fatalf("after verify: %v", err)
	}
	if inHash.IsZero() || at.Before(inHash) {
		t.Fatalf("verifiedAt %v is before the hash ran (%v): timed at the check's start", at, inHash)
	}
}

// TestRemoveAndReAddDuringCheck: a check that began before the job was
// removed and added again (same job ID) stores no result.
func TestRemoveAndReAddDuringCheck(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	must(t, l.Add(rec))
	exe := filepath.Join(rec.Path, "bin", "server")
	once := false
	l.hashFn = func(f *os.File) (string, error) {
		if !once {
			once = true
			must(t, l.Remove("j1"))
			must(t, l.Add(rec))
		}
		return hashOpenFile(f)
	}
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("verify: %v %v", inst, err)
	}
	if !once {
		t.Fatal("the check never hashed")
	}
	if _, _, err := l.CheckInstalledEntrypoint(exe); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("a check that began before Remove + Add stored a result: %v", err)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"encoding/json"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLedger is an in-memory PackageLedger with injectable write failures.
type fakeLedger struct {
	mu                  sync.Mutex
	recs, pend          map[string]Record
	beginErr, commitErr error
	begins              int
	sub                 chan struct{}
}

func newFakeLedger() *fakeLedger {
	return &fakeLedger{recs: map[string]Record{}, pend: map[string]Record{}, sub: make(chan struct{}, 1)}
}

func (l *fakeLedger) Begin(r Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.begins++
	if l.beginErr != nil {
		return l.beginErr
	}
	l.pend[r.JobID] = r
	return nil
}

func (l *fakeLedger) Commit(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.commitErr != nil {
		return l.commitErr
	}
	r, ok := l.pend[id]
	if !ok {
		return ErrLedgerNotPending
	}
	delete(l.pend, id)
	l.recs[id] = r
	return nil
}

func (l *fakeLedger) SetSnapshot(id string, entries []SnapshotEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.pend[id]
	if !ok {
		return ErrLedgerNotPending
	}
	r.SnapshotDigest = SnapshotDigest(entries)
	l.pend[id] = r
	return nil
}

func (l *fakeLedger) ReconciledAtOpen() map[string]ReconcileOutcome { return nil }

func (l *fakeLedger) PendingWSL(string) []WSLPending { return nil }

func (l *fakeLedger) SettleWSL(string, ReconcileOutcome, bool) error { return ErrLedgerNotPending }

func (l *fakeLedger) Abort(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.pend, id)
	return nil
}

func (l *fakeLedger) Committed(id string) (Record, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[id]
	return r, ok
}

func (l *fakeLedger) Remove(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.recs, id)
	delete(l.pend, id)
	return nil
}

func (l *fakeLedger) Records() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Record, 0, len(l.recs))
	for _, r := range l.recs {
		out = append(out, r)
	}
	sortRecords(out)
	return out
}

func (l *fakeLedger) Subscribe() <-chan struct{} { return l.sub }

func (l *fakeLedger) Snapshot(string) ([]SnapshotEntry, bool) { return nil, false }

func (l *fakeLedger) Verifications() map[string]PackageVerification { return nil }

func (l *fakeLedger) VerificationGen() uint64 { return 0 }

func (l *fakeLedger) SetWSLStats(string, []StatKey) {}

func (l *fakeLedger) MarkDeleting(string) {}

func (l *fakeLedger) ClearDeleting(string) {}

func (l *fakeLedger) Pending(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.pend[id]
	return ok
}

func (l *fakeLedger) begun() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.begins
}

// ledgerInstaller is an installer on a ledgerEnv's dirs with its real ledger.
func ledgerInstaller(t *testing.T, e ledgerEnv, led *Ledger, inUse func() []string) *Installer {
	t.Helper()
	in, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models, Ledger: led, BinariesInUse: inUse})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	return in
}

func deleteDoc(deletes ...transfer.InstalledDelete) transfer.Document {
	return transfer.Document{ETag: "d", Target: &transfer.TargetSection{Deletes: deletes}}
}

// TestInstallReconcilesToDoneAfterCrash: the installer records the install as
// pending before the rename; a crash between the rename and Commit
// leaves the pending record and the tree at the final path. The next
// OpenLedger verifies and commits it, and the job -- still in the document --
// then reports done with its result instead of install.target_exists.
func TestInstallReconcilesToDoneAfterCrash(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte(strings.Repeat("w", 4000))
	src.set("job-1", data)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := ledgerInstaller(t, e, led, nil)
	var atCrash []byte
	in.afterRename = func() { atCrash, _ = os.ReadFile(e.ledgerPath()) }
	job := modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})
	in.Apply(docOf(job))
	first := waitPhase(t, in, "job-1", transfer.PhaseDone)
	in.Close()

	var doc ledgerDoc
	if err := json.Unmarshal(atCrash, &doc); err != nil || len(doc.Pending) != 1 || len(doc.Records) != 0 {
		t.Fatalf("ledger at the rename must hold exactly the pending record: %s (%v)", atCrash, err)
	}
	// The crash: the process died after the rename, before Commit.
	if err := os.WriteFile(e.ledgerPath(), atCrash, 0o600); err != nil {
		t.Fatal(err)
	}
	led2 := e.open(t)
	if led2.ReconciledAtOpen()["job-1"] != ReconcileCommitted || led2.Pending("job-1") {
		t.Fatal("the pending install was not reconciled to committed")
	}
	in2 := ledgerInstaller(t, e, led2, nil)
	in2.Apply(docOf(job))
	r := waitPhase(t, in2, "job-1", transfer.PhaseDone)
	final := filepath.Join(e.models, "chat", "qwen3")
	if r.Result == nil || r.Result.Path != final || len(r.Result.Files) != 1 || r.Result.Files[0].SHA256 != sha(data) {
		t.Fatalf("reconciled job report = %+v", r)
	}
	if r.BytesTotal != first.BytesTotal || r.BytesDone != r.BytesTotal {
		t.Fatalf("bytes = %d/%d, want %d", r.BytesDone, r.BytesTotal, first.BytesTotal)
	}
	// A different job for the same final path is still refused.
	other := modelCopy(t, srv, "job-2", "qwen3", tfile{"m.gguf", data})
	in2.Apply(docOf(job, other))
	if r := waitPhase(t, in2, "job-2", transfer.PhaseFailed); r.ErrorCode != CodeTargetExists {
		t.Fatalf("other job = %+v", r)
	}
}

// TestInstallRollbackRenameFailureKeepsPending: a cancel during the rename
// rolls the tree back; when the rename back fails and the tree cannot be
// removed entirely (Windows: a file held open; here a read-only directory),
// the pending record stays so the next OpenLedger reconciles it -- here the
// partial tree fails verification, so the record is dropped and the disk
// left untouched.
func TestInstallRollbackRenameFailureKeepsPending(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not block removal on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	src, srv := newFakeSource(t)
	a, b := []byte("weights-a"), []byte("weights-b")
	src.set("job-1", a, b)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := ledgerInstaller(t, e, led, nil)
	final := filepath.Join(e.models, "chat", "qwen3")
	tree := filepath.Join(e.models, ".staging", "job-1", treeName)
	in.afterRename = func() {
		// The rename back fails (its target is a non-empty directory) and
		// sub/ cannot be emptied.
		if err := os.MkdirAll(filepath.Join(tree, "blocker"), 0o755); err != nil {
			t.Error(err)
		}
		if err := os.Chmod(filepath.Join(final, "sub"), 0o500); err != nil {
			t.Error(err)
		}
		in.Apply(docOf()) // cancel while installing
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(final, "sub"), 0o755) })
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"a.gguf", a}, tfile{"sub/b.json", b})))
	waitFor(t, "job cancelled", func() bool { _, ok := jobReport(in, "job-1"); return !ok && led.Pending("job-1") })
	in.Close()
	if !led.Pending("job-1") || len(led.Records()) != 0 {
		t.Fatalf("pending=%v records=%d: the failed rollback must keep the pending record", led.Pending("job-1"), len(led.Records()))
	}
	if !exists(filepath.Join(final, "sub", "b.json")) {
		t.Fatal("the undeletable part of the tree is gone; the test did not exercise the failure")
	}
	led2 := e.open(t)
	if led2.Pending("job-1") || len(led2.Records()) != 0 || led2.ReconciledAtOpen()["job-1"] == ReconcileCommitted {
		t.Fatal("a partial tree must not be committed by reconcile")
	}
	if !exists(filepath.Join(final, "sub", "b.json")) {
		t.Fatal("reconcile touched the disk")
	}
}

// TestInstallWithoutLedgerStillInstalls: no ledger means Phase 3 behaviour,
// unrecorded, and never a panic.
func TestInstallWithoutLedgerStillInstalls(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-1", data)
	in, d := newLifecycle(t, Options{})
	in.Apply(docOf(modelCopy(t, srv, "job-1", "qwen3", tfile{"m.gguf", data})))
	waitPhase(t, in, "job-1", transfer.PhaseDone)
	if !exists(filepath.Join(d.mod, "chat", "qwen3", "m.gguf")) {
		t.Fatal("not installed")
	}
	if p, _ := in.PendingInstalledPackages(); p != nil {
		t.Fatal("an inventory without a ledger")
	}
	in.Apply(transfer.Document{Target: &transfer.TargetSection{Deletes: []transfer.InstalledDelete{{JobID: "del-1", InstallJobID: "job-1"}}}})
	if r := waitPhase(t, in, "del-1", transfer.PhaseFailed); r.ErrorCode != CodeLedgerUnavailable {
		t.Fatalf("delete without a ledger = %+v", r)
	}
	if !exists(filepath.Join(d.mod, "chat", "qwen3", "m.gguf")) {
		t.Fatal("a delete without a ledger removed files")
	}
}

func TestDeleteInstalledRefusesInUse(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	inUse := []string{filepath.Join(rec.Path, "bin", "server")}
	in := ledgerInstaller(t, e, led, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), inUse...)
	})
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	r := waitPhase(t, in, "del-1", transfer.PhaseFailed)
	if r.ErrorCode != CodePackageInUse || strings.Contains(r.ErrorMessage, rec.Path) {
		t.Fatalf("report = %+v", r)
	}
	if !exists(filepath.Join(rec.Path, "bin", "server")) || !exists(filepath.Join(rec.Path, "lib.so")) {
		t.Fatal("a refused delete removed files")
	}
	if _, ok := led.Committed("job-1"); !ok {
		t.Fatal("a refused delete dropped the record")
	}
	// A link to a package file in use counts too (compared by identity).
	if runtime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), "server-link")
		if err := os.Symlink(filepath.Join(rec.Path, "bin", "server"), link); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		inUse = []string{link}
		mu.Unlock()
		in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-2", InstallJobID: "job-1"}))
		if r := waitPhase(t, in, "del-2", transfer.PhaseFailed); r.ErrorCode != CodePackageInUse {
			t.Fatalf("link in use: %+v", r)
		}
	}
	// The instance stopped: the delete goes through.
	mu.Lock()
	inUse = []string{"/somewhere/else/llama-server"}
	mu.Unlock()
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-3", InstallJobID: "job-1"}))
	waitPhase(t, in, "del-3", transfer.PhaseDone)
	if exists(rec.Path) {
		t.Fatal("the package directory survived a delete")
	}
	if !exists(filepath.Join(e.bins, "llama")) {
		t.Fatal("a directory above the package path was removed")
	}
	if _, ok := led.Committed("job-1"); ok {
		t.Fatal("record kept after a delete")
	}
}

func TestDeleteInstalledKeepsForeignFiles(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	// Foreign: a file beside the binary, an unlisted empty directory (an
	// archive's), and -- where links work -- a link at a recorded path's
	// place inside a second package dir is covered by removeRecordedFile.
	foreign := filepath.Join(rec.Path, "bin", "notes.txt")
	if err := os.WriteFile(foreign, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rec.Path, "empty", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("victim"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := ledgerInstaller(t, e, led, nil)
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	if exists(filepath.Join(rec.Path, "bin", "server")) || exists(filepath.Join(rec.Path, "lib.so")) {
		t.Fatal("a recorded file survived")
	}
	if !exists(foreign) || !exists(filepath.Join(rec.Path, "bin")) || !exists(rec.Path) {
		t.Fatal("the foreign file or a directory holding it was removed")
	}
	if exists(filepath.Join(rec.Path, "empty")) {
		t.Fatal("an empty unlisted directory survived (it would block a reinstall)")
	}
	if _, ok := led.Committed("job-1"); ok {
		t.Fatal("record kept")
	}

	// A link planted at a recorded file's path is not followed or removed;
	// a recorded file reached through a linked directory is not touched.
	if runtime.GOOS == "windows" {
		return
	}
	rec2 := writePackage(t, filepath.Join(e.bins, "x"), "job-2", time.Now())
	rec2.Name, rec2.Version, rec2.Path = "llama2", "v2", filepath.Join(e.bins, "llama2", "v2")
	if err := os.MkdirAll(filepath.Dir(rec2.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(e.bins, "x", "llama", "v1"), rec2.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(e.bins, "x")); err != nil {
		t.Fatal(err)
	}
	if err := led.Add(rec2); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(rec2.Path, "lib.so")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(rec2.Path, "lib.so")); err != nil {
		t.Fatal(err)
	}
	victimDir := filepath.Join(t.TempDir(), "victimdir")
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victimDir, "server"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(rec2.Path, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(rec2.Path, "bin")); err != nil {
		t.Fatal(err)
	}
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-2", InstallJobID: "job-2"}))
	waitPhase(t, in, "del-2", transfer.PhaseDone)
	if !exists(outside) || !exists(filepath.Join(victimDir, "server")) {
		t.Fatal("a delete followed a link")
	}
	if _, err := os.Lstat(filepath.Join(rec2.Path, "lib.so")); err != nil {
		t.Fatal("the planted link itself was removed; it is not the recorded file")
	}
}

func TestDeleteInstalledIdempotent(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	in := ledgerInstaller(t, e, led, nil)
	del := transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}
	in.Apply(deleteDoc(del))
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	in.Close()
	// A restart with the delete still in the document re-runs it: done.
	led2 := e.open(t)
	in2 := ledgerInstaller(t, e, led2, nil)
	in2.Apply(deleteDoc(del))
	waitPhase(t, in2, "del-1", transfer.PhaseDone)
	// A package this agent never installed is done too, and nothing moved.
	in2.Apply(deleteDoc(del, transfer.InstalledDelete{JobID: "del-2", InstallJobID: "never"}))
	waitPhase(t, in2, "del-2", transfer.PhaseDone)
	// Leaving the document drops the entry from the report.
	in2.Apply(deleteDoc())
	if len(in2.Report().Jobs) != 0 {
		t.Fatalf("report after the document emptied = %+v", in2.Report().Jobs)
	}
	// An incomplete entry fails (an id shared with a copy job: see
	// TestDeleteInstalledIDSharedWithCopyIgnored).
	in2.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-3"}))
	if r := waitPhase(t, in2, "del-3", transfer.PhaseFailed); r.ErrorCode != CodeInvalidJob {
		t.Fatalf("incomplete delete = %+v", r)
	}
}

// TestDeleteThenReinstall: after a delete, the same package installs again
// (no leftover directory blocks it with install.target_exists).
func TestDeleteThenReinstall(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-b", archive)
	src.set("job-c", archive)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := ledgerInstaller(t, e, led, nil)
	in.Apply(docOf(binaryCopy(t, srv, "job-b", archive)))
	waitPhase(t, in, "job-b", transfer.PhaseDone)
	final := filepath.Join(e.bins, "llama.cpp", "b6100")
	if paths := led.ExecutablePaths(); len(paths) != 1 || paths[0] != filepath.Join(final, "llama-server") {
		t.Fatalf("executable paths = %v", paths)
	}
	in.Apply(transfer.Document{Target: &transfer.TargetSection{
		Copies:  []transfer.CopyJob{binaryCopy(t, srv, "job-b", archive)},
		Deletes: []transfer.InstalledDelete{{JobID: "del-1", InstallJobID: "job-b"}},
	}})
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	if exists(final) {
		t.Fatal("package survived the delete")
	}
	in.Apply(docOf(binaryCopy(t, srv, "job-c", archive)))
	waitPhase(t, in, "job-c", transfer.PhaseDone)
	if r, ok := led.Committed("job-c"); !ok || r.Path != final || r.Kind != pkgfmt.KindBinary {
		t.Fatal("reinstall not recorded")
	}
}

func TestInstalledPackagesInventoryDelta(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	in := ledgerInstaller(t, e, led, nil)
	// No packages yet: [] travels once.
	p, delivered := in.PendingInstalledPackages()
	if p == nil || len(*p) != 0 {
		t.Fatalf("first inventory = %v", p)
	}
	delivered()
	if p, _ := in.PendingInstalledPackages(); p != nil {
		t.Fatal("unchanged inventory resent")
	}
	at := time.Unix(1700000000, 0).UTC()
	rec := writePackage(t, e.bins, "job-1", at)
	if err := led.Begin(rec); err != nil {
		t.Fatal(err)
	}
	if p, _ := in.PendingInstalledPackages(); p != nil {
		t.Fatal("a pending record was listed")
	}
	if err := led.Commit("job-1"); err != nil {
		t.Fatal(err)
	}
	p, delivered = in.PendingInstalledPackages()
	if p == nil || len(*p) != 1 {
		t.Fatalf("after commit = %v", p)
	}
	got := (*p)[0]
	if got.JobID != "job-1" || got.PackageID != "p-job-1" || got.Kind != "binary" || got.Name != "llama" ||
		got.Version != "v1" || got.Digest != "d" || got.Path != rec.Path || got.Files != 2 ||
		got.Bytes != rec.Files[0].Size+rec.Files[1].Size || !got.InstalledAt.Equal(at) {
		t.Fatalf("package = %+v", got)
	}
	// Not delivered (failed push): offered again.
	if p, _ := in.PendingInstalledPackages(); p == nil {
		t.Fatal("undelivered inventory not offered again")
	}
	delivered()
	if p, _ := in.PendingInstalledPackages(); p != nil {
		t.Fatal("delivered inventory offered again")
	}
	in.ResendInstalledPackages()
	if p, _ := in.PendingInstalledPackages(); p == nil || len(*p) != 1 {
		t.Fatal("resend did not re-offer")
	}
	if err := led.Remove("job-1"); err != nil {
		t.Fatal(err)
	}
	if p, _ := in.PendingInstalledPackages(); p == nil || len(*p) != 0 {
		t.Fatalf("after remove = %v", p)
	}
}

// TestDeleteInstalledMarksBeforeAskingTheRuntime is the start/delete race:
// the runtime is asked which binaries are in use only after the record
// is marked deleting, so a start whose Permit runs after that answer finds the
// binary "not installed" and is refused. The runtime answers "nothing" on its
// first call and would report the binary on any later one; the delete asks
// exactly once, and during that call verification already refuses.
func TestDeleteInstalledMarksBeforeAskingTheRuntime(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(rec.Path, "bin", "server")
	if inst, err := led.VerifyInstalledBinary(bin); !inst || err != nil {
		t.Fatalf("before the delete: installed=%v err=%v", inst, err)
	}
	var calls int
	var installedDuring bool
	in := ledgerInstaller(t, e, led, func() []string {
		calls++
		// What the runtime's Permit answers for a start in the turn after
		// this query.
		inst, err := led.VerifyInstalledBinary(bin)
		if calls == 1 {
			installedDuring = inst || err != nil
			return nil
		}
		return []string{bin}
	})
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	if calls != 1 {
		t.Fatalf("BinariesInUse called %d times, want once", calls)
	}
	if installedDuring {
		t.Fatal("while the runtime was asked, the package still verified as installed: a start could race the delete")
	}
	if exists(rec.Path) {
		t.Fatal("package not removed")
	}
}

// TestDeleteInstalledInUseClearsMark: a refused delete leaves the package
// startable again.
func TestDeleteInstalledInUseClearsMark(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(rec.Path, "bin", "server")
	var markedDuring bool
	in := ledgerInstaller(t, e, led, func() []string {
		inst, _ := led.VerifyInstalledBinary(bin)
		markedDuring = !inst
		return []string{bin}
	})
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	if r := waitPhase(t, in, "del-1", transfer.PhaseFailed); r.ErrorCode != CodePackageInUse {
		t.Fatalf("report = %+v", r)
	}
	if !markedDuring {
		t.Fatal("the record was not marked while the runtime was asked")
	}
	if inst, err := led.VerifyInstalledBinary(bin); !inst || err != nil {
		t.Fatalf("after a refused delete: installed=%v err=%v, want the mark cleared", inst, err)
	}
}

// TestDeleteInstalledKeepsCaseVariantForeignFiles: on a case-insensitive
// volume a foreign LIB.so that replaced the recorded lib.so, and a foreign
// BIN/ that replaced the recorded bin/, resolve under the recorded spelling;
// the delete compares names byte-exactly and leaves both. (On a case-sensitive
// volume they are plainly different names and survive as well.)
func TestDeleteInstalledKeepsCaseVariantForeignFiles(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(rec.Path, "lib.so")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rec.Path, "LIB.so"), []byte("foreign lib"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(rec.Path, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rec.Path, "BIN"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rec.Path, "BIN", "server"), []byte("foreign server"), 0o755); err != nil {
		t.Fatal(err)
	}
	caseInsensitive := exists(filepath.Join(rec.Path, "lib.so"))
	t.Logf("case-insensitive volume: %v", caseInsensitive)
	in := ledgerInstaller(t, e, led, nil)
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	names := func(dir string) []string {
		ents, _ := os.ReadDir(dir)
		var out []string
		for _, en := range ents {
			out = append(out, en.Name())
		}
		return out
	}
	if got := names(rec.Path); len(got) != 2 || got[0] != "BIN" || got[1] != "LIB.so" {
		t.Fatalf("package dir after the delete = %v, want the foreign [BIN LIB.so]", got)
	}
	if got := names(filepath.Join(rec.Path, "BIN")); len(got) != 1 || got[0] != "server" {
		t.Fatalf("BIN after the delete = %v, want the foreign server", got)
	}
	if _, ok := led.Committed("job-1"); ok {
		t.Fatal("record kept")
	}
}

// TestDeleteInstalledModel: a model record is removed under the models dir
// (the root chosen by the record's kind); the category directory stays.
func TestDeleteInstalledModel(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	pkg := filepath.Join(e.models, "chat", "qwen3")
	if err := os.MkdirAll(filepath.Join(pkg, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := []byte("weights"), []byte(`{"k":1}`)
	if err := os.WriteFile(filepath.Join(pkg, "m.gguf"), a, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "sub", "c.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := Record{
		JobID: "job-m", PackageID: "p-m", Kind: pkgfmt.KindModel, Category: "chat", Name: "qwen3",
		Digest: "d", Path: pkg, InstalledAt: time.Now(),
		Files: []RecordFile{{RelPath: "m.gguf", Size: int64(len(a)), SHA256: shaHex(a)}, {RelPath: "sub/c.json", Size: int64(len(b)), SHA256: shaHex(b)}},
	}
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	// A binary package with the same relative layout must not be touched.
	bin := writePackage(t, e.bins, "job-b", time.Now())
	in := ledgerInstaller(t, e, led, nil)
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-m", InstallJobID: "job-m"}))
	waitPhase(t, in, "del-m", transfer.PhaseDone)
	if exists(pkg) || !exists(filepath.Join(e.models, "chat")) {
		t.Fatal("model package not removed, or its category directory removed")
	}
	if !exists(filepath.Join(bin.Path, "bin", "server")) {
		t.Fatal("a model delete touched the binaries dir")
	}
}

// TestDeleteInstalledIDSharedWithCopyIgnored: one id, one job -- a delete
// whose id is also a copy job of the document does nothing.
func TestDeleteInstalledIDSharedWithCopyIgnored(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	in := ledgerInstaller(t, e, led, nil)
	in.Apply(transfer.Document{Target: &transfer.TargetSection{
		Copies:  []transfer.CopyJob{{JobID: "dup"}},
		Deletes: []transfer.InstalledDelete{{JobID: "dup", InstallJobID: "job-1"}},
	}})
	r := waitPhase(t, in, "dup", transfer.PhaseFailed)
	if r.ErrorCode != CodeInvalidJob {
		t.Fatalf("report = %+v, want the copy's own refusal", r)
	}
	if n := len(in.Report().Jobs); n != 1 {
		t.Fatalf("report has %d entries, want the copy only", n)
	}
	time.Sleep(50 * time.Millisecond)
	if !exists(filepath.Join(rec.Path, "bin", "server")) {
		t.Fatal("the ignored delete removed the package")
	}
	if _, ok := led.Committed("job-1"); !ok {
		t.Fatal("the ignored delete dropped the record")
	}
}

// TestDeleteInstalledUncheckableEntryKeepsRecord (M1): an entry that cannot
// be checked (here: an unreadable directory) is a failure that keeps the
// record, not "not ours".
func TestDeleteInstalledUncheckableEntryKeepsRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions differ on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(rec.Path, "bin")
	if err := os.Chmod(binDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(binDir, 0o755) })
	in := ledgerInstaller(t, e, led, nil)
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	if r := waitPhase(t, in, "del-1", transfer.PhaseFailed); r.ErrorCode != CodeIOFailed {
		t.Fatalf("report = %+v", r)
	}
	if _, ok := led.Committed("job-1"); !ok {
		t.Fatal("record dropped though a recorded file could not be checked")
	}
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(binDir, "server")) {
		t.Fatal("the unchecked file was removed")
	}
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-2", InstallJobID: "job-1"}))
	waitPhase(t, in, "del-2", transfer.PhaseDone)
	if exists(rec.Path) {
		t.Fatal("the retried delete did not remove the package")
	}
}

// TestDeleteInstalledRefusesPackageDirSwappedBeforeOpen: a directory swapped
// onto the package path between the exact-name checks and opening the
// package root is not the checked directory (os.SameFile against the checked
// Lstat), so nothing in it is removed and the record stays.
func TestDeleteInstalledRefusesPackageDirSwappedBeforeOpen(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := writePackage(t, e.bins, "job-1", time.Now())
	if err := led.Add(rec); err != nil {
		t.Fatal(err)
	}
	// A foreign tree with the recorded leaf names, outside the package.
	foreign := filepath.Join(e.bins, "other", "v9")
	if err := os.MkdirAll(filepath.Join(foreign, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(foreign, "bin", "server"), filepath.Join(foreign, "lib.so")} {
		if err := os.WriteFile(f, []byte("foreign"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	in := ledgerInstaller(t, e, led, nil)
	moved := filepath.Join(e.bins, "llama", "v1-moved")
	in.beforePackageOpen = func() {
		if err := os.Rename(rec.Path, moved); err != nil {
			t.Error(err)
		}
		if err := os.Rename(foreign, rec.Path); err != nil {
			t.Error(err)
		}
	}
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-1"}))
	if r := waitPhase(t, in, "del-1", transfer.PhaseFailed); r.ErrorCode != CodeIOFailed {
		t.Fatalf("report = %+v", r)
	}
	for _, f := range []string{filepath.Join(rec.Path, "bin", "server"), filepath.Join(rec.Path, "lib.so")} {
		if !exists(f) {
			t.Errorf("a file of the swapped-in directory was removed: %s", f)
		}
	}
	if _, ok := led.Committed("job-1"); !ok {
		t.Fatal("record dropped though nothing was removed")
	}
	if _, _, ok := led.Lookup(filepath.Join(rec.Path, "bin", "server")); !ok {
		t.Fatal("the deleting mark was left behind")
	}
}

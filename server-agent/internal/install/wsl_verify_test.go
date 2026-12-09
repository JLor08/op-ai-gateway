// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// wslInstalled is a package committed into the WSL env's distro.
type wslInstalled struct {
	job   transfer.CopyJob
	final string // its Linux path (the temp root stands in for the distro)
	ep    string // its declared entry point's Linux path
}

// installWSLScripted commits the scripted package (createsVenv; entry point
// venv/bin/vllm) as job id into the distro.
func installWSLScripted(t *testing.T, w wslEnv, id string) wslInstalled {
	t.Helper()
	job := toWSL(scriptedCopy(t, w.src, w.srv, id, helperPlatform(t), createsVenv))
	w.in.Apply(docOf(job))
	if r := waitPhase(t, w.in, id, transfer.PhaseDone); r.ErrorCode != "" {
		t.Fatalf("install = %+v", r)
	}
	final := filepath.Join(w.root, "binaries", "llama.cpp", "b6100")
	return wslInstalled{job: job, final: final, ep: final + "/venv/bin/vllm"}
}

// installWSLScriptless commits a script-less package with a descriptor
// (entry point llama-server; lib/libggml.so is not one) as job id.
func installWSLScriptless(t *testing.T, w wslEnv, id string) wslInstalled {
	t.Helper()
	desc, err := json.Marshal(pkgfmt.Descriptor{Platform: pkgfmt.PlatformLinuxX8664, Entrypoints: []string{"llama-server"}})
	if err != nil {
		t.Fatal(err)
	}
	archive := tarGzOf(t,
		tarEnt{name: pkgfmt.DescriptorName, mode: 0o644, body: desc},
		tarEnt{name: "llama-server", mode: 0o755, body: []byte("#!/bin/sh\necho llama\n")},
		tarEnt{name: "lib/", mode: 0o755, dir: true},
		tarEnt{name: "lib/libggml.so", mode: 0o755, body: []byte(strings.Repeat("L", 3000))},
	)
	w.src.set(id, archive)
	job := toWSL(binaryCopy(t, w.srv, id, archive))
	w.in.Apply(docOf(job))
	if r := waitPhase(t, w.in, id, transfer.PhaseDone); r.ErrorCode != "" {
		t.Fatalf("install = %+v", r)
	}
	final := filepath.Join(w.root, "binaries", "llama.cpp", "b6100")
	return wslInstalled{job: job, final: final, ep: final + "/llama-server"}
}

// deleteWSL applies a delete of p's install job (its copy kept in the
// document, as the gateway does) and waits for phase.
func (w wslEnv) deleteWSL(t *testing.T, p wslInstalled, id, phase string) transfer.JobReport {
	t.Helper()
	w.in.Apply(transfer.Document{ETag: id, Target: &transfer.TargetSection{
		Copies:  []transfer.CopyJob{p.job},
		Deletes: []transfer.InstalledDelete{{JobID: id, InstallJobID: p.job.JobID}},
	}})
	return waitPhase(t, w.in, id, phase)
}

// commandsSince returns the helper commands after the first n.
func (w wslEnv) commandsSince(n int) []string { return w.stub.commands()[n:] }

// addForeign writes a file into a sealed directory of the package.
func addForeign(t *testing.T, dir, name string) string {
	t.Helper()
	fi, err := os.Stat(dir)
	must(t, err)
	must(t, os.Chmod(dir, 0o755))
	p := filepath.Join(dir, name)
	must(t, os.WriteFile(p, []byte("mine"), 0o644))
	must(t, os.Chmod(dir, fi.Mode().Perm()))
	return p
}

// verifyAnswers captures the helper's verify answers.
type verifyAnswers struct {
	mu  sync.Mutex
	got []wslVerifyAnswer
}

func (v *verifyAnswers) wrap(_ context.Context, _ []string, real func() ([]byte, error)) ([]byte, error) {
	out, err := real()
	var a wslVerifyAnswer
	if json.Unmarshal(out, &a) == nil {
		v.mu.Lock()
		v.got = append(v.got, a)
		v.mu.Unlock()
	}
	return out, err
}

func (v *verifyAnswers) last(t *testing.T) wslVerifyAnswer {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.got) == 0 {
		t.Fatal("no verify answer")
	}
	return v.got[len(v.got)-1]
}

func modeOf(t *testing.T, header string) string {
	t.Helper()
	var h struct {
		Mode  string            `json:"mode"`
		Cache []json.RawMessage `json:"cache"`
	}
	must(t, json.Unmarshal([]byte(header), &h))
	return h.Mode
}

// TestVerifyInstalledWSLSnapshot: the scripted package's declared entry
// point, and only it, is an installed WSL entry point. Before any check it
// is cold; the off-loop verification reconciles the distro first, verifies
// in snapshot mode with the hash cache the install's seal-snapshot left (so
// nothing is hashed again), stores a fresh result and the verification
// state. A foreign file fails it with its class, drops the result, stores
// the failed state with no digest (the helper recomputes none, and the
// reported digest is never the ledger's) and marks the last verdict failed
// until a later check passes.
func TestVerifyInstalledWSLSnapshot(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	if got := w.led.WSLEntrypoints(); !slices.Equal(got, []string{WSLEntrypointKey(testDistro, p.ep)}) {
		t.Fatalf("WSLEntrypoints = %v", got)
	}
	for _, c := range []struct{ distro, path string }{
		{testDistro, p.final + "/venv/bin/python"}, // in the snapshot, not an entry point
		{testDistro, p.final + "/log.txt"},
		{"Debian", p.ep},
		{strings.ToLower(testDistro), p.ep},
		{testDistro, p.final + "/venv/bin/../bin/vllm"},
	} {
		if inst, _, _ := w.led.CheckInstalledWSLWarm(c.distro, c.path); inst {
			t.Fatalf("%s %s reads as installed", c.distro, c.path)
		}
		if inst, err := w.led.VerifyInstalledWSL(c.distro, c.path); inst || err != nil {
			t.Fatalf("verify %s %s = %v %v", c.distro, c.path, inst, err)
		}
	}
	if inst, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); !inst || !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("before a check: %v %v, want installed and cold", inst, err)
	}

	answers := &verifyAnswers{}
	w.stub.wrapCmd("verify", answers.wrap)
	n := len(w.stub.commands())
	begin := time.Now()
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify = %v %v", inst, err)
	}
	if got := w.commandsSince(n); !slices.Equal(got, []string{"staging-list", "verify"}) {
		t.Fatalf("helper commands = %v, want the reconcile's listing, then verify", got)
	}
	hdrs := w.stub.headersOf("verify")
	if modeOf(t, hdrs[len(hdrs)-1]) != "snapshot" {
		t.Fatalf("verify header = %s", hdrs[len(hdrs)-1])
	}
	if a := answers.last(t); !a.Verified || a.Rehashed != 0 || len(a.Stats) == 0 {
		t.Fatalf("first verify answer = %+v, want verified with nothing hashed (the seal-snapshot's stats)", a)
	}
	inst, at, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep)
	if !inst || err != nil || at.Before(begin) {
		t.Fatalf("after a verify: %v %v %v", inst, at, err)
	}
	if v := w.led.Verifications()["job-s"]; v.State != VerificationOK {
		t.Fatalf("verification = %+v", v)
	}
	if w.led.WSLLastCheckFailed(testDistro, p.ep) {
		t.Fatal("a verified package reads as failed")
	}

	// A foreign file: "unexpected file", the result dropped, the state failed.
	addForeign(t, filepath.Join(p.final, "venv", "bin"), "planted")
	inst, err = w.led.VerifyInstalledWSL(testDistro, p.ep)
	var rc interface{ ReasonClass() string }
	if !inst || !errors.As(err, &rc) || rc.ReasonClass() != "unexpected file" {
		t.Fatalf("verify of a tampered tree = %v %v", inst, err)
	}
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("after a failed verify: %v, want cold", err)
	}
	if v := w.led.Verifications()["job-s"]; v.State != VerificationFailed || v.Class != "unexpected file" || v.Digest != "" {
		t.Fatalf("verification = %+v, want failed with no digest", v)
	}
	list, _ := w.in.PendingInstalledPackages()
	if list == nil || len(*list) != 1 || (*list)[0].SnapshotDigest != "" || (*list)[0].Verification.State != VerificationFailed {
		t.Fatalf("inventory after a failed check = %+v", list)
	}
	if !w.led.WSLLastCheckFailed(testDistro, p.ep) {
		t.Fatal("the failed verdict is not reported")
	}

	// A check without a verdict leaves the failed verdict in place.
	w.stub.wrapCmd("verify", func(context.Context, []string, func() ([]byte, error)) ([]byte, error) {
		return []byte("garbage"), nil
	})
	if _, err := w.led.VerifyInstalledWSL(testDistro, p.ep); err == nil {
		t.Fatal("a garbled answer verified")
	}
	if !w.led.WSLLastCheckFailed(testDistro, p.ep) {
		t.Fatal("a check without a verdict cleared the failed verdict")
	}
	w.stub.wrapCmd("verify", nil)

	// Repaired: a later verified check clears it; a verified check that
	// began before the failing one does not.
	dir := filepath.Join(p.final, "venv", "bin")
	must(t, os.Chmod(dir, 0o755))
	must(t, os.Remove(filepath.Join(dir, "planted")))
	must(t, os.Chmod(dir, 0o555))
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify of the repaired tree = %v %v", inst, err)
	}
	if w.led.WSLLastCheckFailed(testDistro, p.ep) {
		t.Fatal("a later verified check left the failed verdict")
	}
	now := time.Now()
	w.led.noteWSLVerdict("job-s", now, false)
	w.led.noteWSLVerdict("job-s", now.Add(-time.Second), true)
	if !w.led.WSLLastCheckFailed(testDistro, p.ep) {
		t.Fatal("a verified check that began before the failing one cleared it")
	}
	must(t, w.led.Remove("job-s"))
	w.led.mu.Lock()
	defer w.led.mu.Unlock()
	if len(w.led.wslFailed) != 0 {
		t.Fatalf("failed verdicts left after Remove: %v", w.led.wslFailed)
	}
}

// TestVerifyInstalledWSLRunning: the inventory's check verifies without the
// start's reconcile and within its caller's bound: a helper that does not
// answer in time stores nothing (neither a result nor a verdict) and leaves
// the package installed with the ctx's error.
func TestVerifyInstalledWSLRunning(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	n := len(w.stub.commands())
	if inst, err := w.led.VerifyInstalledWSLRunning(context.Background(), testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify = %v %v", inst, err)
	}
	if got := w.commandsSince(n); !slices.Equal(got, []string{"verify"}) {
		t.Fatalf("helper commands = %v, want verify only (no reconcile)", got)
	}
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); err != nil {
		t.Fatalf("not fresh after the check: %v", err)
	}

	w.stub.wrapCmd("verify", func(ctx context.Context, _ []string, _ func() ([]byte, error)) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	inst, err := w.led.VerifyInstalledWSLRunning(ctx, testDistro, p.ep)
	if !inst || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("verify past its bound = %v %v", inst, err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("the bound was not kept: %v", d)
	}
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); err != nil {
		t.Fatalf("a check cut off by its bound dropped the result: %v", err)
	}
	if w.led.WSLLastCheckFailed(testDistro, p.ep) {
		t.Fatal("a check cut off by its bound stored a failed verdict")
	}
}

// TestWSLFreshResultDrops: a fresh WSL result is dropped by the deleting
// mark (and not restored when it is cleared), by Remove, and by a failed
// re-verification; a check that began before a drop stores nothing.
func TestWSLFreshResultDrops(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	verified := func() {
		t.Helper()
		if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
			t.Fatalf("verify = %v %v", inst, err)
		}
		if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); err != nil {
			t.Fatalf("not fresh after a verify: %v", err)
		}
	}

	verified()
	w.led.MarkDeleting("job-s")
	if inst, _, _ := w.led.CheckInstalledWSLWarm(testDistro, p.ep); inst {
		t.Fatal("a marked package reads as installed")
	}
	w.led.ClearDeleting("job-s")
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("after the mark was cleared: %v, want cold (the result stays dropped)", err)
	}

	// A mark set while a check runs: the check stores nothing.
	w.stub.wrapCmd("verify", func(_ context.Context, _ []string, real func() ([]byte, error)) ([]byte, error) {
		w.led.MarkDeleting("job-s")
		w.led.ClearDeleting("job-s")
		return real()
	})
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify = %v %v", inst, err)
	}
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("a check that began before a drop stored a result: %v", err)
	}
	w.stub.wrapCmd("verify", nil)

	// A failed re-verification drops it.
	verified()
	planted := addForeign(t, filepath.Join(p.final, "venv", "bin"), "planted")
	w.led.Reverify(context.Background())
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("after a failed Reverify: %v, want cold", err)
	}
	dir := filepath.Dir(planted)
	must(t, os.Chmod(dir, 0o755))
	must(t, os.Remove(planted))
	must(t, os.Chmod(dir, 0o555))

	// Remove drops it with the record.
	verified()
	must(t, w.led.Remove("job-s"))
	if inst, _, _ := w.led.CheckInstalledWSLWarm(testDistro, p.ep); inst {
		t.Fatal("a removed record reads as installed")
	}
	if got := w.led.WSLEntrypoints(); len(got) != 0 {
		t.Fatalf("WSLEntrypoints after Remove = %v", got)
	}
	w.led.mu.Lock()
	defer w.led.mu.Unlock()
	if len(w.led.fresh) != 0 || len(w.led.wslStats) != 0 {
		t.Fatalf("fresh %v, stats %d left after Remove", w.led.fresh, len(w.led.wslStats))
	}
}

// TestVerifyInstalledWSLScriptless: a script-less WSL package starts from its
// declared entry point only, verified in archive mode against its file
// list; a WSL package without a descriptor has no startable entry point.
func TestVerifyInstalledWSLScriptless(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScriptless(t, w, "job-a")
	if got := w.led.WSLEntrypoints(); !slices.Equal(got, []string{WSLEntrypointKey(testDistro, p.ep)}) {
		t.Fatalf("WSLEntrypoints = %v", got)
	}
	if inst, _, _ := w.led.CheckInstalledWSLWarm(testDistro, p.final+"/lib/libggml.so"); inst {
		t.Fatal("an executable file that is no entry point reads as installed")
	}
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify = %v %v", inst, err)
	}
	hdrs := w.stub.headersOf("verify")
	if modeOf(t, hdrs[len(hdrs)-1]) != "archive" {
		t.Fatalf("verify header = %s", hdrs[len(hdrs)-1])
	}
	if _, ok := w.led.Verifications()["job-a"]; ok {
		t.Fatal("a script-less record got a verification state")
	}

	w2 := newWSLEnv(t, nil)
	archive := tarGz(t)
	w2.src.set("job-l", archive)
	w2.in.Apply(docOf(toWSL(binaryCopy(t, w2.srv, "job-l", archive))))
	waitPhase(t, w2.in, "job-l", transfer.PhaseDone)
	if got := w2.led.WSLEntrypoints(); len(got) != 0 {
		t.Fatalf("a WSL package without a descriptor lists %v", got)
	}
	if inst, _, _ := w2.led.CheckInstalledWSLWarm(testDistro, filepath.Join(w2.root, "binaries", "llama.cpp", "b6100", "llama-server")); inst {
		t.Fatal("a WSL package without a descriptor permits a start")
	}
}

// TestVerifyInstalledWSLReconcilesFirst: a start's verification settles the
// distro's pending records before it verifies (a pending record waits for
// the first call that may boot the distro).
func TestVerifyInstalledWSLReconcilesFirst(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	rel := "binaries/other/1"
	must(t, os.MkdirAll(filepath.Join(w.root, ".staging", "job-p", "tree"), 0o755))
	must(t, w.led.Begin(wslRecord(w, "job-p", rel, []RecordFile{{RelPath: "x", Size: 1, SHA256: strings.Repeat("0", 64)}}, false)))
	n := len(w.stub.commands())
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify = %v %v", inst, err)
	}
	got := w.commandsSince(n)
	if i, j := slices.Index(got, "probe"), slices.Index(got, "verify"); i < 0 || j < i {
		t.Fatalf("helper commands = %v, want the reconcile's probe before verify", got)
	}
	if w.led.Pending("job-p") {
		t.Fatal("the pending record was not settled")
	}
}

// TestReverifyWSLOnlyWhenRunning: a stopped distro's packages are never
// re-verified (no helper call at all: only the running list is asked); a
// running one's are, through the helper, storing the state and seeding the
// fresh result. A marked record is skipped.
func TestReverifyWSLOnlyWhenRunning(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	w.stub.setRunning(false)
	n := len(w.stub.commands())
	w.led.Reverify(context.Background())
	if got := w.commandsSince(n); len(got) != 0 {
		t.Fatalf("a stopped distro got helper calls: %v", got)
	}
	if _, ok := w.led.Verifications()["job-s"]; ok {
		t.Fatal("a stopped distro's package got a verification state")
	}
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); !errors.Is(err, ErrVerificationCold) {
		t.Fatalf("a stopped distro's package is fresh: %v", err)
	}

	w.stub.setRunning(true)
	n = len(w.stub.commands())
	w.led.Reverify(context.Background())
	if got := w.commandsSince(n); !slices.Equal(got, []string{"version", "statfs", "verify"}) {
		t.Fatalf("helper commands = %v, want the status check, then verify (no reconcile)", got)
	}
	if v := w.led.Verifications()["job-s"]; v.State != VerificationOK || v.Digest == "" {
		t.Fatalf("verification = %+v", v)
	}
	if _, _, err := w.led.CheckInstalledWSLWarm(testDistro, p.ep); err != nil {
		t.Fatalf("not fresh after a Reverify: %v", err)
	}

	w.led.MarkDeleting("job-s")
	n = len(w.stub.commands())
	w.led.Reverify(context.Background())
	if got := w.commandsSince(n); slices.Contains(got, "verify") {
		t.Fatalf("a marked record was re-verified: %v", got)
	}
}

// TestInventoryListsWSLRecords: the installed inventory lists a WSL package
// with its target, Linux path and, once checked, its snapshot digest and
// verification.
func TestInventoryListsWSLRecords(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	list, done := w.in.PendingInstalledPackages()
	if list == nil || len(*list) != 1 {
		t.Fatalf("inventory = %+v", list)
	}
	done()
	if e := (*list)[0]; e.Target != "wsl:"+testDistro || e.Path != p.final || e.Verification != nil {
		t.Fatalf("entry before a check = %+v", e)
	}
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("verify = %v %v", inst, err)
	}
	rec, _ := w.led.Committed("job-s")
	list, _ = w.in.PendingInstalledPackages()
	if list == nil || len(*list) != 1 {
		t.Fatalf("inventory = %+v", list)
	}
	if e := (*list)[0]; e.SnapshotDigest != rec.SnapshotDigest || e.Verification == nil || e.Verification.State != VerificationOK {
		t.Fatalf("entry after a check = %+v", e)
	}
	// The native passes leave the WSL record alone.
	w.led.Prewarm(context.Background())
}

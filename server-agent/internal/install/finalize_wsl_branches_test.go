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

// The failure and cleanup branches of a WSL install (finalize_wsl.go).

var errWSLConnLost = errors.New("wsl.exe: the connection to the distro was lost")

// lost is a stub wrap: the call never reaches the helper and has no answer.
func lost(context.Context, []string, func() ([]byte, error)) ([]byte, error) {
	return nil, errWSLConnLost
}

// ranThenLost is a stub wrap: the helper runs to its end, but its answer is
// lost.
func ranThenLost(_ context.Context, _ []string, real func() ([]byte, error)) ([]byte, error) {
	_, _ = real()
	return nil, errWSLConnLost
}

// packageRemoveFails is a remove wrap: a package removal (--rel) fails, a
// staging removal runs.
func packageRemoveFails(_ context.Context, args []string, real func() ([]byte, error)) ([]byte, error) {
	if slices.Contains(args, "--rel") {
		return []byte(`{"ok":false,"code":"copy.io_failed","message":"x"}`), errors.New("exit status 1")
	}
	return real()
}

// wslTestLedger wraps the ledger: Begin is counted, Commit fails for the
// jobs in failCommit.
type wslTestLedger struct {
	PackageLedger
	mu         sync.Mutex
	begins     int
	failCommit map[string]bool
}

func (l *wslTestLedger) Begin(r Record) error {
	l.mu.Lock()
	l.begins++
	l.mu.Unlock()
	return l.PackageLedger.Begin(r)
}

func (l *wslTestLedger) Commit(jobID string) error {
	l.mu.Lock()
	fail := l.failCommit[jobID]
	l.mu.Unlock()
	if fail {
		return errors.New("the ledger file could not be written")
	}
	return l.PackageLedger.Commit(jobID)
}

func (l *wslTestLedger) beginCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.begins
}

func newWSLEnvLedger(t *testing.T) (wslEnv, *wslTestLedger) {
	t.Helper()
	tl := &wslTestLedger{failCommit: map[string]bool{}}
	w := newWSLEnvWith(t, nil, func(l *Ledger) PackageLedger { tl.PackageLedger = l; return tl })
	return w, tl
}

func (w wslEnv) final() string { return filepath.Join(w.root, "binaries", "llama.cpp", "b6100") }

func (w wslEnv) stagingTree(id string) string { return filepath.Join(w.root, ".staging", id, "tree") }

// plainJob applies a plain binary copy id into the distro.
func (w wslEnv) plainJob(t *testing.T, id, version string) transfer.CopyJob {
	t.Helper()
	archive := tarGz(t)
	w.src.set(id, archive)
	j := toWSL(binaryCopy(t, w.srv, id, archive))
	j.Package.Version = version
	return j
}

// removeModes are the modes of the package removals the helper got.
func (w wslEnv) removeModes() []string {
	var modes []string
	for _, h := range w.stub.headersOf("remove") {
		var m struct {
			Mode string `json:"mode"`
		}
		_ = json.Unmarshal([]byte(h), &m)
		modes = append(modes, m.Mode)
	}
	return modes
}

// settleWithNextJob removes every job from the document, then runs another
// plain job (job-next, another version) whose reconcile settles what the
// earlier ones left.
func (w wslEnv) settleWithNextJob(t *testing.T, gone ...string) {
	t.Helper()
	w.in.Apply(docOf())
	for _, id := range gone {
		waitFor(t, id+" gone", func() bool { _, ok := jobReport(w.in, id); return !ok })
	}
	w.in.Apply(docOf(w.plainJob(t, "job-next", "b7000")))
	waitPhase(t, w.in, "job-next", transfer.PhaseDone)
}

func TestWSLRenameWithoutAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scripted bool
		rename   func(context.Context, []string, func() ([]byte, error)) ([]byte, error)
		modes    []string // the package removals the undo makes
	}{
		{"plain, renamed", false, ranThenLost, []string{"archive"}},
		{"plain, not renamed", false, lost, nil},
		{"scripted, renamed", true, ranThenLost, []string{"tree"}},
		{"scripted, not renamed", true, lost, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWSLEnv(t, nil)
			job := w.plainJob(t, "job-r", "b6100")
			if tc.scripted {
				job = toWSL(scriptedCopy(t, w.src, w.srv, "job-r", helperPlatform(t), createsVenv))
			}
			w.stub.wrapCmd("rename", tc.rename)
			w.in.Apply(docOf(job))
			r := waitPhase(t, w.in, "job-r", transfer.PhaseFailed)
			if r.ErrorCode != CodeWSLHelperUnavailable {
				t.Fatalf("report = %+v", r)
			}
			if exists(w.final()) || w.led.Pending("job-r") {
				t.Fatal("the tree or the pending record stayed")
			}
			if _, ok := w.led.Committed("job-r"); ok {
				t.Fatal("a failed rename committed")
			}
			if got := w.removeModes(); !slices.Equal(got, tc.modes) {
				t.Fatalf("package removals = %v, want %v", got, tc.modes)
			}
			waitFor(t, "distro staging removed", func() bool { return !exists(filepath.Join(w.root, ".staging", "job-r")) })
		})
	}

	t.Run("neither path after the rename aborts without any disk action", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		// The staged tree is gone and nothing reached the final path.
		w.stub.wrapCmd("rename", func(context.Context, []string, func() ([]byte, error)) ([]byte, error) {
			_ = os.RemoveAll(w.stagingTree("job-r"))
			return nil, errWSLConnLost
		})
		w.in.Apply(docOf(w.plainJob(t, "job-r", "b6100")))
		waitPhase(t, w.in, "job-r", transfer.PhaseFailed)
		if w.led.Pending("job-r") || exists(w.final()) || len(w.removeModes()) != 0 {
			t.Fatal("neither path did not just abort the record")
		}
	})

	t.Run("probe without an answer keeps the record and its staging", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		var mu sync.Mutex
		probes := 0
		w.stub.wrapCmd("probe", func(ctx context.Context, args []string, real func() ([]byte, error)) ([]byte, error) {
			mu.Lock()
			probes++
			n := probes
			mu.Unlock()
			if n == 1 { // the probe before Begin
				return real()
			}
			return nil, errWSLConnLost
		})
		w.stub.wrapCmd("rename", lost)
		w.in.Apply(docOf(w.plainJob(t, "job-r", "b6100")))
		waitPhase(t, w.in, "job-r", transfer.PhaseFailed)
		if !w.led.Pending("job-r") || !exists(w.stagingTree("job-r")) {
			t.Fatal("an undecided rename dropped its record or its staging (the evidence)")
		}
		if len(w.removeModes()) != 0 {
			t.Fatal("an undecided rename removed something at the final path")
		}
		// The next job's reconcile decides it: the staged tree is there and
		// nothing at the final path, so the rename never happened.
		w.stub.wrapCmd("probe", nil)
		w.stub.wrapCmd("rename", nil)
		w.settleWithNextJob(t, "job-r")
		if w.led.Pending("job-r") || w.led.ReconciledAtOpen()["job-r"] != ReconcileDropped {
			t.Fatalf("outcome = %v", w.led.ReconciledAtOpen()["job-r"])
		}
		if exists(filepath.Join(w.root, ".staging", "job-r")) {
			t.Fatal("the settled job's staging was not swept")
		}
		if len(w.removeModes()) != 0 {
			t.Fatal("the reconcile of a rename that never happened touched the final path")
		}
	})
}

func TestWSLCommitFails(t *testing.T) {
	t.Run("the tree is removed and the record aborted", func(t *testing.T) {
		w, tl := newWSLEnvLedger(t)
		tl.failCommit["job-c"] = true
		w.in.Apply(docOf(w.plainJob(t, "job-c", "b6100")))
		if r := waitPhase(t, w.in, "job-c", transfer.PhaseFailed); r.ErrorCode != CodeRecordFailed {
			t.Fatalf("report = %+v", r)
		}
		if exists(w.final()) || w.led.Pending("job-c") {
			t.Fatal("the uncommitted tree or its record stayed")
		}
		if got := w.removeModes(); !slices.Equal(got, []string{"archive"}) {
			t.Fatalf("package removals = %v", got)
		}
	})
	t.Run("a failed removal keeps the record for the next reconcile", func(t *testing.T) {
		w, tl := newWSLEnvLedger(t)
		tl.failCommit["job-c"] = true
		w.stub.wrapCmd("remove", packageRemoveFails)
		w.in.Apply(docOf(w.plainJob(t, "job-c", "b6100")))
		waitPhase(t, w.in, "job-c", transfer.PhaseFailed)
		if !w.led.Pending("job-c") || !exists(w.final()) || !exists(filepath.Join(w.root, ".staging", "job-c")) {
			t.Fatal("a failed undo did not keep the record, the tree and the staging")
		}
		w.stub.wrapCmd("remove", nil)
		w.settleWithNextJob(t, "job-c")
		// The rename happened and the tree verifies: the record commits.
		if _, ok := w.led.Committed("job-c"); !ok || w.led.ReconciledAtOpen()["job-c"] != ReconcileCommitted {
			t.Fatalf("outcome = %v", w.led.ReconciledAtOpen()["job-c"])
		}
		if exists(filepath.Join(w.root, ".staging", "job-c")) {
			t.Fatal("the settled job's staging was not swept")
		}
	})
}

func TestWSLScriptFailsAndRemovalFails(t *testing.T) {
	w := newWSLEnv(t, nil)
	w.stub.wrapCmd("remove", packageRemoveFails)
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-s", helperPlatform(t), "exit 3\n"))))
	waitPhase(t, w.in, "job-s", transfer.PhaseFailed)
	if !w.led.Pending("job-s") || !exists(w.final()) {
		t.Fatal("a failed tree removal did not keep the record and the tree")
	}
	w.stub.wrapCmd("remove", nil)
	w.settleWithNextJob(t, "job-s")
	if exists(w.final()) || w.led.Pending("job-s") || w.led.ReconciledAtOpen()["job-s"] != ReconcileInterrupted {
		t.Fatalf("outcome = %v", w.led.ReconciledAtOpen()["job-s"])
	}
	if got := w.removeModes(); !slices.Equal(got, []string{"tree"}) {
		t.Fatalf("package removals = %v", got)
	}
}

func TestWSLCancelAfterRename(t *testing.T) {
	w := newWSLEnv(t, nil)
	w.in.afterRename = func() { w.in.Apply(docOf()) }
	w.in.Apply(docOf(w.plainJob(t, "job-x", "b6100")))
	waitFor(t, "job gone", func() bool { _, ok := jobReport(w.in, "job-x"); return !ok })
	waitFor(t, "tree removed and record dropped", func() bool { return !exists(w.final()) && !w.led.Pending("job-x") })
	if _, ok := w.led.Committed("job-x"); ok {
		t.Fatal("a cancelled install committed")
	}
	if got := w.removeModes(); !slices.Equal(got, []string{"archive"}) {
		t.Fatalf("package removals = %v", got)
	}
}

func TestWSLTargetExists(t *testing.T) {
	foreign := func(t *testing.T, w wslEnv) string {
		t.Helper()
		p := filepath.Join(w.final(), "mine.txt")
		if err := os.MkdirAll(w.final(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("not the agent's"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Run("the probe before Begin", func(t *testing.T) {
		w, tl := newWSLEnvLedger(t)
		p := foreign(t, w)
		w.in.Apply(docOf(w.plainJob(t, "job-e", "b6100")))
		if r := waitPhase(t, w.in, "job-e", transfer.PhaseFailed); r.ErrorCode != CodeTargetExists {
			t.Fatalf("report = %+v", r)
		}
		if tl.beginCount() != 0 || w.led.Pending("job-e") {
			t.Fatal("a final path that exists already got a pending record")
		}
		if slices.Contains(w.stub.commands(), "rename") || len(w.removeModes()) != 0 || !exists(p) {
			t.Fatalf("helper commands = %v", w.stub.commands())
		}
	})
	t.Run("the rename's answer", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		// The probe does not see the foreign tree (it appeared after it).
		w.stub.answer("probe", `{"ok":true,"final_exists":false,"staging_tree_exists":true}`)
		foreign(t, w)
		w.in.Apply(docOf(w.plainJob(t, "job-e", "b6100")))
		if r := waitPhase(t, w.in, "job-e", transfer.PhaseFailed); r.ErrorCode != CodeTargetExists {
			t.Fatalf("report = %+v", r)
		}
		if w.led.Pending("job-e") || len(w.removeModes()) != 0 || !exists(filepath.Join(w.final(), "mine.txt")) {
			t.Fatal("an answered target_exists was not just aborted")
		}
	})
}

// before reports whether a occurs in cmds, followed later by b.
func before(cmds []string, a, b string) bool {
	i := slices.Index(cmds, a)
	return i >= 0 && slices.Index(cmds[i+1:], b) >= 0
}

// TestWSLCancelCallsHelperCancel: a cancelled run-script that never answers
// (the stdin EOF did not reach the helper) is followed by the helper's
// cancel command for the job, after the run-script call returned (its stdin
// closed) and before the tree is removed.
func TestWSLCancelCallsHelperCancel(t *testing.T) {
	w := newWSLEnv(t, nil)
	var cancelArgs []string
	var mu sync.Mutex
	w.stub.wrapCmd("run-script", func(ctx context.Context, _ []string, _ func() ([]byte, error)) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	w.stub.wrapCmd("cancel", func(_ context.Context, args []string, real func() ([]byte, error)) ([]byte, error) {
		mu.Lock()
		cancelArgs = slices.Clone(args)
		mu.Unlock()
		return real()
	})
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-k", helperPlatform(t), "sleep 60\n"))))
	waitPhase(t, w.in, "job-k", transfer.PhaseScripting)
	waitFor(t, "run-script called", func() bool { return slices.Contains(w.stub.commands(), "run-script") })
	w.in.Apply(docOf())
	waitFor(t, "tree removed and record dropped", func() bool { return !exists(w.final()) && !w.led.Pending("job-k") })
	cmds := w.stub.commands()
	if !before(cmds, "run-script", "cancel") || !before(cmds, "cancel", "remove") {
		t.Fatalf("helper commands = %v, want run-script, then cancel, then remove", cmds)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(cancelArgs, []string{"cancel", "--root", w.root, "--job", "job-k"}) {
		t.Fatalf("cancel args = %q", cancelArgs)
	}
}

// TestWSLScriptCancelFails: when the helper's cancel fails too, the script
// may still run, so the tree is not removed: the record stays pending (the
// job reports the cancel's cause). The next reconcile cancels first, then
// removes the tree.
func TestWSLScriptCancelFails(t *testing.T) {
	w := newWSLEnv(t, nil)
	w.in.opts.ScriptTimeout = 50 * time.Millisecond
	w.in.wslScriptGrace = 50 * time.Millisecond
	w.stub.wrapCmd("run-script", func(ctx context.Context, _ []string, _ func() ([]byte, error)) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	w.stub.wrapCmd("cancel", lost)
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-f", helperPlatform(t), "sleep 60\n"))))
	if r := waitPhase(t, w.in, "job-f", transfer.PhaseFailed); r.ErrorCode != CodeScriptTimeout {
		t.Fatalf("report = %+v", r)
	}
	if !w.led.Pending("job-f") || !exists(w.final()) || len(w.removeModes()) != 0 {
		t.Fatalf("a tree whose script could not be stopped was touched: pending=%v removals=%v", w.led.Pending("job-f"), w.removeModes())
	}
	if !exists(filepath.Join(w.root, ".staging", "job-f")) {
		t.Fatal("the staging of a pending record was removed")
	}
	// The reconcile keeps it while the cancel still fails ...
	n := len(w.stub.commands())
	w.in.Apply(docOf())
	waitFor(t, "job-f gone", func() bool { _, ok := jobReport(w.in, "job-f"); return !ok })
	if err := w.in.ReconcileWSLPending(context.Background(), testDistro); err != nil {
		t.Fatal(err)
	}
	if !w.led.Pending("job-f") || !exists(w.final()) || len(w.removeModes()) != 0 {
		t.Fatal("the reconcile removed a tree whose script could not be stopped")
	}
	// ... and cancels, then removes, once the cancel works.
	w.stub.wrapCmd("cancel", nil)
	if err := w.in.ReconcileWSLPending(context.Background(), testDistro); err != nil {
		t.Fatal(err)
	}
	if exists(w.final()) || w.led.Pending("job-f") || w.led.ReconciledAtOpen()["job-f"] != ReconcileInterrupted {
		t.Fatalf("outcome = %v", w.led.ReconciledAtOpen()["job-f"])
	}
	if cmds := w.stub.commands()[n:]; !before(cmds, "cancel", "remove") {
		t.Fatalf("reconcile commands = %v, want cancel before remove", cmds)
	}
}

func TestWSLRunScriptOuterBound(t *testing.T) {
	w := newWSLEnv(t, nil)
	w.in.opts.ScriptTimeout = 50 * time.Millisecond
	w.in.wslScriptGrace = 50 * time.Millisecond
	// A helper that never ends the script and never answers.
	w.stub.wrapCmd("run-script", func(ctx context.Context, _ []string, _ func() ([]byte, error)) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-t", helperPlatform(t), "sleep 60\n"))))
	if r := waitPhase(t, w.in, "job-t", transfer.PhaseFailed); r.ErrorCode != CodeScriptTimeout {
		t.Fatalf("report = %+v", r)
	}
	if exists(w.final()) || w.led.Pending("job-t") {
		t.Fatal("the timed-out install was not removed")
	}
	if cmds := w.stub.commands(); !before(cmds, "run-script", "cancel") || !before(cmds, "cancel", "remove") {
		t.Fatalf("helper commands = %v, want the helper's cancel before the removal", cmds)
	}
}

// wslRecord is a pending record of the distro at rel (binaries/<n>/<v>).
func wslRecord(w wslEnv, id, rel string, files []RecordFile, scripting bool) Record {
	parts := strings.Split(rel, "/")
	r := Record{
		JobID: id, PackageID: "pkg-" + id, Kind: pkgfmt.KindBinary, Name: parts[len(parts)-2], Version: parts[len(parts)-1],
		Digest: shaOf([]byte("d")), Path: w.root + "/" + rel, Files: files, InstalledAt: time.Now(), Target: "wsl:" + testDistro,
	}
	if scripting {
		r.Descriptor = &pkgfmt.Descriptor{Platform: pkgfmt.PlatformLinuxX8664, InstallScript: "install.sh", Entrypoints: []string{"venv/bin/vllm"}}
		r.Phase = PhaseScripting
	}
	return r
}

func writePkgTree(t *testing.T, dir string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWSLReconcileRecords(t *testing.T) {
	file := []byte("the recorded file")
	files := []RecordFile{{RelPath: "install.sh", Size: int64(len(file)), SHA256: shaOf(file)}}
	reconcile := func(t *testing.T, w wslEnv) {
		t.Helper()
		if err := w.in.ReconcileWSLPending(context.Background(), testDistro); err != nil {
			t.Fatal(err)
		}
	}
	begin := func(t *testing.T, w wslEnv, r Record) {
		t.Helper()
		if err := w.led.Begin(r); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a tree that does not verify is dropped with the disk untouched", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		begin(t, w, wslRecord(w, "job-v", "binaries/tool/1.0", files, false))
		other := []byte("another file of that size")
		writePkgTree(t, filepath.Join(w.root, "binaries", "tool", "1.0"), other)
		reconcile(t, w)
		if w.led.Pending("job-v") || w.led.ReconciledAtOpen()["job-v"] != ReconcileDropped {
			t.Fatalf("outcome = %v", w.led.ReconciledAtOpen()["job-v"])
		}
		if got, err := os.ReadFile(filepath.Join(w.root, "binaries", "tool", "1.0", "install.sh")); err != nil || string(got) != string(other) {
			t.Fatal("the dropped record's tree was touched")
		}
		if len(w.removeModes()) != 0 {
			t.Fatal("a dropped record was removed")
		}
	})
	t.Run("a verify without an answer keeps the record", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		begin(t, w, wslRecord(w, "job-v", "binaries/tool/1.0", files, false))
		writePkgTree(t, filepath.Join(w.root, "binaries", "tool", "1.0"), file)
		w.stub.wrapCmd("verify", lost)
		reconcile(t, w)
		if !w.led.Pending("job-v") {
			t.Fatal("an unverified record was settled")
		}
		if _, ok := w.led.ReconciledAtOpen()["job-v"]; ok {
			t.Fatal("an unverified record has an outcome")
		}
	})
	t.Run("a rename that never happened is dropped without touching the final path", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		begin(t, w, wslRecord(w, "job-p", "binaries/tool/1.0", files, false))
		begin(t, w, wslRecord(w, "job-s", "binaries/tool/2.0", files, true))
		writePkgTree(t, w.stagingTree("job-p"), file)
		writePkgTree(t, w.stagingTree("job-s"), file)
		reconcile(t, w)
		for _, id := range []string{"job-p", "job-s"} {
			if w.led.Pending(id) || w.led.ReconciledAtOpen()[id] != ReconcileDropped {
				t.Fatalf("%s outcome = %v", id, w.led.ReconciledAtOpen()[id])
			}
			// Settled: the sweep removes its staging.
			if exists(filepath.Join(w.root, ".staging", id)) {
				t.Fatalf("%s staging stayed", id)
			}
		}
		cmds := w.stub.commands()
		if slices.Contains(cmds, "verify") || len(w.removeModes()) != 0 {
			t.Fatalf("helper commands = %v", cmds)
		}
	})
	t.Run("both paths keep the record and its staging", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		begin(t, w, wslRecord(w, "job-b", "binaries/tool/1.0", files, false))
		writePkgTree(t, filepath.Join(w.root, "binaries", "tool", "1.0"), file)
		writePkgTree(t, w.stagingTree("job-b"), file)
		reconcile(t, w)
		if !w.led.Pending("job-b") || !exists(w.stagingTree("job-b")) {
			t.Fatal("an undecided record was settled or lost its staging")
		}
		if _, ok := w.led.ReconciledAtOpen()["job-b"]; ok {
			t.Fatal("an undecided record has an outcome")
		}
		if slices.Contains(w.stub.commands(), "verify") || len(w.removeModes()) != 0 {
			t.Fatalf("helper commands = %v", w.stub.commands())
		}
	})
	t.Run("neither path drops the record without any disk action", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		begin(t, w, wslRecord(w, "job-p", "binaries/tool/1.0", files, false))
		begin(t, w, wslRecord(w, "job-s", "binaries/tool/2.0", files, true))
		reconcile(t, w)
		for _, id := range []string{"job-p", "job-s"} {
			if w.led.Pending(id) || w.led.ReconciledAtOpen()[id] != ReconcileDropped {
				t.Fatalf("%s outcome = %v", id, w.led.ReconciledAtOpen()[id])
			}
		}
		if slices.Contains(w.stub.commands(), "verify") || len(w.removeModes()) != 0 {
			t.Fatalf("helper commands = %v", w.stub.commands())
		}
	})
}

// TestWSLReconcileNeverCallsForBadRecords: a pending record of a path this
// agent does not compute, or one that overlaps another record, never
// reaches the helper.
func TestWSLReconcileNeverCallsForBadRecords(t *testing.T) {
	file := []byte("x")
	files := []RecordFile{{RelPath: "install.sh", Size: 1, SHA256: shaOf(file)}}
	// onlySweep reconciles through an installer over led and checks that
	// the only helper call was the staging sweep's listing.
	onlySweep := func(t *testing.T, w wslEnv, led *Ledger) {
		t.Helper()
		in, err := New(Options{BinariesDir: w.e.bins, ModelsDir: w.e.models, Ledger: led, WSLTargets: map[string]*WSLTarget{testDistro: w.target}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(in.Close)
		before := len(w.stub.commands())
		if err := in.ReconcileWSLPending(context.Background(), testDistro); err != nil {
			t.Fatal(err)
		}
		if cmds := w.stub.commands()[before:]; !slices.Equal(cmds, []string{"staging-list"}) {
			t.Fatalf("helper commands = %v, want only the staging sweep", cmds)
		}
	}
	t.Run("overlaps", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		// Begin refuses a second record at one place, so both are written
		// into the ledger file as a tampered one would hold them; OpenLedger
		// keeps the second dormant, and the first overlaps it.
		o1 := wslRecord(w, "job-o1", "binaries/tool/1.0", files, false)
		o2 := wslRecord(w, "job-o2", "binaries/tool/1.0", files, false)
		b, err := json.Marshal(ledgerDoc{Version: ledgerVersionV2, Records: []Record{}, Pending: []Record{o1, o2}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(w.e.ledgerPath(), b, 0o600); err != nil {
			t.Fatal(err)
		}
		led := w.e.openWSL(t, w.root)
		pending := led.PendingWSL("wsl:" + testDistro)
		if len(pending) != 1 || !pending[0].Overlaps {
			t.Fatalf("pending = %+v", pending)
		}
		writePkgTree(t, filepath.Join(w.root, "binaries", "tool", "1.0"), file)
		onlySweep(t, w, led)
		if !led.Pending(pending[0].Record.JobID) {
			t.Fatal("an overlapping record was settled")
		}
	})
	t.Run("a path this agent does not compute", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		// The ledger knows the distro under another root than the target
		// has (a changed install_wsl_roots entry): its records are not at a
		// path this agent computes for the target.
		other := wslRootDir(t)
		led := OpenLedger(w.e.ledgerPath()+".other", LedgerDirs{Binaries: w.e.bins, Models: w.e.models, WSLRoots: map[string]string{testDistro: other}}, t.Logf)
		r := wslRecord(w, "job-bad", "binaries/tool/1.0", files, true)
		r.Path = other + "/binaries/tool/1.0"
		if err := led.Begin(r); err != nil {
			t.Fatal(err)
		}
		writePkgTree(t, filepath.Join(w.root, "binaries", "tool", "1.0"), file)
		onlySweep(t, w, led)
		if !led.Pending("job-bad") || led.ReconciledAtOpen()["job-bad"] != ReconcileInterrupted {
			t.Fatal("a scripting record that can not be settled is not kept as interrupted")
		}
	})
}

// TestWSLUndecidedOwnRecordAndSweep: a job whose own record the reconcile
// can not decide fails without rebuilding its staging (the evidence), and
// the sweep removes only the staging of jobs that are gone and settled.
func TestWSLUndecidedOwnRecordAndSweep(t *testing.T) {
	w := newWSLEnv(t, nil)
	file := []byte("x")
	files := []RecordFile{{RelPath: "install.sh", Size: 1, SHA256: shaOf(file)}}
	if err := w.led.Begin(wslRecord(w, "job-x", "binaries/llama.cpp/b6100", files, false)); err != nil {
		t.Fatal(err)
	}
	writePkgTree(t, w.final(), file)
	writePkgTree(t, w.stagingTree("job-x"), file)
	writePkgTree(t, w.stagingTree("job-old"), file) // a job no one has any more
	writePkgTree(t, w.stagingTree("job-live"), file)
	var mu sync.Mutex
	stagingRemoves := map[string]int{}
	w.stub.wrapCmd("remove", func(_ context.Context, args []string, real func() ([]byte, error)) ([]byte, error) {
		if i := slices.Index(args, "--job"); slices.Contains(args, "--staging") && i >= 0 {
			mu.Lock()
			stagingRemoves[args[i+1]]++
			mu.Unlock()
		}
		return real()
	})
	w.in.Apply(docOf(w.plainJob(t, "job-x", "b6100"), w.plainJob(t, "job-live", "b9000")))
	if r := waitPhase(t, w.in, "job-x", transfer.PhaseFailed); r.ErrorCode != CodeRecordFailed {
		t.Fatalf("report = %+v", r)
	}
	if !w.led.Pending("job-x") || !exists(w.stagingTree("job-x")) {
		t.Fatal("the undecided record or its staging was lost")
	}
	waitPhase(t, w.in, "job-live", transfer.PhaseDone)
	waitFor(t, "job-live's staging removed", func() bool { return !exists(filepath.Join(w.root, ".staging", "job-live")) })
	if exists(filepath.Join(w.root, ".staging", "job-old")) {
		t.Fatal("a stale staging was not swept")
	}
	mu.Lock()
	defer mu.Unlock()
	// job-old by the sweep; job-live only by itself, once it ended (the
	// sweep leaves a job of the document alone); job-x never.
	if stagingRemoves["job-old"] != 1 || stagingRemoves["job-live"] != 1 || stagingRemoves["job-x"] != 0 {
		t.Fatalf("staging removals = %v", stagingRemoves)
	}
}

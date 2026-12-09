// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// tarEnt is one entry of a test tar.gz.
type tarEnt struct {
	name string
	mode int64
	dir  bool
	body []byte
}

func tarGzOf(t *testing.T, ents ...tarEnt) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: tar.TypeReg, Size: int64(len(e.body))}
		if e.dir {
			h.Typeflag, h.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// hostPlatformOrSkip is this host's descriptor platform; a host without one
// cannot run a scripted package.
func hostPlatformOrSkip(t *testing.T) string {
	t.Helper()
	p := pkgfmt.HostPlatform(runtime.GOOS, runtime.GOARCH)
	if p == "" {
		t.Skipf("no descriptor platform for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return p
}

// requireNonRoot skips a test that runs a script: the agent refuses scripts
// while it runs as uid 0 (TestScriptRefusedWhenRunningAsRoot covers that).
func requireNonRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("scripts never run as uid 0")
	}
}

// scriptedArchive is a binary package whose descriptor runs install.sh
// (script) and names venv/bin/vllm its entry point.
func scriptedArchive(t *testing.T, platform, script string) []byte {
	t.Helper()
	desc, err := json.Marshal(pkgfmt.Descriptor{Platform: platform, InstallScript: "install.sh", Entrypoints: []string{"venv/bin/vllm"}})
	if err != nil {
		t.Fatal(err)
	}
	return tarGzOf(t,
		tarEnt{name: pkgfmt.DescriptorName, mode: 0o644, body: desc},
		tarEnt{name: "install.sh", mode: 0o644, body: []byte(script)},
		tarEnt{name: "requirements.txt", mode: 0o644, body: []byte("vllm==0.33\n")},
	)
}

// scriptedCopy is the copy job of scriptedArchive.
func scriptedCopy(t *testing.T, src *fakeSource, srv *httptest.Server, id, platform, script string) transfer.CopyJob {
	t.Helper()
	archive := scriptedArchive(t, platform, script)
	src.set(id, archive)
	return binaryCopy(t, srv, id, archive)
}

// scriptOpts are installer options that let scripts run on this host.
func scriptOpts(t *testing.T, led PackageLedger) Options {
	t.Helper()
	return Options{Ledger: led, AllowScripts: true, Platform: hostPlatformOrSkip(t)}
}

// unsealOnCleanup gives a sealed tree its write bits back before t.TempDir
// removes it.
func unsealOnCleanup(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() { _ = Unseal(root) })
}

// createsVenv is a script body that creates the entry point, a symlink and a
// log file.
const createsVenv = `mkdir -p venv/bin
printf '#!/bin/sh\necho vllm\n' > venv/bin/vllm
chmod 0755 venv/bin/vllm
ln -s /usr/bin/python3 venv/bin/python
echo log > log.txt
`

// phaseLog records the phases the installer sets per job.
type phaseLog struct {
	mu     sync.Mutex
	phases map[string][]string
}

func (p *phaseLog) hook(id, phase string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phases == nil {
		p.phases = map[string][]string{}
	}
	p.phases[id] = append(p.phases[id], phase)
}

func (p *phaseLog) of(id string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.phases[id]...)
}

func readEnvDump(t *testing.T, p string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, ln := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		k, v, _ := strings.Cut(ln, "=")
		out[k] = v
	}
	// The shell itself exports these; they are not part of what the agent
	// passes.
	for _, k := range []string{"PWD", "OLDPWD", "SHLVL", "_"} {
		delete(out, k)
	}
	return out
}

func TestScriptedInstallHappyPath(t *testing.T) {
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	out := t.TempDir()
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("OP_AGENT_SECRET_LEAK", "must-not-reach-the-script")
	e := newLedgerEnv(t)
	led := e.open(t)
	opts := scriptOpts(t, led)
	opts.BinariesDir, opts.ModelsDir = e.bins, e.models
	in, _ := newLifecycle(t, opts)
	var phases phaseLog
	in.onPhase = phases.hook
	final := filepath.Join(e.bins, "llama.cpp", "b6100")
	unsealOnCleanup(t, final)

	script := "set -e\necho hello from script\nenv > " + filepath.Join(out, "env.txt") + "\n" + createsVenv +
		"while [ ! -e " + filepath.Join(out, "release") + " ]; do sleep 0.02; done\necho done-script\n"
	job := scriptedCopy(t, src, srv, "job-s", opts.Platform, script)
	in.Apply(docOf(job))

	running := waitPhase(t, in, "job-s", transfer.PhaseScripting)
	waitFor(t, "script log while scripting", func() bool {
		r, _ := jobReport(in, "job-s")
		return strings.Contains(r.ScriptLog, "hello from script")
	})
	if running.Result != nil {
		t.Fatalf("a running job carries a result: %+v", running.Result)
	}
	if !led.Pending("job-s") {
		t.Fatal("no pending record while the script runs")
	}
	if err := os.WriteFile(filepath.Join(out, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := waitPhase(t, in, "job-s", transfer.PhaseDone)

	got := phases.of("job-s")
	if n := len(got); n < 2 || got[n-2] != transfer.PhaseInstalling || got[n-1] != transfer.PhaseScripting {
		t.Fatalf("phases = %v, want ... installing, scripting before done", got)
	}
	if !strings.Contains(r.ScriptLog, "hello from script") || !strings.Contains(r.ScriptLog, "done-script") {
		t.Fatalf("terminal script log = %q", r.ScriptLog)
	}
	if r.Result == nil || r.Result.Path != final || r.Result.SnapshotDigest == "" {
		t.Fatalf("result = %+v", r.Result)
	}
	var entries []pkgfmt.Entry
	if err := json.Unmarshal(job.Entries, &entries); err != nil {
		t.Fatal(err)
	}
	var want []transfer.FileSpec
	for _, en := range entries {
		if !en.Dir {
			want = append(want, transfer.FileSpec{RelPath: en.Path, Size: en.Size, SHA256: en.SHA256})
		}
	}
	if !slices.Equal(r.Result.Files, want) {
		t.Fatalf("result files = %+v, want the archive's %+v", r.Result.Files, want)
	}

	// Sealed: no write bit anywhere (links aside).
	for _, p := range []string{final, filepath.Join(final, "venv", "bin"), filepath.Join(final, "venv", "bin", "vllm"), filepath.Join(final, "log.txt")} {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o222 != 0 {
			t.Fatalf("%s not sealed: %v", p, fi.Mode())
		}
	}
	snap, err := TakeSnapshot(final)
	if err != nil {
		t.Fatal(err)
	}
	if SnapshotDigest(snap) != r.Result.SnapshotDigest {
		t.Fatal("reported snapshot digest does not match the sealed tree")
	}
	rec, ok := led.Committed("job-s")
	if !ok || led.Pending("job-s") || rec.SnapshotDigest != r.Result.SnapshotDigest || rec.Phase != "" ||
		rec.Descriptor == nil || rec.Descriptor.InstallScript != "install.sh" || len(rec.Files) != len(want) {
		t.Fatalf("record = %+v (committed %v)", rec, ok)
	}
	if s, ok := led.Snapshot("job-s"); !ok || SnapshotDigest(s) != rec.SnapshotDigest {
		t.Fatal("the ledger holds no matching snapshot")
	}

	env := readEnvDump(t, filepath.Join(out, "env.txt"))
	wantEnv := map[string]string{
		"PATH":                    "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME":                    home,
		"LANG":                    "C.UTF-8",
		"TMPDIR":                  tmp,
		"OP_INSTALL_DIR":          final,
		"OP_PACKAGE_NAME":         "llama.cpp",
		"OP_PACKAGE_VERSION":      "b6100",
		"OP_PLATFORM":             opts.Platform,
		"OP_MIRROR_PIP_INDEX_URL": "",
		"OP_MIRROR_CA_FILE":       "",
	}
	if fmt.Sprint(env) != fmt.Sprint(wantEnv) {
		t.Fatalf("script env = %v\nwant %v", env, wantEnv)
	}
}

func TestScriptedInstallRefusals(t *testing.T) {
	host := hostPlatformOrSkip(t)
	other := pkgfmt.PlatformLinuxX8664
	if host == other {
		other = pkgfmt.PlatformLinuxAarch64
	}
	cases := []struct {
		name     string
		platform string
		tweak    func(*Options)
		code     string
	}{
		{"scripts off", host, func(o *Options) { o.AllowScripts = false }, CodeScriptsNotAllowed},
		{"platform mismatch", other, func(*Options) {}, CodePlatformMismatch},
		{"running as root", host, func(o *Options) { o.IsRoot = func() bool { return true } }, CodeScriptRootRefused},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, srv := newFakeSource(t)
			led := newFakeLedger()
			opts := scriptOpts(t, led)
			c.tweak(&opts)
			in, d := newLifecycle(t, opts)
			in.Apply(docOf(scriptedCopy(t, src, srv, "job-r", c.platform, "echo never\n")))
			r := waitPhase(t, in, "job-r", transfer.PhaseFailed)
			if r.ErrorCode != c.code || r.ErrorMessage != messageFor(c.code) || r.ScriptLog != "" {
				t.Fatalf("report = %+v, want %s", r, c.code)
			}
			if led.begun() != 0 {
				t.Fatal("a refused scripted package reached Begin")
			}
			if exists(filepath.Join(d.bin, "llama.cpp")) {
				t.Fatal("a refused package reached the final path")
			}
			waitFor(t, "staging removed", func() bool { return !exists(filepath.Join(d.bin, ".staging", "job-r")) })
		})
	}
}

// TestScriptRefusedWhenRunningAsRoot: with the default IsRoot, an agent
// running as uid 0 never runs a script (only meaningful as root).
func TestScriptRefusedWhenRunningAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs uid 0")
	}
	src, srv := newFakeSource(t)
	led := newFakeLedger()
	in, d := newLifecycle(t, scriptOpts(t, led))
	in.Apply(docOf(scriptedCopy(t, src, srv, "job-root", hostPlatformOrSkip(t), "touch /should-not-exist\n")))
	r := waitPhase(t, in, "job-root", transfer.PhaseFailed)
	if r.ErrorCode != CodeScriptRootRefused || led.begun() != 0 || exists(filepath.Join(d.bin, "llama.cpp")) {
		t.Fatalf("report = %+v (begun %d)", r, led.begun())
	}
}

func TestScriptFailures(t *testing.T) {
	requireNonRoot(t)
	cases := []struct {
		name    string
		script  string
		timeout time.Duration
		limit   int
		code    string
		logged  string
	}{
		{"non-zero exit", "echo boom-exit\nexit 3\n", 0, 0, CodeScriptFailed, "boom-exit"},
		{"timeout", "echo slow-start\nsleep 30\n", 100 * time.Millisecond, 0, CodeScriptTimeout, "slow-start"},
		{"entry point missing", "echo forgot-the-venv\nmkdir venv\n", 0, 0, CodeEntrypointMissing, "forgot-the-venv"},
		{"snapshot too large", createsVenv + "echo many-files\nfor i in 1 2 3 4 5 6 7 8 9 10; do echo $i > f$i; done\n", 0, 8, CodeSnapshotTooLarge, "many-files"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.limit > 0 {
				prev := maxSnapshotEntries
				maxSnapshotEntries = c.limit
				t.Cleanup(func() { maxSnapshotEntries = prev })
			}
			src, srv := newFakeSource(t)
			led := newFakeLedger()
			opts := scriptOpts(t, led)
			opts.ScriptTimeout = c.timeout
			in, d := newLifecycle(t, opts)
			final := filepath.Join(d.bin, "llama.cpp", "b6100")
			unsealOnCleanup(t, final)
			in.Apply(docOf(scriptedCopy(t, src, srv, "job-f", opts.Platform, c.script)))
			r := waitPhase(t, in, "job-f", transfer.PhaseFailed)
			if r.ErrorCode != c.code || r.ErrorMessage != messageFor(c.code) {
				t.Fatalf("report = %+v, want %s", r, c.code)
			}
			if !strings.Contains(r.ScriptLog, c.logged) {
				t.Fatalf("script log = %q, want it to hold %q", r.ScriptLog, c.logged)
			}
			if exists(final) {
				t.Fatal("the failed install left its tree at the final path")
			}
			if led.begun() != 1 || led.Pending("job-f") || len(led.Records()) != 0 {
				t.Fatalf("ledger: begun %d, pending %v, records %d", led.begun(), led.Pending("job-f"), len(led.Records()))
			}
		})
	}
}

// processGone reports whether pid no longer runs (a zombie counts as gone:
// in a container without an init nobody may reap an orphan).
func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	_, rest, ok := strings.Cut(string(stat), ") ")
	return ok && strings.HasPrefix(rest, "Z")
}

func readPid(t *testing.T, p string) int {
	t.Helper()
	var pid int
	waitFor(t, p, func() bool {
		raw, err := os.ReadFile(p)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && pid > 0
	})
	return pid
}

func TestScriptCancel(t *testing.T) {
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	out := t.TempDir()
	led := newFakeLedger()
	opts := scriptOpts(t, led)
	in, d := newLifecycle(t, opts)
	final := filepath.Join(d.bin, "llama.cpp", "b6100")
	unsealOnCleanup(t, final)
	script := "echo $$ > " + filepath.Join(out, "sh.pid") + "\nsleep 30 &\necho $! > " + filepath.Join(out, "sleep.pid") + "\nwait\n"
	in.Apply(docOf(scriptedCopy(t, src, srv, "job-c", opts.Platform, script)))
	waitPhase(t, in, "job-c", transfer.PhaseScripting)
	shPid, sleepPid := readPid(t, filepath.Join(out, "sh.pid")), readPid(t, filepath.Join(out, "sleep.pid"))

	start := time.Now()
	in.Apply(docOf())
	waitFor(t, "script and child killed", func() bool { return processGone(shPid) && processGone(sleepPid) })
	waitFor(t, "tree removed", func() bool { return !exists(final) })
	waitFor(t, "staging removed", func() bool { return !exists(filepath.Join(d.bin, ".staging", "job-c")) })
	if time.Since(start) > 4*time.Second {
		t.Fatalf("cancel took %v; SIGTERM should end the script at once", time.Since(start))
	}
	if _, ok := jobReport(in, "job-c"); ok {
		t.Fatal("a cancelled job is still reported")
	}
	in.Close() // waits for the worker
	if led.Pending("job-c") || len(led.Records()) != 0 {
		t.Fatal("the cancelled install left a record")
	}
}

// TestScriptInterruptedReport: a crash mid-script leaves a pending scripting
// record and the tree; the next OpenLedger removes the tree and reports
// interrupted, and the job, still in the document, fails
// install.script_interrupted instead of running again or reporting
// install.target_exists.
func TestScriptInterruptedReport(t *testing.T) {
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	out := t.TempDir()
	e := newLedgerEnv(t)
	led := e.open(t)
	opts := scriptOpts(t, led)
	opts.BinariesDir, opts.ModelsDir = e.bins, e.models
	in, _ := newLifecycle(t, opts)
	final := filepath.Join(e.bins, "llama.cpp", "b6100")
	unsealOnCleanup(t, final)
	script := "echo started > " + filepath.Join(out, "started") + "\nsleep 30\n"
	job := scriptedCopy(t, src, srv, "job-i", opts.Platform, script)
	in.Apply(docOf(job))
	waitPhase(t, in, "job-i", transfer.PhaseScripting)
	waitFor(t, "script started", func() bool { return exists(filepath.Join(out, "started")) })
	atCrash, err := os.ReadFile(e.ledgerPath())
	if err != nil {
		t.Fatal(err)
	}
	in.Close() // a clean stop removes the tree and the record

	// The crash: the ledger still holds the pending record and the tree is
	// at the final path.
	if err := os.WriteFile(e.ledgerPath(), atCrash, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(final, "venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	led2 := e.open(t)
	if led2.ReconciledAtOpen()["job-i"] != ReconcileInterrupted || exists(final) {
		t.Fatalf("reconcile = %v, tree left %v", led2.ReconciledAtOpen(), exists(final))
	}
	opts.Ledger = led2
	in2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in2.Close)
	in2.Apply(docOf(job))
	r := waitPhase(t, in2, "job-i", transfer.PhaseFailed)
	if r.ErrorCode != CodeScriptInterrupted || r.ErrorMessage != messageFor(CodeScriptInterrupted) {
		t.Fatalf("report = %+v", r)
	}
	if exists(final) || led2.Pending("job-i") {
		t.Fatal("the interrupted job ran again")
	}
}

// TestRunningJobIgnoresSourcePastPull: once a job is past its pull, a later
// document's source (here an invalid port) is ignored; the job neither fails
// nor restarts.
func TestRunningJobIgnoresSourcePastPull(t *testing.T) {
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	out := t.TempDir()
	led := newFakeLedger()
	opts := scriptOpts(t, led)
	in, d := newLifecycle(t, opts)
	unsealOnCleanup(t, filepath.Join(d.bin, "llama.cpp", "b6100"))
	script := createsVenv + "while [ ! -e " + filepath.Join(out, "release") + " ]; do sleep 0.02; done\n"
	job := scriptedCopy(t, src, srv, "job-p", opts.Platform, script)
	in.Apply(docOf(job))
	waitPhase(t, in, "job-p", transfer.PhaseScripting)

	moved := job
	moved.Source.Port = 0
	in.Apply(docOf(moved))
	in.mu.Lock()
	port := in.jobs["job-p"].job.source().Port
	in.mu.Unlock()
	if port != job.Source.Port {
		t.Fatalf("source port = %d, want the admitted %d", port, job.Source.Port)
	}
	if r, _ := jobReport(in, "job-p"); r.Phase != transfer.PhaseScripting {
		t.Fatalf("report = %+v, want still scripting", r)
	}
	if err := os.WriteFile(filepath.Join(out, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := waitPhase(t, in, "job-p", transfer.PhaseDone); r.Result == nil || r.Result.SnapshotDigest == "" {
		t.Fatalf("report = %+v", r)
	}
	if led.begun() != 1 {
		t.Fatalf("begun %d times, want once", led.begun())
	}
}

func TestTailBuffer(t *testing.T) {
	var tb tailBuffer
	in := make([]byte, 40<<10)
	for i := range in {
		in[i] = 'a' + byte(i%26)
	}
	for off := 0; off < len(in); off += 1000 {
		if _, err := tb.Write(in[off:min(off+1000, len(in))]); err != nil {
			t.Fatal(err)
		}
	}
	if got := tb.String(); got != string(in[len(in)-16<<10:]) {
		t.Fatalf("tail = %d bytes, want the last 16 KiB", len(got))
	}

	var bad tailBuffer
	_, _ = bad.Write([]byte("ok \xff\xfe end"))
	if got := bad.String(); got != "ok � end" {
		t.Fatalf("sanitized = %q", got)
	}

	// Invalid bytes everywhere: the sanitized tail is still valid UTF-8 and
	// at most 16 KiB.
	var worst tailBuffer
	_, _ = worst.Write(bytes.Repeat([]byte("\xffa"), 20<<10))
	if got := worst.String(); !utf8.ValidString(got) || len(got) > 16<<10 || !strings.HasSuffix(got, "�a") {
		t.Fatalf("worst case = %d bytes, valid %v", len(got), utf8.ValidString(got))
	}

	// A multi-byte rune cut by the 16 KiB window is dropped, not replaced.
	var cut tailBuffer
	_, _ = cut.Write([]byte("ü"))
	_, _ = cut.Write(bytes.Repeat([]byte("x"), 16<<10-1))
	if got := cut.String(); got != strings.Repeat("x", 16<<10-1) {
		t.Fatalf("cut rune: %q...", got[:min(8, len(got))])
	}
}

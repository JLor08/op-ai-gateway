// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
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

// testHelperMain is installhelper.Main, set by helpermain_external_test.go
// (installhelper imports this package, so this file cannot import it).
var testHelperMain func(args []string, stdin io.Reader, stdout, stderr io.Writer) int

// SetTestHelperMain hands the real install helper to the WSL tests.
func SetTestHelperMain(m func(args []string, stdin io.Reader, stdout, stderr io.Writer) int) {
	testHelperMain = m
}

// helperStub is a wsl.exe stand-in: the --list calls answer from running
// and installed, every install-helper call runs the real helper in-process.
// A nil stdin is held open until ctx ends, like the production runner, so
// run-script sees EOF exactly when the job is cancelled.
type helperStub struct {
	mu        sync.Mutex
	running   bool
	cmds      []string
	headers   map[string][]string // cmd -> the framed headers it got (verify, remove)
	stdinShut map[string]bool     // cmd -> its held-open stdin was closed by a cancel
	override  map[string]func() ([]byte, error)
	// wrap runs around the real helper for cmd: it gets the call's context
	// and arguments and decides whether (and how) the real call runs.
	wrap map[string]func(ctx context.Context, args []string, real func() ([]byte, error)) ([]byte, error)
}

func newHelperStub() *helperStub {
	return &helperStub{
		running: true, headers: map[string][]string{}, stdinShut: map[string]bool{},
		override: map[string]func() ([]byte, error){},
		wrap:     map[string]func(context.Context, []string, func() ([]byte, error)) ([]byte, error){},
	}
}

// wrapCmd sets the wrap of cmd (nil clears it and any answer override).
func (s *helperStub) wrapCmd(cmd string, fn func(ctx context.Context, args []string, real func() ([]byte, error)) ([]byte, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.override, cmd)
	if fn == nil {
		delete(s.wrap, cmd)
		return
	}
	s.wrap[cmd] = fn
}

func (s *helperStub) setRunning(r bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = r
}

func (s *helperStub) answer(cmd, raw string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.override[cmd] = func() ([]byte, error) {
		if strings.Contains(raw, `"ok":false`) {
			return []byte(raw), errors.New("exit status 1")
		}
		return []byte(raw), nil
	}
}

func (s *helperStub) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func (s *helperStub) headersOf(cmd string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.headers[cmd]...)
}

func (s *helperStub) sawStdinShut(cmd string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdinShut[cmd]
}

func (s *helperStub) run(ctx context.Context, _ string, args, _ []string, stdin io.Reader, _ int64) ([]byte, error) {
	if len(args) > 0 && args[0] == "--list" {
		s.mu.Lock()
		running := s.running
		s.mu.Unlock()
		if slices.Contains(args, "--running") && !running {
			return nil, nil
		}
		return []byte(testDistro + "\n"), nil
	}
	i := slices.Index(args, "install-helper")
	if i < 0 || i+1 >= len(args) {
		return nil, errors.New("not a helper call")
	}
	cmd := args[i+1]
	s.mu.Lock()
	s.cmds = append(s.cmds, cmd)
	ov, wrap := s.override[cmd], s.wrap[cmd]
	s.mu.Unlock()
	if ov != nil {
		return ov()
	}
	if wrap != nil {
		return wrap(ctx, args[i+1:], func() ([]byte, error) { return s.exec(ctx, cmd, args[i+1:], stdin) })
	}
	return s.exec(ctx, cmd, args[i+1:], stdin)
}

// exec runs the real helper for one call (args from the command on).
func (s *helperStub) exec(ctx context.Context, cmd string, args []string, stdin io.Reader) ([]byte, error) {
	in := stdin
	if in == nil {
		pr, pw := io.Pipe()
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				s.mu.Lock()
				s.stdinShut[cmd] = true
				s.mu.Unlock()
			case <-done:
			}
			_ = pw.Close()
		}()
		in = pr
	} else if cmd == "verify" || cmd == "remove" {
		var n uint32
		if err := binary.Read(stdin, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		h := make([]byte, n)
		if _, err := io.ReadFull(stdin, h); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.headers[cmd] = append(s.headers[cmd], string(h))
		s.mu.Unlock()
		in = io.MultiReader(bytes.NewReader(binary.BigEndian.AppendUint32(nil, n)), bytes.NewReader(h), stdin)
	}
	var out bytes.Buffer
	code := testHelperMain(args, in, &out, io.Discard)
	if err := ctx.Err(); err != nil {
		return out.Bytes(), err
	}
	if code != 0 {
		return out.Bytes(), fmt.Errorf("exit status %d", code)
	}
	return out.Bytes(), nil
}

// wslEnv is an installer with one WSL target whose root is a temp dir,
// served by the real helper.
type wslEnv struct {
	e      ledgerEnv
	root   string
	stub   *helperStub
	target *WSLTarget
	led    *Ledger
	in     *Installer
	phases *phaseLog
	src    *fakeSource
	srv    *httptest.Server
}

func newWSLTarget(t *testing.T, stub *helperStub, root string) *WSLTarget {
	t.Helper()
	return &WSLTarget{Distro: testDistro, Root: root, Helper: "/opt/op/op-ai-server-agent", Exe: "wsl.exe", User: "ai", Run: stub.run}
}

func wslRootDir(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "wslroot")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	unsealOnCleanup(t, root)
	return root
}

func (e ledgerEnv) openWSL(t *testing.T, root string) *Ledger {
	t.Helper()
	return OpenLedger(e.ledgerPath(), LedgerDirs{Binaries: e.bins, Models: e.models, WSLRoots: map[string]string{testDistro: root}}, t.Logf)
}

// newWSLEnv builds the env; check (non-nil) runs the target's Status
// checks before the installer starts, otherwise one check of the running
// distro (ok) is made.
func newWSLEnv(t *testing.T, check func(*WSLTarget, *helperStub)) wslEnv {
	t.Helper()
	return newWSLEnvWith(t, check, nil)
}

// newWSLEnvWith is newWSLEnv whose installer's ledger is wrapped by
// ledger (nil: the ledger itself).
func newWSLEnvWith(t *testing.T, check func(*WSLTarget, *helperStub), ledger func(*Ledger) PackageLedger) wslEnv {
	t.Helper()
	requireNonRoot(t)
	if testHelperMain == nil {
		t.Skip("the install helper is not linked into this test binary")
	}
	w := wslEnv{e: newLedgerEnv(t), root: wslRootDir(t), stub: newHelperStub(), phases: &phaseLog{}}
	w.src, w.srv = newFakeSource(t)
	w.target = newWSLTarget(t, w.stub, w.root)
	if check != nil {
		check(w.target, w.stub)
	} else if st := w.target.Status(context.Background()); st != HelperOK {
		t.Fatalf("target status = %s, want ok", st)
	}
	w.led = w.e.openWSL(t, w.root)
	var led PackageLedger = w.led
	if ledger != nil {
		led = ledger(w.led)
	}
	opts := Options{
		BinariesDir: w.e.bins, ModelsDir: w.e.models, Ledger: led,
		WSLTargets: map[string]*WSLTarget{testDistro: w.target}, WSLAllowScripts: true,
	}
	w.in, _ = newLifecycle(t, opts)
	w.in.onPhase = w.phases.hook
	return w
}

func toWSL(c transfer.CopyJob) transfer.CopyJob {
	c.Target = "wsl:" + testDistro
	return c
}

// helperPlatform is the platform the in-process helper reports (this host's).
func helperPlatform(t *testing.T) string {
	t.Helper()
	return hostPlatformOrSkip(t)
}

func TestWSLBinaryCopyPlain(t *testing.T) {
	w := newWSLEnv(t, nil)
	archive := tarGz(t)
	w.src.set("job-w", archive)
	w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-w", archive))))
	r := waitPhase(t, w.in, "job-w", transfer.PhaseDone)

	final := filepath.Join(w.root, "binaries", "llama.cpp", "b6100")
	if r.Result == nil || r.Result.Path != final || len(r.Result.Files) != 2 || r.Result.SnapshotDigest != "" {
		t.Fatalf("result = %+v", r.Result)
	}
	if b, err := os.ReadFile(filepath.Join(final, "lib", "libggml.so")); err != nil || len(b) != 3000 {
		t.Fatalf("installed library: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(final, "llama-server")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("installed binary: %v", err)
	}
	if exists(filepath.Join(w.e.bins, "llama.cpp")) {
		t.Fatal("the package landed natively")
	}
	rec, ok := w.led.Committed("job-w")
	if !ok || rec.Target != "wsl:"+testDistro || rec.Path != final || len(rec.Files) != 2 || w.led.Pending("job-w") {
		t.Fatalf("record = %+v (committed %v)", rec, ok)
	}
	for _, f := range rec.Files {
		if f.RelPath == "llama-server" && !f.Executable {
			t.Fatal("the record lost the executable flag")
		}
	}
	waitFor(t, "native staging removed", func() bool { return !exists(filepath.Join(w.e.bins, ".staging", "job-w")) })
	if exists(filepath.Join(w.root, ".staging", "job-w")) {
		t.Fatal("the distro's staging stayed")
	}
	cmds := w.stub.commands()
	// The target's check (version, statfs), then the job: the reconcile's
	// staging sweep, statfs, extract, the probe before Begin, rename and the
	// staging removal.
	want := []string{"version", "statfs", "staging-list", "statfs", "extract", "probe", "rename", "remove"}
	if !slices.Equal(cmds, want) {
		t.Fatalf("helper commands = %v, want %v", cmds, want)
	}
}

func TestWSLBinaryCopyScripted(t *testing.T) {
	w := newWSLEnv(t, nil)
	platform := helperPlatform(t)
	out := t.TempDir()
	script := "set -e\necho hello from wsl script\n" + createsVenv +
		"while [ ! -e " + filepath.Join(out, "release") + " ]; do sleep 0.02; done\n"
	job := toWSL(scriptedCopy(t, w.src, w.srv, "job-s", platform, script))
	w.in.Apply(docOf(job))
	running := waitPhase(t, w.in, "job-s", transfer.PhaseScripting)
	if running.ScriptLog != "" {
		t.Fatalf("a log before the helper answered: %q", running.ScriptLog)
	}
	if !w.led.Pending("job-s") {
		t.Fatal("no pending record while scripting")
	}
	if err := os.WriteFile(filepath.Join(out, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := waitPhase(t, w.in, "job-s", transfer.PhaseDone)

	final := filepath.Join(w.root, "binaries", "llama.cpp", "b6100")
	entries, err := TakeSnapshot(final)
	if err != nil {
		t.Fatal(err)
	}
	digest := SnapshotDigest(entries)
	if r.Result == nil || r.Result.Path != final || r.Result.SnapshotDigest != digest {
		t.Fatalf("result = %+v, want digest %s", r.Result, digest)
	}
	if !strings.Contains(r.ScriptLog, "hello from wsl script") {
		t.Fatalf("script log = %q", r.ScriptLog)
	}
	rec, ok := w.led.Committed("job-s")
	if !ok || rec.SnapshotDigest != digest || rec.Target != "wsl:"+testDistro || rec.Descriptor == nil {
		t.Fatalf("record = %+v", rec)
	}
	if snap, ok := w.led.Snapshot("job-s"); !ok || SnapshotDigest(snap) != digest {
		t.Fatal("the ledger holds another snapshot")
	}
	if fi, err := os.Stat(filepath.Join(final, "venv", "bin", "vllm")); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("the tree is not sealed: %v", err)
	}
	phases := w.phases.of("job-s")
	iInst, iScript := slices.Index(phases, transfer.PhaseInstalling), slices.Index(phases, transfer.PhaseScripting)
	if iInst < 0 || iScript < iInst || phases[len(phases)-1] != transfer.PhaseScripting {
		t.Fatalf("phases = %v, want installing then scripting", phases)
	}
	for _, c := range []string{"rename", "run-script", "seal-snapshot"} {
		if !slices.Contains(w.stub.commands(), c) {
			t.Fatalf("helper commands %v lack %s", w.stub.commands(), c)
		}
	}
}

func TestWSLScriptRefusals(t *testing.T) {
	w := newWSLEnv(t, nil)
	platform := helperPlatform(t)
	other := pkgfmt.PlatformLinuxX8664
	if platform == other {
		other = pkgfmt.PlatformLinuxAarch64
	}
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-p", other, "echo hi\n"))))
	if r := waitPhase(t, w.in, "job-p", transfer.PhaseFailed); r.ErrorCode != CodePlatformMismatch {
		t.Fatalf("report = %+v", r)
	}
	w.in.opts.WSLAllowScripts = false
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-n", platform, "echo hi\n"))))
	if r := waitPhase(t, w.in, "job-n", transfer.PhaseFailed); r.ErrorCode != CodeScriptsNotAllowed {
		t.Fatalf("report = %+v", r)
	}
	if slices.Contains(w.stub.commands(), "extract") || exists(filepath.Join(w.root, "binaries")) {
		t.Fatalf("a refused script reached the distro: %v", w.stub.commands())
	}
	w.in.opts.WSLAllowScripts = true
	w.target.User = "root"
	if err := w.in.checkWSLScriptAllowed(w.target, pkgfmt.Descriptor{Platform: platform, InstallScript: "i.sh"}, platform); codeOfErr(err) != CodeScriptRootRefused {
		t.Fatalf("root WSL user: %v", err)
	}
}

func codeOfErr(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestWSLModelCopy(t *testing.T) {
	w := newWSLEnv(t, nil)
	a, b := []byte(strings.Repeat("a", 5000)), []byte(`{"k":1}`)
	w.src.set("job-m", a, b)
	w.in.Apply(docOf(toWSL(modelCopy(t, w.srv, "job-m", "qwen", tfile{"weights/model.gguf", a}, tfile{"config.json", b}))))
	r := waitPhase(t, w.in, "job-m", transfer.PhaseDone)
	final := filepath.Join(w.root, "models", "chat", "qwen")
	if r.Result == nil || r.Result.Path != final {
		t.Fatalf("result = %+v", r.Result)
	}
	if got, err := os.ReadFile(filepath.Join(final, "weights", "model.gguf")); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("model file: %v", err)
	}
	var puts int
	var seq []string
	for _, c := range w.stub.commands() {
		if c == "model-put" {
			puts++
		}
		if c == "model-put" || c == "assemble" || c == "rename" {
			seq = append(seq, c)
		}
	}
	if puts != 2 || !slices.Equal(seq, []string{"model-put", "model-put", "assemble", "rename"}) {
		t.Fatalf("helper commands = %v", w.stub.commands())
	}
	if rec, ok := w.led.Committed("job-m"); !ok || rec.Path != final || rec.Kind != pkgfmt.KindModel {
		t.Fatalf("record = %+v", rec)
	}
}

func TestWSLSpaceCheck(t *testing.T) {
	t.Run("no space", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		w.stub.answer("statfs", `{"ok":true,"total":100000,"free":10}`)
		archive := tarGz(t)
		w.src.set("job-1", archive)
		w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-1", archive))))
		if r := waitPhase(t, w.in, "job-1", transfer.PhaseFailed); r.ErrorCode != CodeNoSpace || r.ErrorMessage != MessageFor(CodeNoSpace) {
			t.Fatalf("report = %+v", r)
		}
		if len(w.src.seenRanges()) != 0 || slices.Contains(w.stub.commands(), "extract") {
			t.Fatal("a job without space pulled or wrote")
		}
	})
	t.Run("statfs fails", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		w.stub.answer("statfs", `{"ok":false,"code":"install.space_unknown","message":"x"}`)
		archive := tarGz(t)
		w.src.set("job-2", archive)
		w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-2", archive))))
		if r := waitPhase(t, w.in, "job-2", transfer.PhaseFailed); r.ErrorCode != CodeSpaceUnknown {
			t.Fatalf("report = %+v", r)
		}
	})
	t.Run("padded need", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		archive := tarGz(t)
		job := toWSL(binaryCopy(t, w.srv, "job-3", archive))
		need := int64(len(archive)) + job.UnpackedBytes
		// Exactly the padded need fits; one byte less does not.
		w.stub.answer("statfs", fmt.Sprintf(`{"ok":true,"total":%d,"free":%d}`, 1<<40, padded(need)-1))
		w.src.set("job-3", archive)
		w.in.Apply(docOf(job))
		if r := waitPhase(t, w.in, "job-3", transfer.PhaseFailed); r.ErrorCode != CodeNoSpace {
			t.Fatalf("report = %+v", r)
		}
		w.stub.answer("statfs", fmt.Sprintf(`{"ok":true,"total":%d,"free":%d}`, 1<<40, padded(need)))
		w.src.set("job-4", archive)
		job.JobID = "job-4"
		w.in.Apply(docOf(job))
		waitPhase(t, w.in, "job-4", transfer.PhaseDone)
	})
}

func TestWSLTargetUnknown(t *testing.T) {
	w := newWSLEnv(t, nil)
	archive := tarGz(t)
	job := binaryCopy(t, w.srv, "job-u", archive)
	job.Target = "wsl:Debian"
	bogus := binaryCopy(t, w.srv, "job-b", archive)
	bogus.Target = "ssh:host"
	before := len(w.stub.commands())
	w.in.Apply(docOf(job, bogus))
	if r := waitPhase(t, w.in, "job-u", transfer.PhaseFailed); r.ErrorCode != CodeWSLTargetUnknown || r.ErrorMessage != MessageFor(CodeWSLTargetUnknown) {
		t.Fatalf("report = %+v", r)
	}
	if r := waitPhase(t, w.in, "job-b", transfer.PhaseFailed); r.ErrorCode != CodeInvalidJob {
		t.Fatalf("report = %+v", r)
	}
	if len(w.stub.commands()) != before {
		t.Fatal("an unknown target was called")
	}
	// A WSL target needs the native install dir of the kind for staging.
	in, err := New(Options{BinariesDir: w.e.bins, Ledger: w.led, WSLTargets: map[string]*WSLTarget{testDistro: w.target}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	in.Apply(docOf(toWSL(modelCopy(t, w.srv, "job-k", "qwen", tfile{"a.bin", []byte("a")}))))
	if r := waitPhase(t, in, "job-k", transfer.PhaseFailed); r.ErrorCode != CodeKindNotConfigured {
		t.Fatalf("report = %+v", r)
	}
}

func TestWSLHelperUnavailable(t *testing.T) {
	t.Run("never checked", func(t *testing.T) {
		w := newWSLEnv(t, func(*WSLTarget, *helperStub) {})
		archive := tarGz(t)
		w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-1", archive))))
		if r := waitPhase(t, w.in, "job-1", transfer.PhaseFailed); r.ErrorCode != CodeWSLHelperUnavailable {
			t.Fatalf("report = %+v", r)
		}
		if len(w.stub.commands()) != 0 {
			t.Fatalf("admission called the helper: %v", w.stub.commands())
		}
	})
	t.Run("stopped, never ok", func(t *testing.T) {
		w := newWSLEnv(t, func(tg *WSLTarget, s *helperStub) {
			s.setRunning(false)
			if st := tg.Status(context.Background()); st != HelperStopped {
				t.Fatalf("status = %s", st)
			}
		})
		w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-2", tarGz(t)))))
		if r := waitPhase(t, w.in, "job-2", transfer.PhaseFailed); r.ErrorCode != CodeWSLHelperUnavailable {
			t.Fatalf("report = %+v", r)
		}
	})
	t.Run("stopped, booted helper speaks another protocol", func(t *testing.T) {
		w := newWSLEnv(t, stoppedAfterOK)
		w.stub.answer("version", `{"ok":true,"protocol":2,"platform":"linux-x86_64"}`)
		archive := tarGz(t)
		w.src.set("job-3", archive)
		w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-3", archive))))
		if r := waitPhase(t, w.in, "job-3", transfer.PhaseFailed); r.ErrorCode != CodeWSLHelperUnavailable {
			t.Fatalf("report = %+v", r)
		}
		if cmds := w.stub.commands(); len(cmds) < 3 || cmds[2] != "version" || len(cmds) != 3 {
			t.Fatalf("helper commands = %v, want the job's version only", cmds)
		}
	})
	t.Run("stopped, booted", func(t *testing.T) {
		w := newWSLEnv(t, stoppedAfterOK)
		archive := tarGz(t)
		w.src.set("job-4", archive)
		w.in.Apply(docOf(toWSL(binaryCopy(t, w.srv, "job-4", archive))))
		waitPhase(t, w.in, "job-4", transfer.PhaseDone)
		if cmds := w.stub.commands(); cmds[2] != "version" || cmds[3] != "staging-list" {
			t.Fatalf("helper commands = %v, want version first", cmds)
		}
	})
}

// stoppedAfterOK checks the target while its distro runs (ok), then while
// it is stopped: helper stopped, last_status ok (offered; the job boots it).
func stoppedAfterOK(tg *WSLTarget, s *helperStub) {
	tg.Status(context.Background())
	s.setRunning(false)
	tg.Status(context.Background())
}

func TestWSLCancelMidScript(t *testing.T) {
	w := newWSLEnv(t, nil)
	platform := helperPlatform(t)
	out := t.TempDir()
	script := "echo started > " + filepath.Join(out, "started") + "\nmkdir -p venv\nsleep 60\n"
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-c", platform, script))))
	waitPhase(t, w.in, "job-c", transfer.PhaseScripting)
	waitFor(t, "script started", func() bool { return exists(filepath.Join(out, "started")) })
	start := time.Now()
	w.in.Apply(docOf())
	waitFor(t, "job gone", func() bool { _, ok := jobReport(w.in, "job-c"); return !ok })
	final := filepath.Join(w.root, "binaries", "llama.cpp", "b6100")
	waitFor(t, "tree removed and record dropped", func() bool { return !exists(final) && !w.led.Pending("job-c") })
	if time.Since(start) > 20*time.Second {
		t.Fatal("the cancel waited for the script")
	}
	if !w.stub.sawStdinShut("run-script") {
		t.Fatal("run-script's stdin was not closed on cancel")
	}
	hdrs := w.stub.headersOf("remove")
	if len(hdrs) == 0 || hdrs[0] != `{"mode":"tree"}` {
		t.Fatalf("remove headers = %v, want the tree mode", hdrs)
	}
	if _, ok := w.led.Committed("job-c"); ok {
		t.Fatal("a cancelled install committed")
	}
}

func TestWSLPendingReconciledOnFirstCall(t *testing.T) {
	requireNonRoot(t)
	if testHelperMain == nil {
		t.Skip("the install helper is not linked into this test binary")
	}
	e := newLedgerEnv(t)
	root := wslRootDir(t)
	platform := helperPlatform(t)
	final := filepath.Join(root, "binaries", "llama.cpp", "b6100")
	desc := &pkgfmt.Descriptor{Platform: platform, InstallScript: "install.sh", Entrypoints: []string{"venv/bin/vllm"}}
	file := []byte("left by the script")
	recFiles := []RecordFile{{RelPath: "install.sh", Size: int64(len(file)), SHA256: shaOf(file)}}

	// The crash: a pending scripting record (job-i) with its tree at the
	// final path, and a plain pending record (job-q) whose verified tree is
	// complete.
	led := e.openWSL(t, root)
	if err := led.Begin(Record{
		JobID: "job-i", PackageID: "pkg-job-i", Kind: pkgfmt.KindBinary, Name: "llama.cpp", Version: "b6100",
		Digest: shaOf([]byte("d")), Path: final, Files: recFiles, InstalledAt: time.Now(),
		Target: "wsl:" + testDistro, Descriptor: desc, Phase: PhaseScripting,
	}); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "binaries", "tool", "1.0")
	if err := led.Begin(Record{
		JobID: "job-q", PackageID: "pkg-job-q", Kind: pkgfmt.KindBinary, Name: "tool", Version: "1.0",
		Digest: shaOf([]byte("d")), Path: plain, Files: recFiles, InstalledAt: time.Now(), Target: "wsl:" + testDistro,
	}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(final, "venv", "lib"), plain} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{final, plain} {
		if err := os.WriteFile(filepath.Join(d, "install.sh"), file, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Seal(final); err != nil {
		t.Fatal(err)
	}

	led2 := e.openWSL(t, root)
	if !led2.Pending("job-i") || !led2.Pending("job-q") || !exists(final) {
		t.Fatal("OpenLedger settled a WSL pending record")
	}
	if _, ok := led2.ReconciledAtOpen()["job-i"]; ok {
		t.Fatal("OpenLedger reported a WSL outcome")
	}

	stub := newHelperStub()
	target := newWSLTarget(t, stub, root)
	stoppedAfterOK(target, stub)
	src, srv := newFakeSource(t)
	in, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models, Ledger: led2, WSLTargets: map[string]*WSLTarget{testDistro: target}, WSLAllowScripts: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	before := len(stub.commands())
	job := toWSL(scriptedCopy(t, src, srv, "job-i", platform, "echo again\n"))
	in.Apply(docOf(job))
	r := waitPhase(t, in, "job-i", transfer.PhaseFailed)
	if r.ErrorCode != CodeScriptInterrupted || r.ErrorMessage != MessageFor(CodeScriptInterrupted) {
		t.Fatalf("report = %+v", r)
	}
	if exists(final) || led2.Pending("job-i") {
		t.Fatal("the interrupted tree or its record stayed")
	}
	if len(src.seenRanges()) != 0 {
		t.Fatal("the interrupted job pulled again")
	}
	cmds := stub.commands()[before:]
	if len(cmds) < 2 || cmds[0] != "version" {
		t.Fatalf("helper commands = %v, want version first", cmds)
	}
	if hdrs := stub.headersOf("remove"); len(hdrs) == 0 || hdrs[0] != `{"mode":"tree"}` {
		t.Fatalf("remove headers = %v", hdrs)
	}
	// The plain record's tree verified: committed, and its job reports done
	// without a pull.
	rec, ok := led2.Committed("job-q")
	if !ok || led2.Pending("job-q") || led2.ReconciledAtOpen()["job-q"] != ReconcileCommitted || rec.Path != plain {
		t.Fatalf("plain pending record: committed %v, outcome %v", ok, led2.ReconciledAtOpen()["job-q"])
	}
	h, p := hostPort(t, srv.URL)
	q := transfer.CopyJob{
		JobID: "job-q", Target: "wsl:" + testDistro, Secret: testSecret, Source: transfer.SourceEndpoint{Host: h, Port: p},
		Package: transfer.PackageSpec{
			ID: "pkg-job-q", Kind: pkgfmt.KindBinary, Name: "tool", Version: "1.0", ArchiveFormat: pkgfmt.FormatTarGz,
			Files: []transfer.FileSpec{{RelPath: "tool.tar.gz", Size: 1, SHA256: shaOf([]byte("x"))}},
		},
		Entries: json.RawMessage(`[{"path":"install.sh","size":18}]`),
	}
	in.Apply(docOf(job, q))
	if r := waitPhase(t, in, "job-q", transfer.PhaseDone); r.Result == nil || r.Result.Path != plain {
		t.Fatalf("report = %+v", r)
	}
}

// TestWSLReconcileSkipsLiveJobs: a reconcile never settles the pending
// record of a job this installer is running (here mid-script).
func TestWSLReconcileSkipsLiveJobs(t *testing.T) {
	w := newWSLEnv(t, nil)
	platform := helperPlatform(t)
	out := t.TempDir()
	script := "while [ ! -e " + filepath.Join(out, "release") + " ]; do sleep 0.02; done\n" + createsVenv
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-l", platform, script))))
	waitPhase(t, w.in, "job-l", transfer.PhaseScripting)
	if err := w.in.ReconcileWSLPending(context.Background(), testDistro); err != nil {
		t.Fatal(err)
	}
	if !w.led.Pending("job-l") || len(w.stub.headersOf("remove")) != 0 {
		t.Fatal("the reconcile settled a running job's record")
	}
	if err := os.WriteFile(filepath.Join(out, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, w.in, "job-l", transfer.PhaseDone)
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestWSLConcurrentJobs: two jobs into one distro run side by side (their
// reconciles and renames serialise on the target's lock, their space
// reservations add up), and both install.
func TestWSLConcurrentJobs(t *testing.T) {
	w := newWSLEnv(t, nil)
	archive := tarGz(t)
	a := toWSL(binaryCopy(t, w.srv, "job-a", archive))
	b := toWSL(binaryCopy(t, w.srv, "job-b", archive))
	b.Package.Version = "b6101"
	w.src.set("job-a", archive)
	w.src.set("job-b", archive)
	w.in.Apply(docOf(a, b))
	waitPhase(t, w.in, "job-a", transfer.PhaseDone)
	waitPhase(t, w.in, "job-b", transfer.PhaseDone)
	for _, v := range []string{"b6100", "b6101"} {
		if !exists(filepath.Join(w.root, "binaries", "llama.cpp", v, "llama-server")) {
			t.Fatalf("version %s missing", v)
		}
	}
	// A same-place job conflicts in the ledger or at the rename, never
	// overwrites.
	c := toWSL(binaryCopy(t, w.srv, "job-c", archive))
	w.src.set("job-c", archive)
	w.in.Apply(docOf(a, b, c))
	if r := waitPhase(t, w.in, "job-c", transfer.PhaseFailed); r.ErrorCode != CodeRecordFailed && r.ErrorCode != CodeTargetExists {
		t.Fatalf("report = %+v", r)
	}
	if _, ok := w.led.Committed("job-a"); !ok {
		t.Fatal("the first install was lost")
	}
}

// TestWSLScriptedPassesMirrorEnv: the mirror entries reach a WSL install
// script through run-script's --env, and the real helper accepts them.
func TestWSLScriptedPassesMirrorEnv(t *testing.T) {
	w := newWSLEnv(t, nil)
	var targets []string
	var mu sync.Mutex
	w.in.opts.MirrorEnv = func(target string) []string {
		mu.Lock()
		targets = append(targets, target)
		mu.Unlock()
		return append(mirrorEnvFixture(), "LD_PRELOAD=/evil.so")
	}
	platform := helperPlatform(t)
	out := t.TempDir()
	script := "set -e\nenv > " + filepath.Join(out, "env.txt") + "\n" + createsVenv
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-m", platform, script))))
	waitPhase(t, w.in, "job-m", transfer.PhaseDone)

	env := readEnvDump(t, filepath.Join(out, "env.txt"))
	for _, kv := range mirrorEnvFixture() {
		k, v, _ := strings.Cut(kv, "=")
		if got, ok := env[k]; !ok || got != v {
			t.Errorf("WSL script env %s = %q (set %v), want %q", k, got, ok, v)
		}
	}
	if _, ok := env["LD_PRELOAD"]; ok {
		t.Error("a foreign name reached the WSL script")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"wsl:" + w.target.Distro}; !slices.Equal(targets, want) {
		t.Errorf("MirrorEnv targets = %q, want %q", targets, want)
	}
}

// TestWSLScriptedWithoutMirrorEnvForTheDistro: a distro MirrorEnv gives no
// entries (its helper does not list mirror_env) runs the script without
// any, so an older helper never sees an --env name it would refuse.
func TestWSLScriptedWithoutMirrorEnvForTheDistro(t *testing.T) {
	w := newWSLEnv(t, nil)
	w.in.opts.MirrorEnv = func(target string) []string {
		if target == "native" {
			return mirrorEnvFixture()
		}
		return nil
	}
	platform := helperPlatform(t)
	out := t.TempDir()
	script := "set -e\nenv > " + filepath.Join(out, "env.txt") + "\n" + createsVenv
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-n", platform, script))))
	waitPhase(t, w.in, "job-n", transfer.PhaseDone)

	env := readEnvDump(t, filepath.Join(out, "env.txt"))
	if got := env["PIP_INDEX_URL"]; got != "" {
		t.Errorf("WSL script got PIP_INDEX_URL = %q, want the empty hook", got)
	}
}

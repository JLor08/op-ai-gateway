// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-server-agent/internal/pkgfmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const testDistro = "Ubuntu-24.04"

// stubCall is one runner invocation the stub saw.
type stubCall struct {
	args      []string
	env       []string
	stdin     []byte
	stdinNil  bool
	stdoutMax int64
}

// helperCommand is the install-helper command of a call ("" for the
// running-distro list), and the flags after it.
func (c stubCall) helperCommand() (string, []string) {
	i := slices.Index(c.args, "install-helper")
	if i < 0 || i+1 >= len(c.args) {
		return "", nil
	}
	return c.args[i+1], c.args[i+2:]
}

// addressesDistro reports whether the call names a distro (-d), i.e. would
// start the WSL VM.
func (c stubCall) addressesDistro() bool { return slices.Contains(c.args, "-d") }

// exitErr is a runner error carrying an exit status, as *exec.ExitError does.
type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// stubWSL plays wsl.exe for a WSLTarget: running says whether the distro is
// in the running list; answer answers each helper command.
type stubWSL struct {
	mu         sync.Mutex
	calls      []stubCall
	running    bool
	listErr    error
	notInstall bool  // the distro is not in the installed list
	installErr error // the installed list fails
	answer     func(cmd string, flags []string, stdin []byte) ([]byte, error)
}

func (s *stubWSL) run(ctx context.Context, exe string, args, env []string, stdin io.Reader, stdoutMax int64) ([]byte, error) {
	c := stubCall{args: slices.Clone(args), env: slices.Clone(env), stdinNil: stdin == nil, stdoutMax: stdoutMax}
	if stdin != nil {
		// Like the production runner: a payload read error ends stdin, and
		// the helper answers what it got.
		c.stdin, _ = io.ReadAll(stdin)
	}
	s.mu.Lock()
	s.calls = append(s.calls, c)
	running, listErr, notInstall, installErr, answer := s.running, s.listErr, s.notInstall, s.installErr, s.answer
	s.mu.Unlock()
	if exe != `C:\wsl.exe` {
		return nil, fmt.Errorf("unexpected exe %q", exe)
	}
	if slices.Equal(args, []string{"--list", "--running", "--quiet"}) {
		if listErr != nil {
			return nil, listErr
		}
		if running {
			return []byte("\xff\xfeD\x00e\x00b\x00i\x00a\x00n\x00\r\x00\n\x00u\x00b\x00u\x00n\x00t\x00u\x00-\x002\x004\x00.\x000\x004\x00\r\x00\n\x00"), nil
		}
		return []byte("Debian\r\n"), nil
	}
	if slices.Equal(args, []string{"--list", "--quiet"}) {
		switch {
		case installErr != nil:
			return nil, installErr
		case notInstall:
			return []byte("Debian\r\n"), nil
		}
		return []byte("Debian\r\nUbuntu-24.04\r\n"), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd, flags := c.helperCommand()
	if answer == nil {
		return nil, errors.New("no answer configured")
	}
	return answer(cmd, flags, c.stdin)
}

func (s *stubWSL) recorded() []stubCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *stubWSL) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func newStubTarget(s *stubWSL) *WSLTarget {
	return &WSLTarget{
		Distro: testDistro,
		Root:   "/home/ai/op-install",
		Helper: "/home/ai/bin/op-ai-server-agent",
		Exe:    `C:\wsl.exe`,
		User:   "ai",
		Env:    []string{"SYSTEMROOT=C:\\Windows", "WSL_UTF8=1"},
		Run:    s.run,
	}
}

// okAnswers answers version and statfs like a current helper.
func okAnswers(total, free uint64) func(string, []string, []byte) ([]byte, error) {
	return func(cmd string, _ []string, _ []byte) ([]byte, error) {
		switch cmd {
		case "version":
			return []byte(`{"ok":true,"platform":"linux-x86_64","protocol":1}` + "\n"), nil
		case "statfs":
			return fmt.Appendf(nil, `{"free":%d,"ok":true,"total":%d}`+"\n", free, total), nil
		}
		return []byte(`{"ok":true}`), nil
	}
}

// TestWSLTargetStatusNeverBootsStoppedDistro: with the distro absent from the
// running list, Status makes no call that names the distro, and reports
// stopped.
func TestWSLTargetStatusNeverBootsStoppedDistro(t *testing.T) {
	s := &stubWSL{answer: okAnswers(10, 5)}
	tg := newStubTarget(s)
	if got := tg.Status(context.Background()); got != HelperStopped {
		t.Fatalf("Status = %q, want stopped", got)
	}
	calls := s.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls = %+v, want only the running and the installed list", calls)
	}
	for _, c := range calls {
		if c.addressesDistro() {
			t.Fatalf("a call named the distro of a stopped target: %q", c.args)
		}
	}
	if row := tg.Target(); row.Helper != string(HelperStopped) || row.Target != "wsl:"+testDistro {
		t.Fatalf("row = %+v", row)
	}
}

// TestWSLTargetStatusOK: a running distro asks version, then statfs with the
// configured root, through wsl.exe -d <distro> -u <user> --cd / --exec.
func TestWSLTargetStatusOK(t *testing.T) {
	s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
	tg := newStubTarget(s)
	if got := tg.Status(context.Background()); got != HelperOK {
		t.Fatalf("Status = %q, want ok", got)
	}
	calls := s.recorded()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want list, version, statfs", len(calls))
	}
	wantVersion := []string{"-d", testDistro, "-u", "ai", "--cd", "/", "--exec", tg.Helper, "install-helper", "version"}
	if !slices.Equal(calls[1].args, wantVersion) {
		t.Fatalf("version argv = %q, want %q", calls[1].args, wantVersion)
	}
	wantStatfs := []string{"-d", testDistro, "-u", "ai", "--cd", "/", "--exec", tg.Helper, "install-helper", "statfs", "--root", tg.Root}
	if !slices.Equal(calls[2].args, wantStatfs) {
		t.Fatalf("statfs argv = %q, want %q", calls[2].args, wantStatfs)
	}
	for _, c := range calls {
		if !slices.Equal(c.env, tg.Env) {
			t.Fatalf("env = %q, want %q", c.env, tg.Env)
		}
	}
	row := tg.Target()
	if row.Platform != pkgfmt.PlatformLinuxX8664 || row.Helper != "ok" || row.TotalBytes == nil || *row.TotalBytes != 1000 || row.FreeBytes == nil || *row.FreeBytes != 400 {
		t.Fatalf("row = %+v", row)
	}
}

// TestWSLTargetStatusVersionMismatch: another protocol is version_mismatch,
// and statfs is not asked.
func TestWSLTargetStatusVersionMismatch(t *testing.T) {
	s := &stubWSL{running: true, answer: func(cmd string, _ []string, _ []byte) ([]byte, error) {
		if cmd == "version" {
			return []byte(`{"ok":true,"platform":"linux-x86_64","protocol":2}`), nil
		}
		t.Errorf("unexpected command %q after a version mismatch", cmd)
		return nil, errors.New("unexpected")
	}}
	tg := newStubTarget(s)
	if got := tg.Status(context.Background()); got != HelperVersionMismatch {
		t.Fatalf("Status = %q, want version_mismatch", got)
	}
}

// TestWSLTargetStatusMissing: a helper that is not there (exit 127, or the
// exec failure text) is missing.
func TestWSLTargetStatusMissing(t *testing.T) {
	for name, err := range map[string]error{
		"exit 127":  exitErr(127),
		"not found": fmt.Errorf("%w: execvpe(/home/ai/bin/op-ai-server-agent) failed: No such file or directory", exitErr(1)),
	} {
		s := &stubWSL{running: true, answer: func(string, []string, []byte) ([]byte, error) { return nil, err }}
		if got := newStubTarget(s).Status(context.Background()); got != HelperMissing {
			t.Errorf("%s: Status = %q, want missing", name, got)
		}
	}
}

// TestWSLTargetStatusUnavailable: a failing running list, a helper that does
// not answer one JSON object, and a refused user (no call at all) are
// unavailable.
func TestWSLTargetStatusUnavailable(t *testing.T) {
	s := &stubWSL{listErr: errors.New("wsl.exe not installed"), installErr: errors.New("wsl.exe not installed")}
	if got := newStubTarget(s).Status(context.Background()); got != HelperUnavailable {
		t.Errorf("list failure: Status = %q", got)
	}
	for name, out := range map[string]string{
		"garbage":       "Usage: op-ai-server-agent ...",
		"two objects":   `{"ok":true,"protocol":1}{"ok":true}`,
		"no ok":         `{"protocol":1}`,
		"helper failed": `{"ok":false,"code":"helper.bad_args","message":"x"}`,
	} {
		s := &stubWSL{running: true, answer: func(string, []string, []byte) ([]byte, error) { return []byte(out), exitErr(1) }}
		if got := newStubTarget(s).Status(context.Background()); got != HelperUnavailable {
			t.Errorf("%s: Status = %q, want unavailable", name, got)
		}
	}
	for _, user := range []string{"", "root", "0"} {
		s := &stubWSL{running: true, answer: okAnswers(1, 1)}
		tg := newStubTarget(s)
		tg.User = user
		if got := tg.Status(context.Background()); got != HelperUnavailable || len(s.recorded()) != 0 {
			t.Errorf("user %q: Status = %q after %d calls, want unavailable and no call", user, got, len(s.recorded()))
		}
	}
	if row := (&WSLTarget{Distro: testDistro}).Target(); row.Helper != string(HelperUnavailable) {
		t.Errorf("a target never checked reports %q, want unavailable", row.Helper)
	}
}

// TestWSLTargetStatusKeepsLastValuesWhileStopped: a distro that stopped keeps
// the platform and statfs values of its last running check; a failing statfs
// keeps them too.
func TestWSLTargetStatusKeepsLastValuesWhileStopped(t *testing.T) {
	s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
	tg := newStubTarget(s)
	tg.Status(context.Background())
	s.set(func() { s.running = false })
	if got := tg.Status(context.Background()); got != HelperStopped {
		t.Fatalf("Status = %q, want stopped", got)
	}
	row := tg.Target()
	if row.Platform != pkgfmt.PlatformLinuxX8664 || row.TotalBytes == nil || *row.TotalBytes != 1000 || *row.FreeBytes != 400 {
		t.Fatalf("stopped row = %+v, want the last values kept", row)
	}
	s.set(func() {
		s.running = true
		s.answer = func(cmd string, flags []string, stdin []byte) ([]byte, error) {
			if cmd == "statfs" {
				return []byte(`{"ok":false,"code":"install.space_unknown","message":"x"}`), exitErr(1)
			}
			return okAnswers(0, 0)(cmd, flags, stdin)
		}
	})
	if got := tg.Status(context.Background()); got != HelperOK {
		t.Fatalf("Status = %q, want ok despite a failing statfs", got)
	}
	if row := tg.Target(); *row.TotalBytes != 1000 || *row.FreeBytes != 400 {
		t.Fatalf("row after a failed statfs = %+v, want the last values kept", row)
	}
}

// TestWSLTargetCallStreamsStdin: the framed header and the payload reach the
// helper byte for byte, after --root <configured root>, and the answer is
// decoded into out.
func TestWSLTargetCallStreamsStdin(t *testing.T) {
	var gotFlags []string
	s := &stubWSL{answer: func(cmd string, flags []string, _ []byte) ([]byte, error) {
		gotFlags = flags
		return []byte(`{"ok":true,"rehashed":3}`), nil
	}}
	tg := newStubTarget(s)
	header := map[string]any{"format": "zip", "entries": []string{"a"}}
	payload := []byte("PK\x03\x04\x00\xffarchive bytes")
	var out struct {
		Rehashed int `json:"rehashed"`
	}
	if err := tg.Call(context.Background(), "extract", []string{"--job", "j1"}, header, bytes.NewReader(payload), &out); err != nil {
		t.Fatalf("Call: %v", err)
	}
	hdr, _ := json.Marshal(header)
	want := binary.BigEndian.AppendUint32(nil, uint32(len(hdr)))
	want = append(append(want, hdr...), payload...)
	calls := s.recorded()
	if len(calls) != 1 || !bytes.Equal(calls[0].stdin, want) {
		t.Fatalf("stdin = %q, want %q", calls[0].stdin, want)
	}
	if !slices.Equal(gotFlags, []string{"--root", tg.Root, "--job", "j1"}) {
		t.Fatalf("flags = %q", gotFlags)
	}
	if calls[0].addressesDistro() != true || out.Rehashed != 3 {
		t.Fatalf("call %q, out %+v", calls[0].args, out)
	}
	if calls[0].stdoutMax != WSLAnswerMax {
		t.Fatalf("extract stdout bound = %d, want %d", calls[0].stdoutMax, WSLAnswerMax)
	}
}

// TestWSLTargetCallStdin: a header without a payload is framed alone; a call
// without a header leaves stdin open (nil reader: run-script reads EOF as a
// cancel); a payload without a header is refused before any call.
func TestWSLTargetCallStdin(t *testing.T) {
	s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) { return []byte(`{"ok":true}`), nil }}
	tg := newStubTarget(s)
	if err := tg.Call(context.Background(), "verify", []string{"--rel", "binaries/x/1"}, map[string]string{"mode": "snapshot"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := tg.Call(context.Background(), "run-script", []string{"--rel", "binaries/x/1"}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	calls := s.recorded()
	if len(calls) != 2 || calls[0].stdinNil || len(calls[0].stdin) != 4+len(`{"mode":"snapshot"}`) {
		t.Fatalf("verify stdin = %q", calls[0].stdin)
	}
	if !calls[1].stdinNil {
		t.Fatalf("run-script got a stdin reader; it must stay open (nil)")
	}
	if err := tg.Call(context.Background(), "model-put", nil, nil, strings.NewReader("x"), nil); err == nil {
		t.Fatal("a payload without a header was accepted")
	}
	if len(s.recorded()) != 2 {
		t.Fatal("a refused call reached the runner")
	}
}

// TestWSLTargetCallStdoutBounds: verify and seal-snapshot answers may be as
// large as the helper's header bound; every other answer is bounded to 1 MiB.
func TestWSLTargetCallStdoutBounds(t *testing.T) {
	s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) { return []byte(`{"ok":true}`), nil }}
	tg := newStubTarget(s)
	for cmd, want := range map[string]int64{
		"verify": HelperHeaderMax, "seal-snapshot": HelperHeaderMax,
		"rename": WSLAnswerMax, "remove": WSLAnswerMax, "run-script": WSLAnswerMax, "statfs": WSLAnswerMax,
	} {
		before := len(s.recorded())
		if err := tg.Call(context.Background(), cmd, nil, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := s.recorded()[before].stdoutMax; got != want {
			t.Errorf("%s: stdout bound %d, want %d", cmd, got, want)
		}
	}
	if WSLAnswerMax != 1<<20 {
		t.Errorf("WSLAnswerMax = %d, want 1 MiB", WSLAnswerMax)
	}
}

// TestWSLTargetCallHelperError: a helper ok:false answer is an *Error with
// the helper's code (so a job reports it as the native code) wrapping a
// *HelperError; the answer's other fields are still decoded into out.
func TestWSLTargetCallHelperError(t *testing.T) {
	s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) {
		return []byte(`{"code":"install.script_failed","exit":3,"log":"boom","message":"the install script failed","ok":false}` + "\n"), exitErr(1)
	}}
	tg := newStubTarget(s)
	var out struct {
		Exit int    `json:"exit"`
		Log  string `json:"log"`
	}
	err := tg.Call(context.Background(), "run-script", nil, nil, nil, &out)
	var e *Error
	var he *HelperError
	if !errors.As(err, &e) || e.Code != CodeScriptFailed || !errors.As(err, &he) || he.Code != CodeScriptFailed || he.Command != "run-script" {
		t.Fatalf("err = %v, want *Error install.script_failed wrapping a *HelperError", err)
	}
	if out.Exit != 3 || out.Log != "boom" {
		t.Fatalf("out = %+v, want the failure answer's fields", out)
	}
	if r := failedReport("j", err); r.ErrorCode != CodeScriptFailed || r.ErrorMessage != MessageFor(CodeScriptFailed) {
		t.Fatalf("report = %+v", r)
	}
}

// TestWSLTargetCallUnavailable: a call that produced no helper answer is
// install.wsl_helper_unavailable; so is an over-long answer and a refused
// user (no call); a cancelled call wraps the context's error.
func TestWSLTargetCallUnavailable(t *testing.T) {
	for name, res := range map[string]struct {
		out string
		err error
	}{
		"wsl.exe failed": {"", exitErr(-1)},
		"no json":        {"wsl: the distro could not be started", exitErr(1)},
		"no ok":          {`{"code":"x"}`, nil},
		"too large":      {"", errors.New("runtime: the wsl.exe call printed more than its stdout bound")},
	} {
		s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) { return []byte(res.out), res.err }}
		err := newStubTarget(s).Call(context.Background(), "rename", nil, nil, nil, nil)
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeWSLHelperUnavailable {
			t.Errorf("%s: err = %v, want install.wsl_helper_unavailable", name, err)
		}
	}
	s := &stubWSL{answer: okAnswers(1, 1)}
	tg := newStubTarget(s)
	tg.User = "root"
	var e *Error
	if err := tg.Call(context.Background(), "rename", nil, nil, nil, nil); !errors.As(err, &e) || e.Code != CodeWSLHelperUnavailable || len(s.recorded()) != 0 {
		t.Errorf("root user: err = %v after %d calls", err, len(s.recorded()))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := newStubTarget(s).Call(ctx, "run-script", nil, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v, want context.Canceled", err)
	}
}

// TestWSLTargetCallRefusesRootFlag: the root is always the configured one;
// a caller can neither pass its own nor reach a bad configured root.
func TestWSLTargetCallRefusesRootFlag(t *testing.T) {
	s := &stubWSL{answer: okAnswers(1, 1)}
	tg := newStubTarget(s)
	for _, args := range [][]string{{"--root", "/etc"}, {"--root=/etc"}, {"-root", "/etc"}, {"-root=/etc"}} {
		if err := tg.Call(context.Background(), "rename", args, nil, nil, nil); err == nil {
			t.Errorf("args %q accepted", args)
		}
	}
	for _, root := range []string{"/", "relative", "/a/../b", "/a/"} {
		bad := newStubTarget(s)
		bad.Root = root
		if err := bad.Call(context.Background(), "rename", nil, nil, nil, nil); err == nil {
			t.Errorf("root %q accepted", root)
		}
	}
	if n := len(s.recorded()); n != 0 {
		t.Fatalf("%d refused calls reached the runner", n)
	}
}

// TestInstallCapsTargets: the install block lists the native target first,
// then each WSL root with its helper status, platform and space; while the
// distro is stopped its last statfs values stay.
func TestInstallCapsTargets(t *testing.T) {
	s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
	tg := newStubTarget(s)
	in, err := New(Options{
		BinariesDir: filepath.Join(t.TempDir(), "b"),
		Platform:    pkgfmt.PlatformWindowsX8664,
		WSLTargets:  map[string]*WSLTarget{testDistro: tg},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	caps := in.Caps()
	if len(caps.Targets) != 2 || caps.Targets[0].Target != "native" || caps.Targets[0].Platform != pkgfmt.PlatformWindowsX8664 || caps.Targets[0].Helper != "" {
		t.Fatalf("targets before a check = %+v", caps.Targets)
	}
	if w := caps.Targets[1]; w.Target != "wsl:"+testDistro || w.Helper != "unavailable" || w.TotalBytes != nil {
		t.Fatalf("wsl row before a check = %+v", w)
	}
	in.RefreshWSLTargets(context.Background())
	w := in.Caps().Targets[1]
	if w.Helper != "ok" || w.Platform != pkgfmt.PlatformLinuxX8664 || *w.TotalBytes != 1000 || *w.FreeBytes != 400 {
		t.Fatalf("wsl row = %+v", w)
	}
	s.set(func() { s.running = false })
	in.RefreshWSLTargets(context.Background())
	w = in.Caps().Targets[1]
	if w.Helper != "stopped" || w.Platform != pkgfmt.PlatformLinuxX8664 || *w.TotalBytes != 1000 || *w.FreeBytes != 400 {
		t.Fatalf("stopped wsl row = %+v, want stale values kept", w)
	}
	raw, _ := json.Marshal(in.Caps().Targets)
	want := `[{"target":"native","platform":"windows-x86_64"},{"target":"wsl:Ubuntu-24.04","platform":"linux-x86_64","helper":"stopped","last_status":"ok","total_bytes":1000,"free_bytes":400}]`
	if string(raw) != want {
		t.Fatalf("targets JSON = %s, want %s", raw, want)
	}

	plain, err := New(Options{ModelsDir: filepath.Join(t.TempDir(), "m"), Platform: pkgfmt.PlatformLinuxAarch64})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if got := plain.Caps().Targets; len(got) != 1 || got[0].Target != "native" || got[0].Platform != pkgfmt.PlatformLinuxAarch64 {
		t.Fatalf("native-only targets = %+v", got)
	}
}

// failAfter yields n bytes of payload, then fails.
type failAfter struct {
	n   int
	err error
}

func (f *failAfter) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, f.err
	}
	k := min(len(p), f.n)
	f.n -= k
	return k, nil
}

// TestWSLTargetStoppedRowLastStatus: a stopped row tells what the last check
// of the running distro found. ok -> stopped keeps last_status ok with the
// platform and space; ok -> missing -> stopped and ok -> version_mismatch ->
// stopped carry that status and clear platform and space.
func TestWSLTargetStoppedRowLastStatus(t *testing.T) {
	s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
	tg := newStubTarget(s)
	tg.Status(context.Background())
	if row := tg.Target(); row.Helper != "ok" || row.LastStatus != "ok" {
		t.Fatalf("running ok row = %+v", row)
	}
	s.set(func() { s.running = false })
	tg.Status(context.Background())
	if row := tg.Target(); row.Helper != "stopped" || row.LastStatus != "ok" || row.Platform != pkgfmt.PlatformLinuxX8664 || row.TotalBytes == nil {
		t.Fatalf("ok -> stopped row = %+v, want last_status ok with platform and space", row)
	}
	raw, _ := json.Marshal(tg.Target())
	if want := `{"target":"wsl:Ubuntu-24.04","platform":"linux-x86_64","helper":"stopped","last_status":"ok","total_bytes":1000,"free_bytes":400}`; string(raw) != want {
		t.Fatalf("JSON = %s, want %s", raw, want)
	}

	for name, answer := range map[string]func(string, []string, []byte) ([]byte, error){
		"missing": func(string, []string, []byte) ([]byte, error) { return nil, exitErr(127) },
		"version_mismatch": func(string, []string, []byte) ([]byte, error) {
			return []byte(`{"ok":true,"platform":"linux-x86_64","protocol":2}`), nil
		},
	} {
		s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
		tg := newStubTarget(s)
		tg.Status(context.Background())
		s.set(func() { s.answer = answer })
		if got := tg.Status(context.Background()); string(got) != name {
			t.Fatalf("%s: Status = %q", name, got)
		}
		s.set(func() { s.running = false })
		tg.Status(context.Background())
		row := tg.Target()
		if row.Helper != "stopped" || row.LastStatus != name || row.Platform != "" || row.TotalBytes != nil || row.FreeBytes != nil {
			t.Fatalf("ok -> %s -> stopped row = %+v, want last_status %s, platform and space cleared", name, row, name)
		}
	}
}

// TestWSLTargetUnknownDistro: a distro that is neither running nor installed
// (a mistyped name) is unavailable, never stopped, and a distro that went
// away forgets its last check; a failing installed list is unavailable and
// keeps what it knew.
func TestWSLTargetUnknownDistro(t *testing.T) {
	s := &stubWSL{notInstall: true}
	tg := newStubTarget(s)
	if got := tg.Status(context.Background()); got != HelperUnavailable {
		t.Fatalf("unknown distro: Status = %q, want unavailable", got)
	}
	for _, c := range s.recorded() {
		if c.addressesDistro() {
			t.Fatalf("a call named an unknown distro: %q", c.args)
		}
	}

	s = &stubWSL{running: true, answer: okAnswers(1000, 400)}
	tg = newStubTarget(s)
	tg.Status(context.Background())
	s.set(func() { s.running, s.installErr = false, errors.New("wsl.exe failed") })
	if got := tg.Status(context.Background()); got != HelperUnavailable {
		t.Fatalf("installed list failure: Status = %q", got)
	}
	if row := tg.Target(); row.LastStatus != "ok" || row.TotalBytes == nil {
		t.Fatalf("installed list failure row = %+v, want the last check kept", row)
	}
	s.set(func() { s.installErr, s.notInstall = nil, true })
	tg.Status(context.Background())
	if row := tg.Target(); row.Helper != "unavailable" || row.LastStatus != "" || row.Platform != "" || row.TotalBytes != nil {
		t.Fatalf("distro gone row = %+v, want everything forgotten", row)
	}
}

// TestWSLTargetListFailureAfterOK: a failing running list after an ok check
// falls back to the installed list: the listed distro reports stopped,
// keeping last_status ok and the last values, and no call names it.
func TestWSLTargetListFailureAfterOK(t *testing.T) {
	s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
	tg := newStubTarget(s)
	tg.Status(context.Background())
	before := len(s.recorded())
	s.set(func() { s.listErr = errors.New("wsl.exe failed") })
	if got := tg.Status(context.Background()); got != HelperStopped {
		t.Fatalf("Status = %q, want stopped", got)
	}
	for _, c := range s.recorded()[before:] {
		if c.addressesDistro() {
			t.Fatalf("a call named the distro after a failed running list: %q", c.args)
		}
	}
	if row := tg.Target(); row.LastStatus != "ok" || row.Platform != pkgfmt.PlatformLinuxX8664 || *row.FreeBytes != 400 {
		t.Fatalf("row = %+v, want the last ok check kept", row)
	}
}

// TestWSLTargetRunningListErrorFallsBack pins the fallback of a failing
// wsl.exe --list --running --quiet (which may exit non-zero when nothing
// runs): the installed list decides. A listed distro is stopped and never
// addressed (that would boot it), an unlisted one is unavailable and gone,
// and with both lists failing the target is unavailable.
func TestWSLTargetRunningListErrorFallsBack(t *testing.T) {
	cases := []struct {
		name       string
		notInstall bool
		installErr error
		want       HelperStatus
		lastKept   bool
	}{
		{name: "listed", want: HelperStopped, lastKept: true},
		{name: "not listed", notInstall: true, want: HelperUnavailable},
		{name: "both fail", installErr: errors.New("wsl.exe failed"), want: HelperUnavailable, lastKept: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
			tg := newStubTarget(s)
			if got := tg.Status(context.Background()); got != HelperOK {
				t.Fatalf("first Status = %q, want ok", got)
			}
			before := len(s.recorded())
			s.set(func() {
				s.listErr, s.notInstall, s.installErr = exitErr(1), c.notInstall, c.installErr
			})
			if got := tg.Status(context.Background()); got != c.want {
				t.Fatalf("Status = %q, want %q", got, c.want)
			}
			calls := s.recorded()[before:]
			if len(calls) != 2 {
				t.Fatalf("calls = %+v, want the running and the installed list only", calls)
			}
			for _, call := range calls {
				if call.addressesDistro() {
					t.Fatalf("a call named the distro: %q", call.args)
				}
			}
			row := tg.Target()
			if kept := row.LastStatus == "ok" && row.TotalBytes != nil; kept != c.lastKept {
				t.Fatalf("row = %+v, last check kept = %v, want %v", row, kept, c.lastKept)
			}
		})
	}
	// A distro never checked before: a failing running list and a listed
	// distro is stopped from the first check on (the Ruling T9 offer).
	s := &stubWSL{listErr: exitErr(1), answer: okAnswers(1, 1)}
	tg := newStubTarget(s)
	if got := tg.Status(context.Background()); got != HelperStopped {
		t.Fatalf("first check: Status = %q, want stopped", got)
	}
	for _, c := range s.recorded() {
		if c.addressesDistro() {
			t.Fatalf("first check named the distro: %q", c.args)
		}
	}
}

// TestWSLTargetCallPayloadReadError: a payload that fails mid-stream is
// copy.io_failed, not the code of whatever the helper made of the truncated
// stream.
func TestWSLTargetCallPayloadReadError(t *testing.T) {
	s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) {
		return []byte(`{"code":"archive.listing_mismatch","message":"x","ok":false}`), exitErr(1)
	}}
	err := newStubTarget(s).Call(context.Background(), "extract", []string{"--job", "j"}, map[string]string{"format": "zip"}, &failAfter{n: 5000, err: errors.New("disk read failed")}, nil)
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeIOFailed || !strings.Contains(err.Error(), "disk read failed") {
		t.Fatalf("err = %v, want copy.io_failed carrying the read error", err)
	}
}

// TestWSLTargetCallHelperCodeShape: a failure code that is not a dotted
// lowercase agent code of at most 64 bytes never becomes a job's code.
func TestWSLTargetCallHelperCodeShape(t *testing.T) {
	for _, code := range []string{"Copy.IO", "copy", "copy.", ".x", "copy io", "copy.io/../x", "a." + strings.Repeat("b", 63), "x.y\n"} {
		raw, _ := json.Marshal(map[string]any{"ok": false, "code": code, "message": "m"})
		s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) { return raw, exitErr(1) }}
		err := newStubTarget(s).Call(context.Background(), "rename", nil, nil, nil, nil)
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeWSLHelperUnavailable {
			t.Errorf("code %q: err = %v, want install.wsl_helper_unavailable", code, err)
		}
	}
	for _, code := range []string{"copy.io_failed", "archive.listing_mismatch", "helper.bad_path", "a." + strings.Repeat("b", 62)} {
		raw, _ := json.Marshal(map[string]any{"ok": false, "code": code, "message": "m"})
		s := &stubWSL{answer: func(string, []string, []byte) ([]byte, error) { return raw, exitErr(1) }}
		var e *Error
		if err := newStubTarget(s).Call(context.Background(), "rename", nil, nil, nil, nil); !errors.As(err, &e) || e.Code != code {
			t.Errorf("code %q: err = %v", code, err)
		}
	}
}

// TestWSLTargetCallOversizedHeader: a header over the bound is refused before
// any call, install.snapshot_too_large for verify and remove (their entries
// are a package tree) and copy.invalid_job otherwise.
func TestWSLTargetCallOversizedHeader(t *testing.T) {
	old := wslHeaderMax
	wslHeaderMax = 64
	t.Cleanup(func() { wslHeaderMax = old })
	s := &stubWSL{answer: okAnswers(1, 1)}
	tg := newStubTarget(s)
	big := map[string]string{"entries": strings.Repeat("x", 100)}
	for cmd, want := range map[string]string{"verify": CodeSnapshotTooLarge, "remove": CodeSnapshotTooLarge, "extract": CodeInvalidJob, "assemble": CodeInvalidJob, "model-put": CodeInvalidJob} {
		var e *Error
		if err := tg.Call(context.Background(), cmd, nil, big, nil, nil); !errors.As(err, &e) || e.Code != want {
			t.Errorf("%s: err = %v, want %s", cmd, err, want)
		}
	}
	if n := len(s.recorded()); n != 0 {
		t.Fatalf("%d oversized calls reached the runner", n)
	}
	small := map[string]string{"m": "s"}
	if err := tg.Call(context.Background(), "verify", nil, small, strings.NewReader("tail"), nil); err != nil {
		t.Fatal(err)
	}
	hdr, _ := json.Marshal(small)
	want := append(binary.BigEndian.AppendUint32(nil, uint32(len(hdr))), hdr...)
	if got := s.recorded()[0].stdin; !bytes.Equal(got, append(want, "tail"...)) {
		t.Fatalf("stdin = %q", got)
	}
}

// TestWSLTargetTransientVersionFailureKeepsLastStatus: a version call that
// fails without a definite answer (a timeout, a garbled answer) while the
// distro runs is unavailable but keeps last_status ok, so the stopped row
// afterwards still reads last_status ok.
func TestWSLTargetTransientVersionFailureKeepsLastStatus(t *testing.T) {
	for name, fail := range map[string]func(string, []string, []byte) ([]byte, error){
		"timeout": func(string, []string, []byte) ([]byte, error) { return nil, context.DeadlineExceeded },
		"garbled": func(string, []string, []byte) ([]byte, error) { return []byte("wsl: something"), exitErr(1) },
	} {
		s := &stubWSL{running: true, answer: okAnswers(1000, 400)}
		tg := newStubTarget(s)
		tg.Status(context.Background())
		s.set(func() { s.answer = fail })
		if got := tg.Status(context.Background()); got != HelperUnavailable {
			t.Fatalf("%s: Status = %q, want unavailable", name, got)
		}
		if row := tg.Target(); row.LastStatus != "ok" {
			t.Fatalf("%s: running row = %+v, want last_status ok kept", name, row)
		}
		s.set(func() { s.running = false })
		tg.Status(context.Background())
		if row := tg.Target(); row.Helper != "stopped" || row.LastStatus != "ok" || row.Platform != pkgfmt.PlatformLinuxX8664 || row.FreeBytes == nil {
			t.Fatalf("%s: stopped row = %+v, want last_status ok with platform and space", name, row)
		}
	}
}

// stuckErr is the runner's ErrWSLStdinStuck as Call sees it.
type stuckErr struct{}

func (stuckErr) Error() string    { return "stdin reader did not return" }
func (stuckErr) StdinStuck() bool { return true }

// gateReader blocks its first Read until release, then fails.
type gateReader struct {
	release chan struct{}
	entered chan struct{}
	err     error
}

func (g *gateReader) Read([]byte) (int, error) {
	close(g.entered)
	<-g.release
	return 0, g.err
}

// TestWSLTargetCallStuckPayload: a runner that gave up on a blocked payload
// read (ErrWSLStdinStuck) is copy.io_failed, and the read that returns (and
// fails) after Call returned races nothing (-race) and changes nothing.
func TestWSLTargetCallStuckPayload(t *testing.T) {
	r := &gateReader{release: make(chan struct{}), entered: make(chan struct{}), err: errors.New("late failure")}
	readerDone := make(chan struct{})
	tg := newStubTarget(&stubWSL{})
	tg.Run = func(_ context.Context, _ string, _, _ []string, stdin io.Reader, _ int64) ([]byte, error) {
		go func() {
			defer close(readerDone)
			_, _ = io.Copy(io.Discard, stdin)
		}()
		<-r.entered
		return []byte(`{"ok":true}`), stuckErr{}
	}
	err := tg.Call(context.Background(), "model-put", nil, map[string]string{}, r, nil)
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeIOFailed {
		t.Fatalf("err = %v, want copy.io_failed", err)
	}
	close(r.release)
	<-readerDone

	// A read still inside the payload when the runner returns is caught
	// even without the runner's error.
	r = &gateReader{release: make(chan struct{}), entered: make(chan struct{}), err: io.EOF}
	readerDone = make(chan struct{})
	tg.Run = func(_ context.Context, _ string, _, _ []string, stdin io.Reader, _ int64) ([]byte, error) {
		go func() {
			defer close(readerDone)
			_, _ = io.Copy(io.Discard, stdin)
		}()
		<-r.entered
		return []byte(`{"ok":true}`), nil
	}
	if err := tg.Call(context.Background(), "model-put", nil, map[string]string{}, r, nil); !errors.As(err, &e) || e.Code != CodeIOFailed {
		t.Fatalf("read in progress: err = %v, want copy.io_failed", err)
	}
	close(r.release)
	<-readerDone
}

// TestInstallCapsWSLAllowScripts: each WSL row reports whether a scripted
// package may be copied there (Task 12's copy.scripts_not_allowed): the
// opt-in install_allow_scripts and a runtime_wsl_user that is not root. The
// native AllowScripts (off on Windows) plays no part.
func TestInstallCapsWSLAllowScripts(t *testing.T) {
	for _, c := range []struct {
		name  string
		allow bool
		user  string
		want  bool
	}{
		{"allowed", true, "ai", true},
		{"opt-in off", false, "ai", false},
		{"root user", true, "root", false},
		{"uid 0", true, "0", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tg := newStubTarget(&stubWSL{running: true, answer: okAnswers(1000, 400)})
			tg.User = c.user
			in, err := New(Options{
				BinariesDir: filepath.Join(t.TempDir(), "b"), Platform: pkgfmt.PlatformWindowsX8664,
				WSLTargets: map[string]*WSLTarget{testDistro: tg}, WSLAllowScripts: c.allow,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			caps := in.Caps()
			if caps.AllowScripts || caps.Targets[0].AllowScripts {
				t.Fatalf("native scripts reported allowed: %+v", caps)
			}
			if got := caps.Targets[1].AllowScripts; got != c.want {
				t.Fatalf("wsl row allow_scripts = %v, want %v", got, c.want)
			}
			raw, _ := json.Marshal(caps.Targets[1])
			if strings.Contains(string(raw), `"allow_scripts"`) != c.want {
				t.Fatalf("wsl row JSON = %s", raw)
			}
		})
	}
}

// TestWSLTargetRunningNeverAddressesTheDistro: Running asks only the running
// list; a failing list and a refused user count as not running.
func TestWSLTargetRunningNeverAddressesTheDistro(t *testing.T) {
	s := &stubWSL{running: true}
	tg := newStubTarget(s)
	if !tg.Running(context.Background()) {
		t.Fatal("Running = false for a listed distro")
	}
	s.set(func() { s.running = false })
	if tg.Running(context.Background()) {
		t.Fatal("Running = true for an unlisted distro")
	}
	s.set(func() { s.listErr = errors.New("wsl.exe failed") })
	if tg.Running(context.Background()) {
		t.Fatal("Running = true on a failing list")
	}
	for _, c := range s.recorded() {
		if c.addressesDistro() {
			t.Fatalf("Running named the distro: %q", c.args)
		}
	}
	root := newStubTarget(&stubWSL{running: true})
	root.User = "root"
	if root.Running(context.Background()) {
		t.Fatal("Running = true for a refused user")
	}
}

// TestWSLTargetFeatures: the features of the version answer, nil without
// any, an error without an answer.
func TestWSLTargetFeatures(t *testing.T) {
	answer := `{"features":["mirror_env","mirror_config"],"ok":true,"platform":"linux-x86_64","protocol":1}`
	s := &stubWSL{running: true, answer: func(cmd string, flags []string, _ []byte) ([]byte, error) {
		if cmd != "version" || len(flags) != 0 {
			return nil, fmt.Errorf("unexpected %s %q", cmd, flags)
		}
		return []byte(answer), nil
	}}
	tg := newStubTarget(s)
	got, err := tg.Features(context.Background())
	if err != nil || !slices.Equal(got, []string{"mirror_env", "mirror_config"}) {
		t.Fatalf("Features = %q, %v", got, err)
	}
	answer = `{"ok":true,"platform":"linux-x86_64","protocol":1}`
	if got, err := tg.Features(context.Background()); err != nil || got != nil {
		t.Fatalf("Features of an older helper = %q, %v; want nil, nil", got, err)
	}
	answer = `garbled`
	if _, err := tg.Features(context.Background()); err == nil {
		t.Fatal("Features without an answer: no error")
	}
}

// TestWSLTargetMirrorConfigPartialFailure: a copy.io_failed answer comes back
// with its files, failed names and setup next to the error; the header is
// framed on stdin.
func TestWSLTargetMirrorConfigPartialFailure(t *testing.T) {
	s := &stubWSL{running: true, answer: func(cmd string, _ []string, stdin []byte) ([]byte, error) {
		if cmd != "mirror-config" {
			return nil, fmt.Errorf("unexpected %s", cmd)
		}
		if len(stdin) < 4 || !strings.Contains(string(stdin[4:]), `"remove":true`) {
			return nil, fmt.Errorf("header not framed: %q", stdin)
		}
		return []byte(`{"code":"copy.io_failed","failed":["uv.toml"],"files":[{"name":"pip.conf","state":"removed"}],` +
			`"message":"an I/O error","ok":false,"setup":{"version":1,"port":7480}}`), exitErr(1)
	}}
	ans, err := newStubTarget(s).MirrorConfig(context.Background(), map[string]bool{"remove": true})
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeIOFailed {
		t.Fatalf("err = %v, want copy.io_failed", err)
	}
	if len(ans.Files) != 1 || ans.Files[0].Name != "pip.conf" || ans.Files[0].State != "removed" {
		t.Fatalf("files = %+v", ans.Files)
	}
	if !slices.Equal(ans.Failed, []string{"uv.toml"}) || string(ans.Setup) != `{"version":1,"port":7480}` {
		t.Fatalf("failed = %q, setup = %s", ans.Failed, ans.Setup)
	}

	s.set(func() {
		s.answer = func(string, []string, []byte) ([]byte, error) { return nil, errors.New("wsl.exe failed") }
	})
	ans, err = newStubTarget(s).MirrorConfig(context.Background(), map[string]bool{"remove": true})
	if err == nil || ans.Files != nil || ans.Setup != nil {
		t.Fatalf("no answer: ans = %+v, err = %v; want a zero answer and an error", ans, err)
	}
}

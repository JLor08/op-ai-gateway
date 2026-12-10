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
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wslentry"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A WSL install target is one configured install_wsl_roots entry of a Windows
// agent: a root inside a distro that the install helper (the Linux build of
// this agent, `install-helper <cmd>`) writes to on the agent's behalf. The
// ledger, the staging of the pull and every decision stay on the Windows
// side; the helper only acts on paths below the root it is given.

// HelperStatus is a WSL target's helper status as the install block reports
// it. A target is offered copies when it is ok, or stopped with last_status
// ok (the copy then starts the distro, spec 5.4).
type HelperStatus string

// The helper statuses.
const (
	// HelperOK: the distro runs and its helper answered the exact protocol.
	HelperOK HelperStatus = "ok"
	// HelperMissing: the distro runs but has no helper at the configured path.
	HelperMissing HelperStatus = "missing"
	// HelperVersionMismatch: the helper speaks another protocol.
	HelperVersionMismatch HelperStatus = "version_mismatch"
	// HelperUnavailable: the check could not tell (wsl.exe failed, the helper
	// gave no answer, no non-root runtime_wsl_user), the distro does not
	// exist, or no check was made yet.
	HelperUnavailable HelperStatus = "unavailable"
	// HelperStopped: the distro exists but is not running; nothing addressed
	// it. The row's last_status says what the last check of the running
	// distro found.
	HelperStopped HelperStatus = "stopped"
)

// CodeWSLHelperUnavailable is the code of a helper call that produced no
// helper answer: wsl.exe failed, its stdout was not one JSON object or
// outgrew its bound, or no non-root runtime_wsl_user is configured.
const CodeWSLHelperUnavailable = "install.wsl_helper_unavailable"

// WSLAnswerMax bounds a helper answer on stdout. verify and seal-snapshot
// answers carry a StatKey per file and are bounded by HelperHeaderMax.
const WSLAnswerMax = 1 << 20

// WSLStatusInterval is how often the agent re-checks its WSL targets
// (RefreshWSLTargets). A check of a stopped distro is two wsl.exe --list
// calls, which never start the VM; of a running one, the running list,
// version and statfs. Each call is bounded by wslStatusCallTimeout (10 s);
// a call cancelled at that deadline or at shutdown may take the runner's
// cancel grace (10 s, runtime.ExecWSLStreamRunner) on top, so one Status
// takes at most about 3 x 20 s = 60 s, and an agent shutdown waits at most
// about 20 s per target for a check in flight (the remaining calls are
// skipped once the context ended).
const WSLStatusInterval = time.Minute

// wslStatusCallTimeout bounds each wsl.exe call of a Status check (the
// running and installed lists, version, statfs), like the runtime's helper
// calls.
const wslStatusCallTimeout = 10 * time.Second

// WSLRunner runs one wsl.exe call: args and env, stdin fed from the reader
// (nil: left open until the process exits or ctx ends), stdout returned and
// bounded to stdoutMax. A non-zero exit returns stdout with an error; when ctx
// ends it closes stdin first and kills wsl.exe after a grace period. The
// production runner is runtime.ExecWSLStreamRunner.
type WSLRunner func(ctx context.Context, exe string, args, env []string, stdin io.Reader, stdoutMax int64) ([]byte, error)

// WSLTarget is the helper client of one WSL install root.
//
// Status checks the helper without ever starting a stopped distro and keeps
// the result for the install block (Target). Call runs one helper command and
// may start the distro: it is only for copy jobs, deletes and starts in that
// distro. Both are safe for concurrent use.
type WSLTarget struct {
	// Distro is the distro name as configured; Root and Helper are the
	// Linux paths of its install_wsl_roots and install_wsl_helpers entries.
	Distro, Root, Helper string
	// Exe and User are runtime_wsl_exe and runtime_wsl_user.
	Exe, User string
	// Env is every call's environment (runtime.WSLHelperEnv): nothing is
	// carried into the distro.
	Env []string
	// Run runs the wsl.exe calls (runtime.ExecWSLStreamRunner).
	Run WSLRunner

	mu      sync.Mutex
	checked bool
	status  HelperStatus
	// lastRunning is the status of the last check that reached the running
	// distro ("" before the first, and once the distro is gone); platform,
	// total and free are what that check (or an earlier ok one) learnt.
	lastRunning HelperStatus
	platform    string
	total       *uint64
	free        *uint64
}

// HelperError is a helper's failure answer, {"ok":false,"code","message"}.
// Call returns it wrapped in an *Error with the same code, so a job reports
// the helper's code exactly as the native agent reports its own.
type HelperError struct {
	Command string
	Code    string
	Message string
}

func (e *HelperError) Error() string {
	return "install: WSL helper " + e.Command + " failed: " + e.Code + ": " + e.Message
}

// errHelperNoAnswer marks a call that produced no helper answer (wrapped in
// an *Error with CodeWSLHelperUnavailable).
var errHelperNoAnswer = errors.New("the WSL install helper gave no answer")

// Target is the install block row of the target: wsl:<distro>, the helper
// status of the last check (unavailable before the first), last_status (the
// status of the last check that reached the running distro), and the
// platform and statfs values of the last ok check. Platform and space are
// kept while the distro is stopped, while statfs fails and while a check of
// the running distro is unavailable; a running check that finds the helper
// missing or of another version, or a distro that no longer exists, clears
// them.
func (t *WSLTarget) Target() sample.InstallTarget {
	t.mu.Lock()
	defer t.mu.Unlock()
	row := sample.InstallTarget{Target: "wsl:" + t.Distro, Platform: t.platform, Helper: string(HelperUnavailable), LastStatus: string(t.lastRunning)}
	if t.checked {
		row.Helper = string(t.status)
	}
	if t.total != nil && t.free != nil {
		total, free := *t.total, *t.free
		row.TotalBytes, row.FreeBytes = &total, &free
	}
	return row
}

// Status checks the helper and records the result (Target). It never starts
// a stopped distro: it asks wsl.exe --list --running first and addresses the
// distro (version, then statfs of the root) only when it is listed.
func (t *WSLTarget) Status(ctx context.Context) HelperStatus {
	r := t.check(ctx)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.checked, t.status = true, r.status
	switch {
	case r.gone:
		t.lastRunning, t.platform, t.total, t.free = "", "", nil, nil
	case r.reached:
		t.lastRunning = r.status
		if r.status == HelperMissing || r.status == HelperVersionMismatch {
			t.platform, t.total, t.free = "", nil, nil
		}
	}
	if r.ver != nil {
		t.platform = r.ver.Platform
	}
	if r.space != nil {
		total, free := r.space.Total, r.space.Free
		t.total, t.free = &total, &free
	}
	return r.status
}

// checkResult is one Status check: the status, whether it reached a definite
// answer from the running distro's helper (reached: ok, missing or
// version_mismatch; a transient failure there is not) or found the distro
// does not exist (gone), and what it learnt (nil: nothing new).
type checkResult struct {
	status  HelperStatus
	reached bool
	gone    bool
	ver     *helperVersion
	space   *helperStatfs
}

// helperVersion is the version answer.
type helperVersion struct {
	Protocol int    `json:"protocol"`
	Platform string `json:"platform"`
}

// helperStatfs is the statfs answer.
type helperStatfs struct {
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

// check is one Status check. A distro that is not running is looked up in
// the installed list (wsl.exe --list --quiet, which starts nothing either):
// one that does not exist (a mistyped name) is unavailable, not stopped.
//
// A failing running list (wsl.exe --list --running --quiet may exit
// non-zero when nothing runs) is read as "not running": the installed list
// decides, so a listed distro reports stopped and is never addressed, which
// would boot it. A distro that does run meanwhile then shows stopped until
// the next check; a copy to it still runs.
func (t *WSLTarget) check(ctx context.Context) checkResult {
	if t.usable() != nil {
		return checkResult{status: HelperUnavailable}
	}
	running, err := t.listed(ctx, wslentry.RunningArgs())
	if err != nil {
		running = false
	}
	if !running {
		exists, err := t.listed(ctx, wslentry.ListArgs())
		switch {
		case err != nil:
			return checkResult{status: HelperUnavailable}
		case !exists:
			return checkResult{status: HelperUnavailable, gone: true}
		}
		return checkResult{status: HelperStopped}
	}
	var ver helperVersion
	cctx, cancel := context.WithTimeout(ctx, wslStatusCallTimeout)
	err = t.call(cctx, "version", false, nil, nil, &ver)
	cancel()
	switch {
	case err != nil && helperMissing(err):
		return checkResult{status: HelperMissing, reached: true}
	case err != nil:
		// Not a definite outcome (a timeout, a cancel at shutdown, a
		// garbled answer): the previous last_status stays.
		return checkResult{status: HelperUnavailable}
	case ver.Protocol != HelperProtocol:
		return checkResult{status: HelperVersionMismatch, reached: true}
	}
	r := checkResult{status: HelperOK, reached: true, ver: &ver}
	var space helperStatfs
	cctx, cancel = context.WithTimeout(ctx, wslStatusCallTimeout)
	err = t.call(cctx, "statfs", true, nil, nil, &space)
	cancel()
	if err == nil {
		r.space = &space
	}
	return r
}

// Running reports whether the distro is in wsl.exe --list --running, a call
// that addresses no distro and so never starts a stopped one. A failing list,
// or a target that may not call into its distro at all, counts as not
// running.
func (t *WSLTarget) Running(ctx context.Context) bool {
	if t.usable() != nil {
		return false
	}
	running, err := t.listed(ctx, wslentry.RunningArgs())
	return err == nil && running
}

// Features is the "features" list of the helper's version answer (nil for a
// helper that lists none). It addresses the distro, so ask it only of a
// running one (Running). An error means no answer.
func (t *WSLTarget) Features(ctx context.Context) ([]string, error) {
	var ver struct {
		Features []string `json:"features"`
	}
	if err := t.call(ctx, "version", false, nil, nil, &ver); err != nil {
		return nil, err
	}
	return ver.Features, nil
}

// MirrorConfigAnswer is the helper's mirror-config answer: the states of the
// files it handled, the names of those that failed, and mirror-setup's state
// in the distro (JSON null without one).
type MirrorConfigAnswer struct {
	Files  []clientcfg.FileStatus `json:"files"`
	Failed []string               `json:"failed"`
	Setup  json.RawMessage        `json:"setup"`
}

// MirrorConfig runs `install-helper mirror-config` with header (marshalled
// and framed like every Call header). A failure answer that carries the
// answer fields -- copy.io_failed when a file failed: Files are the files
// that succeeded, Failed the others, Setup as on success -- is returned
// together with its error (Call decodes a failure answer too); a call
// without a helper answer returns a zero answer with the error. It
// addresses the distro, so ask it only of a running one.
func (t *WSLTarget) MirrorConfig(ctx context.Context, header any) (MirrorConfigAnswer, error) {
	var ans MirrorConfigAnswer
	err := t.Call(ctx, "mirror-config", nil, header, nil, &ans)
	return ans, err
}

// listed reports whether the distro is in the wsl.exe list args asks for
// (the running or the installed distros), a call that addresses no distro.
func (t *WSLTarget) listed(ctx context.Context, args []string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, wslStatusCallTimeout)
	defer cancel()
	out, err := t.Run(ctx, t.Exe, args, t.Env, nil, WSLAnswerMax)
	if err != nil {
		return false, err
	}
	return wslentry.ParseRunning(out)[strings.ToLower(t.Distro)], nil
}

// helperMissing reports whether a version call failed because there is no
// helper at the configured path: exit status 127 (command not found), or the
// exec failure wsl.exe --exec prints for a missing file. The helper's own
// version never fails, so this text can only be the exec's.
func helperMissing(err error) bool {
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) && ee.ExitCode() == 127 {
		return true
	}
	return strings.Contains(err.Error(), "No such file or directory")
}

// Call runs `install-helper <cmd> --root <Root> <args...>` in the distro (it
// may start the VM) and decodes the answer into out (nil: not decoded).
//
//   - The root is always the configured one: args must not carry --root.
//     version takes no root and is Status's; Call adds --root to every
//     command.
//   - header non-nil is marshalled and framed (4-byte big-endian length,
//     then the JSON, at most HelperHeaderMax) as the start of stdin, followed
//     by payload (non-nil) until its EOF; stdin is then closed. Without a
//     header stdin stays open until the helper exits or ctx ends -- run-script
//     reads any EOF as a cancel. A payload without a header is refused. A
//     header over HelperHeaderMax is install.snapshot_too_large for verify
//     and remove (their entries are a package's tree) and copy.invalid_job
//     for every other command, refused before any call.
//   - A payload read error is copy.io_failed, whatever the helper answered
//     (it saw stdin end early). Call returns only once the runner stopped
//     reading payload (runtime.ExecWSLStreamRunner joins its copy), so the
//     caller may then close or reuse it.
//   - The stdout bound is WSLAnswerMax, HelperHeaderMax for verify and
//     seal-snapshot.
//   - A helper failure answer is decoded into out too (run-script's exit and
//     log) and returned as an *Error with the helper's code wrapping a
//     *HelperError. A call without a helper answer is an *Error with
//     CodeWSLHelperUnavailable. When ctx ends the runner closes stdin, then
//     kills wsl.exe after its grace, and Call's error wraps ctx.Err().
func (t *WSLTarget) Call(ctx context.Context, cmd string, args []string, header any, payload io.Reader, out any) error {
	if err := t.checkCallArgs(cmd, args); err != nil {
		return err
	}
	src := &payloadReader{r: payload}
	stdin, err := wslCallStdin(cmd, header, payload, src)
	if err != nil {
		return err
	}
	err = t.call(ctx, cmd, true, args, stdin, out)
	reading, readErr := src.detach()
	var stuck interface{ StdinStuck() bool }
	switch {
	case ctx.Err() != nil:
		return err
	case errors.As(err, &stuck) && stuck.StdinStuck(), reading:
		// The runner gave up waiting for the payload reader: the local
		// payload is the problem, not the helper.
		return &Error{Code: CodeIOFailed, Err: fmt.Errorf("the WSL helper %s payload reader did not return", cmd)}
	case readErr != nil:
		return &Error{Code: CodeIOFailed, Err: fmt.Errorf("reading the WSL helper %s payload: %w", cmd, readErr)}
	}
	return err
}

// checkCallArgs refuses a --root in args (the root is always the configured
// one) and a configured root that is not a clean absolute Linux path other
// than /.
func (t *WSLTarget) checkCallArgs(cmd string, args []string) error {
	for _, a := range args {
		if a == "--root" || a == "-root" || strings.HasPrefix(a, "--root=") || strings.HasPrefix(a, "-root=") {
			return fmt.Errorf("install: WSL helper %s: the root is the configured one, never an argument", cmd)
		}
	}
	if !LinuxCanonicalAbs(t.Root) || t.Root == "/" {
		return fmt.Errorf("install: WSL helper %s: the configured root is not a clean absolute Linux path other than /", cmd)
	}
	return nil
}

// wslCallStdin builds Call's stdin: header non-nil is framed (4-byte
// big-endian length, then the JSON) and followed by src when payload is
// non-nil; without a header stdin is nil, and a payload without a header is
// refused. A header over wslHeaderMax is install.snapshot_too_large for
// verify and remove, copy.invalid_job for every other command.
func wslCallStdin(cmd string, header any, payload io.Reader, src *payloadReader) (io.Reader, error) {
	if header == nil {
		if payload != nil {
			return nil, fmt.Errorf("install: WSL helper %s: a payload needs a header", cmd)
		}
		return nil, nil
	}
	raw, err := json.Marshal(header)
	if err != nil {
		return nil, fmt.Errorf("install: WSL helper %s header: %w", cmd, err)
	}
	if len(raw) > wslHeaderMax {
		code := CodeInvalidJob
		if cmd == "verify" || cmd == "remove" {
			code = CodeSnapshotTooLarge
		}
		return nil, &Error{Code: code, Err: fmt.Errorf("WSL helper %s header is %d bytes", cmd, len(raw))}
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(raw))) //nolint:gosec // bounded by HelperHeaderMax above
	readers := []io.Reader{bytes.NewReader(frame), bytes.NewReader(raw)}
	if payload != nil {
		readers = append(readers, src)
	}
	return io.MultiReader(readers...), nil
}

// wslHeaderMax is HelperHeaderMax, a variable so a test can lower it.
var wslHeaderMax = HelperHeaderMax

// errPayloadDetached is what a payload read returns once Call has returned.
var errPayloadDetached = errors.New("install: the WSL helper call has ended")

// payloadReader passes a payload through and keeps its first read error
// other than io.EOF. Its state is guarded by mu, because a runner that gave
// up waiting for a blocked read (runtime.ErrWSLStdinStuck) leaves that read
// running past the call: detach ends the reader for later reads and reports
// whether one is still inside the payload.
type payloadReader struct {
	r        io.Reader
	mu       sync.Mutex
	err      error
	reading  bool
	detached bool
}

func (p *payloadReader) Read(b []byte) (int, error) {
	p.mu.Lock()
	if p.detached {
		p.mu.Unlock()
		return 0, errPayloadDetached
	}
	p.reading = true
	p.mu.Unlock()
	n, err := p.r.Read(b)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reading = false
	if err != nil && !errors.Is(err, io.EOF) && p.err == nil {
		p.err = err
	}
	return n, err
}

// detach ends the payload for every later read and returns whether a read is
// still in progress and the first read error so far.
func (p *payloadReader) detach() (reading bool, readErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.detached = true
	return p.reading, p.err
}

// usable refuses a target that may not call into its distro at all.
func (t *WSLTarget) usable() error {
	switch {
	case t.Run == nil || t.Exe == "":
		return &Error{Code: CodeWSLHelperUnavailable, Err: errors.New("runtime_wsl_exe is not configured")}
	case wslentry.UserRefused(t.User):
		return &Error{Code: CodeWSLHelperUnavailable, Err: errors.New("no non-root WSL user is configured (runtime_wsl_user)")}
	}
	return nil
}

// call runs one helper command through wsl.exe -d <distro> -u <user> --cd /
// --exec <helper> install-helper <cmd> [--root <root>] <args...> and decodes
// its answer (see Call).
func (t *WSLTarget) call(ctx context.Context, cmd string, withRoot bool, args []string, stdin io.Reader, out any) error {
	if err := t.usable(); err != nil {
		return err
	}
	command := []string{t.Helper, "install-helper", cmd}
	if withRoot {
		command = append(command, "--root", t.Root)
	}
	command = append(command, args...)
	stdoutMax := int64(WSLAnswerMax)
	if cmd == "verify" || cmd == "seal-snapshot" {
		stdoutMax = HelperHeaderMax
	}
	raw, runErr := t.Run(ctx, t.Exe, wslentry.HelperArgs(t.User, t.Distro, command...), t.Env, stdin, stdoutMax)
	env, ansErr := parseHelperAnswer(raw)
	if ansErr == nil && out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			ansErr = err
		}
	}
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("install: WSL helper %s: %w", cmd, ctx.Err())
	case ansErr != nil:
		detail := ansErr
		if runErr != nil {
			detail = runErr
		}
		return &Error{Code: CodeWSLHelperUnavailable, Err: fmt.Errorf("%w (%s): %w", errHelperNoAnswer, cmd, detail)}
	case !env.OK && !validHelperCode(env.Code):
		return &Error{Code: CodeWSLHelperUnavailable, Err: fmt.Errorf("%w (%s): a failure answer with a malformed code", errHelperNoAnswer, cmd)}
	case !env.OK:
		return &Error{Code: env.Code, Err: &HelperError{Command: cmd, Code: env.Code, Message: env.Message}}
	}
	return nil
}

// helperCodeRE is the shape of every agent error code: dotted lowercase
// segments (copy.io_failed, archive.listing_mismatch, helper.bad_path).
var helperCodeRE = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

// validHelperCode reports whether a helper's failure code has the shape of an
// agent code and at most 64 bytes; anything else never becomes a job's code.
func validHelperCode(code string) bool {
	return len(code) <= 64 && helperCodeRE.MatchString(code)
}

// helperEnvelope is the part of every answer Call reads itself.
type helperEnvelope struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// parseHelperAnswer reads stdout as exactly one JSON object with a boolean ok
// (whitespace around it allowed); a failure answer must name a code.
func parseHelperAnswer(raw []byte) (helperEnvelope, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return helperEnvelope{}, errors.New("stdout is not one JSON object")
	}
	okRaw, has := fields["ok"]
	var env helperEnvelope
	if !has || json.Unmarshal(okRaw, &env.OK) != nil {
		return helperEnvelope{}, errors.New("the answer has no boolean ok")
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return helperEnvelope{}, err
	}
	if !env.OK && env.Code == "" {
		return helperEnvelope{}, errors.New("a failure answer without a code")
	}
	return env, nil
}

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
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wslentry"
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
// it. Only an ok target is offered copies.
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
	// gave no answer, no non-root runtime_wsl_user), or was never made.
	HelperUnavailable HelperStatus = "unavailable"
	// HelperStopped: the distro is not running; nothing addressed it.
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
// (RefreshWSLTargets). A check of a stopped distro is one wsl.exe --list
// --running call, which never starts the VM.
const WSLStatusInterval = time.Minute

// wslStatusCallTimeout bounds each wsl.exe call of a Status check (the
// running list, version, statfs), like the runtime's helper calls.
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

	mu       sync.Mutex
	checked  bool
	status   HelperStatus
	platform string
	total    *uint64
	free     *uint64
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

// Target is the install block row of the target: wsl:<distro>, the platform
// of the last version answer, the helper status of the last check
// (unavailable before the first) and the last statfs values (absent before
// the first; kept while the distro is stopped or statfs fails).
func (t *WSLTarget) Target() sample.InstallTarget {
	t.mu.Lock()
	defer t.mu.Unlock()
	row := sample.InstallTarget{Target: "wsl:" + t.Distro, Platform: t.platform, Helper: string(HelperUnavailable)}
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
	st, ver, space := t.check(ctx)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.checked, t.status = true, st
	if ver != nil {
		t.platform = ver.Platform
	}
	if space != nil {
		total, free := space.Total, space.Free
		t.total, t.free = &total, &free
	}
	return st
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

// check is one Status check; ver and space are nil where nothing new was
// learnt.
func (t *WSLTarget) check(ctx context.Context) (HelperStatus, *helperVersion, *helperStatfs) {
	if t.usable() != nil {
		return HelperUnavailable, nil, nil
	}
	running, err := t.running(ctx)
	if err != nil {
		return HelperUnavailable, nil, nil
	}
	if !running {
		return HelperStopped, nil, nil
	}
	var ver helperVersion
	cctx, cancel := context.WithTimeout(ctx, wslStatusCallTimeout)
	err = t.call(cctx, "version", false, nil, nil, &ver)
	cancel()
	switch {
	case err != nil && helperMissing(err):
		return HelperMissing, nil, nil
	case err != nil:
		return HelperUnavailable, nil, nil
	case ver.Protocol != HelperProtocol:
		return HelperVersionMismatch, nil, nil
	}
	var space helperStatfs
	cctx, cancel = context.WithTimeout(ctx, wslStatusCallTimeout)
	err = t.call(cctx, "statfs", true, nil, nil, &space)
	cancel()
	if err != nil {
		return HelperOK, &ver, nil
	}
	return HelperOK, &ver, &space
}

// running reports whether the distro is in wsl.exe's running list, a call
// that addresses no distro.
func (t *WSLTarget) running(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, wslStatusCallTimeout)
	defer cancel()
	out, err := t.Run(ctx, t.Exe, wslentry.RunningArgs(), t.Env, nil, WSLAnswerMax)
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
//     reads any EOF as a cancel. A payload without a header is refused.
//   - The stdout bound is WSLAnswerMax, HelperHeaderMax for verify and
//     seal-snapshot.
//   - A helper failure answer is decoded into out too (run-script's exit and
//     log) and returned as an *Error with the helper's code wrapping a
//     *HelperError. A call without a helper answer is an *Error with
//     CodeWSLHelperUnavailable. When ctx ends the runner closes stdin, then
//     kills wsl.exe after its grace, and Call's error wraps ctx.Err().
func (t *WSLTarget) Call(ctx context.Context, cmd string, args []string, header any, payload io.Reader, out any) error {
	for _, a := range args {
		if a == "--root" || a == "-root" || strings.HasPrefix(a, "--root=") || strings.HasPrefix(a, "-root=") {
			return fmt.Errorf("install: WSL helper %s: the root is the configured one, never an argument", cmd)
		}
	}
	if !LinuxCanonicalAbs(t.Root) || t.Root == "/" {
		return fmt.Errorf("install: WSL helper %s: the configured root is not a clean absolute Linux path other than /", cmd)
	}
	var stdin io.Reader
	switch {
	case header != nil:
		raw, err := json.Marshal(header)
		if err != nil {
			return fmt.Errorf("install: WSL helper %s header: %w", cmd, err)
		}
		if len(raw) > HelperHeaderMax {
			return &Error{Code: CodeSnapshotTooLarge, Err: fmt.Errorf("WSL helper %s header is %d bytes", cmd, len(raw))}
		}
		frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(raw)), uint32(len(raw))) //nolint:gosec // bounded by HelperHeaderMax above
		stdin = bytes.NewReader(append(frame, raw...))
		if payload != nil {
			stdin = io.MultiReader(stdin, payload)
		}
	case payload != nil:
		return fmt.Errorf("install: WSL helper %s: a payload needs a header", cmd)
	}
	return t.call(ctx, cmd, true, args, stdin, out)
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
	case !env.OK:
		return &Error{Code: env.Code, Err: &HelperError{Command: cmd, Code: env.Code, Message: env.Message}}
	}
	return nil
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

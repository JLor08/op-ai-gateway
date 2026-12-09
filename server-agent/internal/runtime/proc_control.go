// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"op-ai-server-agent/internal/wslentry"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// procControl is how the owner signals one generation's process: terminate is
// the graceful stop (terminateNow), kill the escalation once the kill grace has
// run out (handleKillGraceExpired). Every runningProc carries the control its
// launch calls for, so neither call site has to ask what kind of process it
// holds, and the generation-identity guards around both stay exactly as they
// are.
type procControl interface {
	terminate() error
	kill() error
}

// procCloser is a procControl that holds an OS resource for its generation's
// lifetime -- the Windows job object of a process_tree "job" spec (#424).
// waitForExit calls close once the process is reaped; close must be safe to
// call more than once and concurrently with terminate and kill, which then do
// nothing.
type procCloser interface {
	close() error
}

// procTreeLister is a procControl whose generation is a process tree the
// agent can enumerate -- the Windows job object of a process_tree "job" spec
// (#424). startProcess registers it through ManagerOptions.ProcessTrees (the
// collector's registry), so the RAM and VRAM measurers charge every process in
// the tree to the generation's root; waitForExit unregisters it at the reap. pids must be
// safe to call concurrently with close and after it (it then lists nothing).
type procTreeLister interface {
	pids() []int
}

// nativeControl signals the process group the agent exec'd itself, on the
// owner goroutine: exactly what terminateNow and handleKillGraceExpired did
// before a second kind of process existed.
type nativeControl struct{ cmd *exec.Cmd }

func (c nativeControl) terminate() error { return terminateGroup(c.cmd) }
func (c nativeControl) kill() error      { return killGroup(c.cmd) }

// wslHelperTimeout bounds every agent-owned helper call into a distro (the UID
// lookup, a scope signal, the orphan sweep's listing and kills). Each is one
// wsl.exe process, which can take seconds when the call has to start the VM,
// and none may hang a stop or the manager's Close.
const wslHelperTimeout = 10 * time.Second

// wslHelperDetailMax bounds the stderr text a failed helper call carries into
// its error, which ends up in a log line or a last_error.
const wslHelperDetailMax = 512

// wslRunner runs one helper call: wsl.exe with args and env, returning its
// stdout. A non-zero exit is an error carrying the call's own error text. A
// field (ManagerOptions.WSLRunner) so a test can see or fail individual calls.
type wslRunner func(ctx context.Context, exe string, args, env []string) ([]byte, error)

// execWSLRunner is the production wslRunner.
func execWSLRunner(ctx context.Context, exe string, args, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // exe is the operator's runtime_wsl_exe; args are built by the agent
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A wsl.exe killed at the deadline can leave its relay holding the pipes;
	// the call must not wait on them past the deadline it was given.
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			// wsl.exe prints its own errors to stdout, not stderr.
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			return stdout.Bytes(), err
		}
		return stdout.Bytes(), fmt.Errorf("%w: %s", err, clipText(detail, wslHelperDetailMax))
	}
	return stdout.Bytes(), nil
}

// WSLStreamStdoutMax is a streaming helper call's default stdout bound: an
// answer of the install helper is one JSON object, and every one but verify's
// and seal-snapshot's is small. Those two carry a StatKey per file (up to
// 200,000) and take a larger bound per call (the stdoutMax argument).
const WSLStreamStdoutMax = 1 << 20

// wslStreamStderrMax is how much of a streaming call's stderr is kept for its
// error text; the rest is dropped (the install helper never writes stderr;
// wsl.exe's own errors go to stdout).
const wslStreamStderrMax = 4 << 10

// ErrWSLStdoutTooLarge is a streaming call whose stdout outgrew its bound: the
// process is killed and nothing it printed is returned, so a truncated
// answer is never parsed.
var ErrWSLStdoutTooLarge = errors.New("runtime: the wsl.exe call printed more than its stdout bound")

// ErrWSLStdinRead is a streaming call whose stdin reader failed: the process
// saw its stdin close early, so whatever it answered is not the call's
// result. The error wraps the reader's.
var ErrWSLStdinRead = errors.New("runtime: reading the wsl.exe call's stdin failed")

// ErrWSLStdinStuck is a streaming call whose stdin reader had not returned
// wslStreamStdinJoin after the process ended: the copy goroutine may still
// be reading it, so the caller must not reuse or close it yet. It reports
// StdinStuck() true, so a caller that cannot import this package (the WSL
// install targets) recognises it with errors.As.
var ErrWSLStdinStuck error = stdinStuckError{}

// stdinStuckError is ErrWSLStdinStuck's type.
type stdinStuckError struct{}

func (stdinStuckError) Error() string {
	return "runtime: the wsl.exe call's stdin reader did not return"
}
func (stdinStuckError) StdinStuck() bool { return true }

// wslStreamStdinJoin bounds how long a streaming call waits for its stdin
// copy after the process ended. The pipe is closed by then, so only a
// reader that blocks in Read keeps it; a file or a pipe returns at once.
var wslStreamStdinJoin = 5 * time.Second

// readErrRecorder passes Read through and keeps its first error other than
// io.EOF. Its err is read only once the copy goroutine finished (the join);
// the ErrWSLStdinStuck return leaves before it, so a read still running
// then never races that read.
type readErrRecorder struct {
	r   io.Reader
	err error
}

func (rr *readErrRecorder) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && rr.err == nil {
		rr.err = err
	}
	return n, err
}

// wslStreamCancelGrace is how long a cancelled streaming call waits, after it
// closed the process's stdin, before it kills wsl.exe. Killing wsl.exe sends
// the Linux process no signal (ARM 3.8), so the install helper treats EOF on
// its stdin as the cancel: run-script then sends SIGTERM to the script's
// process group, SIGKILL 5 s later, and drains the log for at most 2 s, so
// 10 s covers its whole cancel path. A variable so a test can shorten it.
var wslStreamCancelGrace = 10 * time.Second

// wslStreamRunner runs one streaming call into a distro: wsl.exe with args and
// env, stdin fed from the given reader, stdout returned. It has no fixed
// timeout -- ctx bounds it -- and its stdout is bounded per call (stdoutMax,
// <= 0 meaning WSLStreamStdoutMax). ExecWSLStreamRunner is the production one;
// the WSL install targets take it as their runner.
type wslStreamRunner func(ctx context.Context, exe string, args, env []string, stdin io.Reader, stdoutMax int64) ([]byte, error)

var _ wslStreamRunner = ExecWSLStreamRunner

// ExecWSLStreamRunner is the production wslStreamRunner.
//
//   - stdin: a non-nil reader is copied into the process's stdin, which is
//     closed at the reader's EOF. A nil reader leaves stdin open until the
//     process exits or the call is cancelled: the install helper's run-script
//     reads any EOF as a cancel. The copy runs on its own goroutine, which
//     the call joins before it returns, waiting at most wslStreamStdinJoin
//     after the process ended (the reader may then still be in use:
//     ErrWSLStdinStuck). A read error of the reader closes stdin and is the
//     call's error (ErrWSLStdinRead, wrapping it), whatever the process
//     answered; a write error (the process exited or stopped reading) is not
//     an error of its own.
//   - stdout: more than stdoutMax bytes is ErrWSLStdoutTooLarge, the process
//     is killed and no bytes are returned. stderr is kept up to 4 KiB for the
//     error text.
//   - exit: a non-zero exit returns stdout (the helper's failure answer is
//     there) with an error wrapping the *exec.ExitError and the error text
//     (stderr, else stdout, as execWSLRunner).
//   - cancel: when ctx ends, stdin is closed first, and wsl.exe is killed
//     wslStreamCancelGrace later if it is still running; the error then wraps
//     ctx.Err(), with whatever stdout the process printed.
func ExecWSLStreamRunner(ctx context.Context, exe string, args, env []string, stdin io.Reader, stdoutMax int64) ([]byte, error) {
	if stdoutMax <= 0 {
		stdoutMax = WSLStreamStdoutMax
	}
	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // exe is the operator's runtime_wsl_exe; args are built by the agent
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout := &boundedBuffer{max: stdoutMax}
	stdout.overflow = func() { _ = cmd.Process.Kill() }
	stderr := &boundedBuffer{max: wslStreamStderrMax, drop: true}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// The cancel closes stdin, never kills: WaitDelay kills wsl.exe if it is
	// still running a grace period later (and closes the pipes a relay may
	// still hold once it exited).
	cmd.Cancel = func() error { return in.Close() }
	cmd.WaitDelay = wslStreamCancelGrace
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var copied chan struct{}
	src := &readErrRecorder{r: stdin}
	if stdin != nil {
		copied = make(chan struct{})
		go func() {
			defer close(copied)
			_, _ = io.Copy(in, src) // a write error: the process is gone or stopped reading
			_ = in.Close()
		}()
	}
	err = cmd.Wait()
	if copied != nil {
		select {
		case <-copied:
		case <-time.After(wslStreamStdinJoin):
			return stdout.Bytes(), ErrWSLStdinStuck
		}
	}
	switch {
	case stdout.overflowed:
		return nil, ErrWSLStdoutTooLarge
	case ctx.Err() != nil:
		return stdout.Bytes(), fmt.Errorf("runtime: wsl.exe call cancelled: %w", ctx.Err())
	case src.err != nil:
		return stdout.Bytes(), fmt.Errorf("%w: %w", ErrWSLStdinRead, src.err)
	case err == nil, errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success():
		return stdout.Bytes(), nil
	}
	detail := strings.TrimSpace(stderr.String())
	if detail == "" {
		detail = strings.TrimSpace(stdout.String())
	}
	if detail == "" {
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), fmt.Errorf("%w: %s", err, clipText(detail, wslHelperDetailMax))
}

// boundedBuffer holds at most max bytes. Past that a dropping one keeps its
// first max bytes and discards the rest; any other marks itself overflowed,
// calls overflow once and fails the write. It is written by one goroutine
// (exec's copy) and read after Wait. It wraps the buffer rather than
// embedding it: an embedded bytes.Buffer's ReadFrom would let io.Copy bypass
// Write and the bound with it.
type boundedBuffer struct {
	buf        bytes.Buffer
	max        int64
	drop       bool
	overflow   func()
	overflowed bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	room := b.max - int64(b.buf.Len())
	if int64(len(p)) <= room {
		return b.buf.Write(p)
	}
	if b.drop {
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	if !b.overflowed {
		b.overflowed = true
		if b.overflow != nil {
			b.overflow()
		}
	}
	return 0, ErrWSLStdoutTooLarge
}

// Bytes returns what the buffer holds.
func (b *boundedBuffer) Bytes() []byte { return b.buf.Bytes() }

// String returns what the buffer holds as a string.
func (b *boundedBuffer) String() string { return b.buf.String() }

// clipText cuts s to at most n bytes without splitting a rune.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "..."
}

// WSLUserRefused reports whether user may not run anything in a distro
// (wslentry.UserRefused): empty, root by name, or root by UID ("0", "00",
// ...). The one rule permitWSL and every helper call share, so no
// gateway-chosen argv or env and no agent call ever reaches a root process.
func WSLUserRefused(user string) bool { return wslentry.UserRefused(user) }

// WSLHelperArgs is the wsl.exe argv of a helper call (wslentry.HelperArgs):
// the distro, always the configured user, "/" as the working directory, and
// the command through --exec, never a shell.
func WSLHelperArgs(user, distro string, command ...string) []string {
	return wslentry.HelperArgs(user, distro, command...)
}

// WSLHelperEnv is the environment of a helper call that talks to no systemd
// manager (wslHelperEnv without a UID): the agent's base variables and
// WSL_UTF8, nothing carried across into the distro. The WSL install targets
// call the install helper with it.
func WSLHelperEnv(getenv func(string) string) []string { return wslHelperEnv(getenv, -1) }

// wslHelperEnv is the environment of a helper call: the agent's base variables
// (wsl.exe needs SYSTEMROOT and its siblings to run at all), WSL_UTF8 so the
// error text wsl.exe prints is readable in a log line, and -- for a call that
// talks to the user's systemd manager, uid >= 0 -- XDG_RUNTIME_DIR, the only
// variable WSLENV carries across, so systemctl --user finds the bus at
// /run/user/<uid>. The UID lookup itself (uid < 0) carries nothing across.
func wslHelperEnv(getenv func(string) string, uid int) []string {
	env := make([]string, 0, len(baseEnvNames)+3)
	for _, name := range baseEnvNames {
		if v := getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	env = append(env, "WSL_UTF8=1")
	if uid >= 0 {
		env = append(env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(uid), "WSLENV=XDG_RUNTIME_DIR/u")
	}
	return env
}

// runWSLHelper runs one helper call into distro, bounded by wslHelperTimeout.
// It refuses a root user itself rather than trusting every caller to have
// checked: every helper call goes through here (the workload launch is not a
// helper call, and the binary inventory's own probes build the same argv with
// WSLHelperArgs and refuse root through wslProbeConfig.usable()).
func runWSLHelper(run wslRunner, pol WSLPolicy, distro string, env []string, command ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wslHelperTimeout)
	defer cancel()
	return runWSLHelperCtx(ctx, run, pol, distro, env, command...)
}

// runWSLHelperCtx is runWSLHelper under a deadline the caller sets: the RAM
// sampler shares one, shorter, across a beat's calls (sampleWSL).
func runWSLHelperCtx(ctx context.Context, run wslRunner, pol WSLPolicy, distro string, env []string, command ...string) ([]byte, error) {
	if WSLUserRefused(pol.User) {
		return nil, fmt.Errorf("runtime: no non-root WSL user is configured (runtime_wsl_user)")
	}
	return run(ctx, pol.Exe, WSLHelperArgs(pol.User, distro, command...), env)
}

// wslUIDFailureMessage is the last_error of a wsl start whose UID lookup
// failed. It names the setting, not the distro or the user: the detail (which
// distro, what id -u or wsl.exe printed) goes to the agent's own log
// (handleWSLUIDResolved), where the operator who owns both reads it.
const wslUIDFailureMessage = "runtime: could not resolve the uid of runtime_wsl_user in the WSL distro; see the agent log"

// lookupWSLUID asks distro for the configured user's UID (id -u), which names
// the user manager's bus (/run/user/<uid>) that the launch and every scope
// call need. It is a wsl.exe call bounded by wslHelperTimeout and runs off the
// owner (requestWSLUID). A user whose UID is 0 is refused like root by name:
// wsl.exe -u would run the workload, and the gateway-chosen environment it
// carries, as root.
func lookupWSLUID(run wslRunner, pol WSLPolicy, getenv func(string) string, distro string) (int, error) {
	out, err := runWSLHelper(run, pol, distro, wslHelperEnv(getenv, -1), "id", "-u")
	if err != nil {
		return 0, fmt.Errorf("runtime: could not look up the UID of the WSL user (runtime_wsl_user) in distro %q: %w", distro, err)
	}
	text := strings.TrimSpace(string(out))
	uid, err := strconv.Atoi(text)
	if err != nil || uid < 0 {
		return 0, fmt.Errorf("runtime: the WSL user (runtime_wsl_user) has no numeric UID in distro %q (id -u printed %q)", distro, clipText(text, 64))
	}
	if uid == 0 {
		return 0, fmt.Errorf("runtime: the WSL user (runtime_wsl_user) is UID 0 in distro %q; refusing to run anything as root there", distro)
	}
	return uid, nil
}

// requestWSLUID starts the UID lookup for distro off the owner, unless one is
// already running: however many instances wait for one distro, it is asked
// once. The answer comes back as cmdWSLUIDResolved. Owner goroutine only; the
// goroutine is tracked in the manager's WaitGroup, so Close waits for it (at
// most wslHelperTimeout). Once the owner has stopped, the answer is dropped
// (postCmd).
func (o *owner) requestWSLUID(distro string) {
	if o.closing || o.wslUIDInFlight[distro] {
		return
	}
	if o.wslUIDInFlight == nil {
		o.wslUIDInFlight = make(map[string]bool)
	}
	o.wslUIDInFlight[distro] = true
	run, pol, getenv, m := o.wslRunner, o.policy.WSL, o.getenv, o.m
	m.wg.Go(func() {
		uid, err := lookupWSLUID(run, pol, getenv, distro)
		m.postCmd(cmdWSLUIDResolved{distro: distro, uid: uid, err: err})
	})
}

// handleWSLUIDResolved takes a lookup's answer on the owner. An answer is
// cached, starts the distro's orphan sweep if it is still due (with the UID it
// needs, so the sweep asks nothing itself), and re-asks the instances waiting
// for it, through the ordinary admission wake. A failure is logged with its
// detail and fails the start of every instance waiting for that distro, with
// the generic wslUIDFailureMessage: start_failed, then the ordinary crash-loop
// backoff, whose retry asks the distro again (requestWSLUID; failures are
// never cached). A lookup nobody waits for (a document's pre-warm) fails
// silently but for the log.
func (o *owner) handleWSLUIDResolved(c cmdWSLUIDResolved) {
	delete(o.wslUIDInFlight, c.distro)
	if o.closing {
		return
	}
	if c.err != nil {
		slog.Warn("runtime: could not resolve the WSL user's uid", "distro", c.distro, "error", c.err)
		for _, st := range o.specs {
			if !st.waitingOnWSLUID || st.proc != nil || st.spec.WSLDistro() != c.distro {
				continue
			}
			st.waitingOnWSLUID = false
			if !o.wantsUp(st) {
				continue
			}
			o.setState(st, StateStartFailed)
			o.recordFailure(st, wslUIDFailureMessage, 0, "")
			o.failPending(st, ErrStartFailed)
			o.enterBackoff(st)
		}
		return
	}
	if o.wslUIDs == nil {
		o.wslUIDs = make(map[string]int)
	}
	o.wslUIDs[c.distro] = c.uid
	if o.wslSweepDue[c.distro] {
		delete(o.wslSweepDue, c.distro)
		sw := wslSweep{run: o.wslRunner, pol: o.policy.WSL, env: wslHelperEnv(o.getenv, c.uid), nonce: o.wslNonce, done: o.m.done}
		distro := c.distro
		o.m.wg.Go(func() { sw.sweepDistro(distro) })
	}
	o.wakeAdmission(func(st *specState) bool {
		return st.waitingOnWSLUID && st.spec.WSLDistro() == c.distro && wantsWake(st)
	})
}

// installedVerifiedHook, when set (tests only, before the manager is created
// and restored after its Close), is called on the owner as each
// cmdInstalledVerified has been handled.
var installedVerifiedHook func(key string)

// installedVerifyKey is what an installed binary's off-owner verification is
// keyed by (requestInstalledVerify, cmdInstalledVerified): a native spec's
// binary path, verbatim -- the very string Permit checks and the manager
// execs -- and for a WSL spec wsl://<distro><binary> (the install ledger's
// WSL entry-point key), so one distro's entry point is never another's.
func installedVerifyKey(spec Spec) string {
	if spec.IsWSL() {
		return wslentry.Scheme + spec.WSLDistro() + spec.Binary
	}
	return spec.Binary
}

// requestInstalledVerify starts the check of the installed binary key off
// the owner, unless one is already running for it: however many instances
// wait for one binary, it is checked once. The check is the stat-only warm
// check first and, when that finds the hash cache cold, the full
// verification; either success records the result the owner's entry-point
// check reads. The answer comes back as cmdInstalledVerified.
//
// Unlike requestWSLUID's lookup, the goroutine is NOT tracked in the
// manager's WaitGroup: a check is not bounded by a timeout (it reads the
// whole package when the cache is cold) and cannot be cancelled, and Close
// must not wait for it. It touches nothing but the verifier, which is
// safe for concurrent use, and postCmd, which drops the answer once the owner
// has stopped.
//
// A WSL spec's entry point is checked by one VerifyInstalledWSL: it
// reconciles the distro's pending installs and has the install helper verify
// the package in the distro with the cache it keeps (it may start the
// distro, which a start is allowed to do).
func (o *owner) requestInstalledVerify(spec Spec) {
	key := installedVerifyKey(spec)
	v := o.policy.InstalledBinaries
	if o.closing || v == nil || o.installedVerifyInFlight[key] {
		return
	}
	if o.installedVerifyInFlight == nil {
		o.installedVerifyInFlight = make(map[string]bool)
	}
	o.installedVerifyInFlight[key] = true
	m := o.m
	if spec.IsWSL() {
		go checkInstalledWSLOffOwner(m, v, key, spec.WSLDistro(), spec.Binary)
		return
	}
	go checkInstalledNativeOffOwner(m, v, key)
}

// checkInstalledWSLOffOwner is requestInstalledVerify's check of a WSL entry point;
// it runs on its own goroutine, off the owner, and posts the answer.
func checkInstalledWSLOffOwner(m *Manager, v InstalledBinaryVerifier, key, distro, binary string) {
	var installed bool
	var err error
	if !m.closing.Load() {
		installed, err = v.VerifyInstalledWSL(distro, binary)
	}
	if !installed {
		err = nil // not installed (or closing): the next check refuses it as unlisted
	}
	m.postCmd(cmdInstalledVerified{key: key, err: err})
}

// checkInstalledNativeOffOwner is requestInstalledVerify's check of a native
// installed binary (warm check, then the full verification when the cache
// is cold); it runs on its own goroutine, off the owner, and posts the
// answer.
func checkInstalledNativeOffOwner(m *Manager, v InstalledBinaryVerifier, key string) {
	installed, err := v.CheckInstalledBinaryWarm(key)
	if installed && isVerificationCold(err) {
		if m.closing.Load() {
			return // nothing will start any more: skip the full hash
		}
		installed, err = v.VerifyInstalledBinary(key)
	}
	if !installed {
		err = nil // not installed: the next entry-point check refuses it as unlisted
	}
	m.postCmd(cmdInstalledVerified{key: key, err: err})
}

// handleInstalledVerified takes a verification's answer on the owner. A
// failure refuses every instance waiting for that binary, not_permitted with
// the failure class (never a path). Success re-asks them through the
// ordinary admission wake: that ask runs Permit's entry-point check, the
// deleting mark included, in the turn that starts the
// process, so a delete that began during the verification still refuses the
// start. An answer nobody waits for is dropped; the cache it warmed stays.
func (o *owner) handleInstalledVerified(c cmdInstalledVerified) {
	delete(o.installedVerifyInFlight, c.key)
	if hook := installedVerifiedHook; hook != nil {
		defer hook(c.key)
	}
	if o.closing {
		return
	}
	waits := func(st *specState) bool {
		return st.waitingOnVerify && st.proc == nil && installedVerifyKey(st.spec) == c.key
	}
	if c.err != nil {
		o.refuseVerifyWaiters(waits, installedVerifyFailure(c.err).Error())
		return
	}
	o.admitVerifyWaiters(waits)
}

// refuseVerifyWaiters is handleInstalledVerified's failure path (on the
// owner): every instance waits selects stops waiting, and each one still
// wanted up is refused not_permitted with msg.
func (o *owner) refuseVerifyWaiters(waits func(*specState) bool, msg string) {
	for _, st := range o.specs {
		if !waits(st) {
			continue
		}
		st.waitingOnVerify, st.verifyRetried = false, false
		if !o.wantsUp(st) {
			continue
		}
		o.setNotPermitted(st, msg)
	}
}

// admitVerifyWaiters is handleInstalledVerified's success path (on the
// owner): every instance waits selects is marked verified and re-asked
// through the admission wake; one not re-asked has its wait cleared.
func (o *owner) admitVerifyWaiters(waits func(*specState) bool) {
	for _, st := range o.specs {
		if waits(st) {
			st.verifiedOK = true
		}
	}
	o.wakeAdmission(func(st *specState) bool { return waits(st) && wantsWake(st) })
	for _, st := range o.specs {
		if st.verifiedOK {
			// Not re-asked (no longer wanted): its wait is over, and so is
			// the retry it may have spent.
			st.verifiedOK, st.verifyRetried = false, false
		}
	}
}

// wslControl signals a WSL generation from inside its distro, through the
// systemd scope it was launched in (wsl.exe ... --exec systemd-run --user
// --scope --unit=<unit>). Signalling the process the agent exec'd would not do:
// killing wsl.exe sends the workload no signal, it only closes the relay, so
// the workload dies of a SIGHUP it has no handler for -- no clean shutdown --
// and a child that called setsid survives as an orphan.
// `systemctl --user kill --signal=... <unit>.scope` reaches every process in
// the scope's cgroup, setsid'd ones included.
//
// terminate sends SIGTERM to the scope. kill sends SIGKILL to the scope and
// then kills wsl.exe itself as the backstop: should the scope be unreachable
// (no user bus, a unit that never came up), killing wsl.exe still ends the
// generation, and for vLLM it tears the whole tree down (measured in Phase 0).
//
// Each call is a wsl.exe process of its own and may take seconds, so it runs
// on a goroutine tracked in the manager's WaitGroup (wg), never on the owner,
// and Close waits for it. Both methods therefore return nil at once: what a
// signal achieved shows as the generation's exit, exactly as for a native
// process, and a failed call is logged and left to the kill grace's
// escalation (terminate) or to the backstop (kill).
//
// Generation identity: unit names this generation alone (wslUnitName carries
// the agent run's nonce and the generation), so a call that lands late can
// never signal a successor, and cmd is this generation's own wsl.exe. The
// backstop is skipped once the generation has exited (exited is closed by
// waitForExit), so it never signals a pid that may already be recycled -- up
// to the same instant between reaping and close that the native kill accepts.
type wslControl struct {
	run    wslRunner
	pol    WSLPolicy
	distro string
	unit   string
	// env is the helper calls' environment (wslHelperEnv with the UID).
	env []string
	// cmd is the wsl.exe running this generation: the kill's backstop.
	cmd    *exec.Cmd
	wg     *sync.WaitGroup
	exited <-chan struct{}
	specID string
}

func (c wslControl) terminate() error {
	c.wg.Go(func() { c.signalScope("SIGTERM") })
	return nil
}

func (c wslControl) kill() error {
	c.wg.Go(func() {
		c.signalScope("SIGKILL")
		select {
		case <-c.exited:
			return
		default:
		}
		if err := killGroup(c.cmd); err != nil {
			slog.Debug("runtime: killing wsl.exe failed", "spec", c.specID, "error", err)
		}
	})
	return nil
}

func (c wslControl) signalScope(sig string) {
	if _, err := runWSLHelper(c.run, c.pol, c.distro, c.env, "systemctl", systemdUserFlag, "kill", "--signal="+sig, c.unit+".scope"); err != nil {
		slog.Warn("runtime: signalling the WSL scope failed", "spec", c.specID, "distro", c.distro, "unit", c.unit, "signal", sig, "error", err)
	}
}

// newWSLNonce draws a manager's run identity for its unit names (owner.wslNonce):
// 8 hex characters, so two agent runs sharing a distro user can tell their units
// apart. crypto/rand.Read does not fail (it aborts the program instead).
func newWSLNonce() string {
	var b [wslNonceLen / 2]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// wslLaunchFailed reports whether exitCode is wsl.exe's own failure rather than
// the workload's: wsl.exe exits -1 when it could not run the command at all,
// which Windows reports as the unsigned 4294967295. A workload's own exit is
// its WEXITSTATUS, a death by signal the raw signal number -- never either of
// these.
func wslLaunchFailed(exitCode int) bool {
	c := int64(exitCode)
	return c == -1 || c == math.MaxUint32
}

// wslExitMessage is the last_error message of a WSL start that wsl.exe itself
// failed (wslLaunchFailed). wsl.exe's own error text went to its stdout, which
// is the runtime log, so the message points there instead of guessing.
func wslExitMessage(exitCode int) string {
	return fmt.Sprintf("wsl.exe could not run the workload (exit %d); see the runtime log", exitCode)
}

// maybeWarmWSL runs at every applyConfig, when WSL is configured, for the
// distros the document's wsl specs name: each allowed one it has not warmed in
// this manager's lifetime gets its UID lookup started off the owner
// (requestWSLUID) and is marked as due for its orphan sweep, which the
// distro's first UID answer starts (handleWSLUIDResolved).
//
// The lookups are started before the document's specs are admitted, so a wsl
// start in it waits for them rather than asking again, and a later start
// usually finds its UID cached. The sweep exists because a unit outlives its
// agent when the agent dies without stopping it (a crash, a kill, a host-side
// update): its workload still holds the GPU, the RAM and the port inside the
// VM, invisible to this run. Tying it to the UID answer gives it the bus
// address it needs without a lookup of its own, and sweeps a distro that was
// unreachable at first as soon as a later start reaches it.
//
// Only distros a wsl spec names, because a call into a distro starts the WSL
// VM when it is not running: a host whose document runs nothing in WSL must
// not have its VM booted at every agent start, and a distro no spec names has
// nothing of this agent's to sweep unless an earlier run's document named it
// -- the next document that names it again sweeps it then. A distro that no
// wsl:// entry in runtime_allowed_binaries names is never called into: such a
// spec is not permitted anyway. A manager that is never configured never calls into a
// distro.
func (o *owner) maybeWarmWSL(specs []Spec) {
	if o.closing {
		return
	}
	pol := o.policy.WSL
	if pol.Exe == "" || WSLUserRefused(pol.User) {
		return
	}
	for _, spec := range specs {
		distro := spec.WSLDistro()
		// A distro outside the allowlist is never passed to wsl.exe -d, and
		// neither is one a spec could not carry (ParseConfig drops it; this
		// covers a Config handed to Apply directly).
		if distro == "" || o.wslWarmed[distro] || !o.policy.wslDistroAllowed(distro) || !wslentry.ValidDistro(distro) {
			continue
		}
		if o.wslWarmed == nil {
			o.wslWarmed = make(map[string]bool)
		}
		o.wslWarmed[distro] = true
		if o.wslSweepDue == nil {
			o.wslSweepDue = make(map[string]bool)
		}
		o.wslSweepDue[distro] = true
		o.requestWSLUID(distro)
	}
}

// wslSweep is one distro's orphan sweep: its inputs, copied off the owner so
// the sweep's goroutine reads nothing the owner owns. env is the helper
// environment for the distro's UID. done is the manager's: once the owner has
// stopped, the sweep issues no further call, so Close waits for at most the
// one in flight.
//
// It never touches a unit of this run, even one whose spec starts while the
// sweep is listing: every unit this run launches carries this manager's nonce
// (wslUnitName), and the sweep kills only units whose nonce differs.
type wslSweep struct {
	run   wslRunner
	pol   WSLPolicy
	env   []string
	nonce string
	done  <-chan struct{}
}

func (s wslSweep) stopped() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// sweepDistro lists the agent's scopes in distro and SIGKILLs those of another
// run. SIGKILL rather than a graceful stop: an orphan has nobody waiting for
// its answers and no grace to honour, and the point is to give its resources
// back before this run admits anything against them. Every failure is a Warn;
// the sweep never blocks a start.
func (s wslSweep) sweepDistro(distro string) {
	if s.stopped() {
		return
	}
	out, err := runWSLHelper(s.run, s.pol, distro, s.env, "systemctl", systemdUserFlag, "list-units", "--plain", "--no-legend", "--all", "--full", wslUnitPrefix+"*.scope")
	if err != nil {
		slog.Warn("runtime: WSL orphan sweep could not list the agent's units", "distro", distro, "error", err)
		return
	}
	for _, unit := range wslOrphanUnits(out, s.nonce) {
		if s.stopped() {
			return
		}
		if _, err := runWSLHelper(s.run, s.pol, distro, s.env, "systemctl", systemdUserFlag, "kill", "--signal=SIGKILL", unit); err != nil {
			slog.Warn("runtime: WSL orphan sweep could not stop a unit", "distro", distro, "unit", unit, "error", err)
			continue
		}
		slog.Info("runtime: stopped a WSL unit an earlier agent run left behind", "distro", distro, "unit", unit)
	}
}

// wslOrphanUnits picks, from a `systemctl --user list-units --plain
// --no-legend --all --full` listing (UNIT LOAD ACTIVE SUB DESCRIPTION per line;
// --full so no long name is ellipsized), the agent's scopes that belong to
// another run: the name is one wslUnitName could have built
// (parseWSLUnitName), and its nonce differs from nonce. Any other
// opagent-prefixed unit is not the agent's and is never touched. A scope that
// is inactive or failed holds no process any more -- a scope is active for as
// long as one remains -- so it is left alone rather than signalled into an
// error on every agent start.
func wslOrphanUnits(listing []byte, nonce string) []string {
	var out []string
	for _, line := range strings.Split(string(listing), "\n") {
		f := strings.Fields(line)
		// Some systemd versions mark a unit with a leading bullet even in plain
		// output.
		if len(f) > 0 && (f[0] == "●" || f[0] == "*") {
			f = f[1:]
		}
		if len(f) < 3 {
			continue
		}
		unit, active := f[0], f[2]
		name, ok := strings.CutSuffix(unit, ".scope")
		if !ok {
			continue
		}
		unitNonce, _, _, ok := parseWSLUnitName(name)
		if !ok || unitNonce == nonce {
			continue
		}
		if active == "inactive" || active == "failed" {
			continue
		}
		out = append(out, unit)
	}
	return out
}

// errCallTimedOut is callWithin's error for a call that did not return in time.
var errCallTimedOut = errors.New("runtime: call did not return in time")

// callWithin runs f and waits for it at most d: f's own error when it returns
// in time, errCallTimedOut otherwise. The Windows job control's Ctrl-Break
// delivery (#424) runs under it on the owner goroutine, so a console call that
// hangs costs the owner d and reads as a failed delivery -- terminate then falls
// through to the kill -- instead of stalling every spec the owner serves. f
// keeps running on its own goroutine after a timeout; it must end by itself.
func callWithin(d time.Duration, f func() error) error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return fmt.Errorf("%w (%v)", errCallTimedOut, d)
	}
}

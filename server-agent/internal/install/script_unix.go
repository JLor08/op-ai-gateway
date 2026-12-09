// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// scriptShell runs every install script.
const scriptShell = "/bin/sh"

// scriptKillGrace is ScriptKillGrace.
const scriptKillGrace = ScriptKillGrace

// scriptDrain bounds how long the log is still read after the script's
// process group was killed: a process that left the group (setsid) may hold
// the pipe open.
const scriptDrain = 2 * time.Second

// scriptExitedHook is a test hook run when the shell exited on its own,
// before ctx is checked (nil in production).
var scriptExitedHook func()

// defaultIsRoot reports whether the agent runs as uid 0.
func defaultIsRoot() bool { return os.Geteuid() == 0 }

// NativeScriptsSupported reports whether this agent may run install scripts
// natively: never as uid 0.
func NativeScriptsSupported() bool { return !defaultIsRoot() }

// RunScript runs r.Script with sh in its own process group. It returns nil
// for a zero exit, ctx's error when ctx ended, CodeScriptTimeout after
// r.Timeout, r.Started's error when it failed, and CodeScriptFailed for
// anything else (wrapping a *ScriptExitError when the shell ran and exited
// unsuccessfully). On a cancel, a timeout or a failed Started the group gets
// SIGTERM and, scriptKillGrace later, SIGKILL; after the script ended,
// whatever of its group is left is killed too, so nothing keeps writing to
// the tree.
func RunScript(ctx context.Context, r ScriptRun) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return &Error{Code: CodeScriptFailed, Err: errors.New("the script log could not be opened")}
	}
	// An *os.File as stdout and stderr: Wait returns when the shell exits,
	// not when every process that inherited the pipe closed it.
	cmd := exec.Command(scriptShell, r.Script)
	cmd.Dir, cmd.Env = r.Dir, r.Env
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return &Error{Code: CodeScriptFailed, Err: errors.New("the script could not be started")}
	}
	_ = pw.Close()
	pgid := cmd.Process.Pid
	// Before the waiter starts: nothing reaps the shell until Started
	// returned.
	var startedErr error
	if r.Started != nil {
		startedErr = r.Started(pgid)
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(r.Log, pr)
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timer := time.NewTimer(r.Timeout)
	defer timer.Stop()
	var waitErr, stopErr error
	if startedErr != nil {
		stopErr = startedErr
		waitErr = stopGroup(pgid, exited)
	} else {
		waitErr, stopErr = waitScript(ctx, pgid, exited, timer.C)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL) // whatever of the group is left
	select {
	case <-drained:
	case <-time.After(scriptDrain):
	}
	_ = pr.Close()
	<-drained
	switch {
	case stopErr != nil:
		return stopErr
	case waitErr != nil:
		code := -1
		if ee, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			code = ee.ExitCode()
		}
		return &Error{Code: CodeScriptFailed, Err: &ScriptExitError{Code: code}}
	}
	return nil
}

// waitScript waits for the shell to exit, ctx to end or the timeout, and
// stops the group (stopGroup) for the latter two. It returns the shell's
// exit and the stop's cause (nil: the shell exited by itself while ctx
// still held).
func waitScript(ctx context.Context, pgid int, exited <-chan error, timeout <-chan time.Time) (waitErr, stopErr error) {
	select {
	case waitErr = <-exited:
		if scriptExitedHook != nil {
			scriptExitedHook()
		}
		// The shell may die from the very stop that cancels ctx (systemd's
		// KillMode=control-group signals the script's group together with
		// the agent): that is a stop, not a failed script.
		if err := ctx.Err(); err != nil {
			stopErr = err
		}
	case <-ctx.Done():
		stopErr = ctx.Err()
		waitErr = stopGroup(pgid, exited)
	case <-timeout:
		stopErr = &Error{Code: CodeScriptTimeout}
		waitErr = stopGroup(pgid, exited)
	}
	return waitErr, stopErr
}

// stopGroup sends the process group SIGTERM, then SIGKILL after
// scriptKillGrace, and returns the shell's exit.
func stopGroup(pgid int, exited <-chan error) error {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	grace := time.NewTimer(scriptKillGrace)
	defer grace.Stop()
	select {
	case err := <-exited:
		return err
	case <-grace.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return <-exited
	}
}

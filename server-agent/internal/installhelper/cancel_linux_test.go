// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package installhelper

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// gone reports whether pid has exited (no such process, or a zombie).
func gone(pid int) bool {
	st, ok := readProcStat(pid)
	return !ok || st.dead()
}

// waitFile waits for name to hold an integer and returns it.
func waitInt(t *testing.T, name string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if raw, err := os.ReadFile(name); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				return n
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHelperCancelRunningScript: with run-script's stdin held open (an EOF
// that never reaches it), the cancel command stops the script's whole
// process group, answers only once it is gone, and removes the record;
// run-script answers helper.cancelled. A script that ignores SIGTERM gets
// SIGKILL after the grace.
func TestHelperCancelRunningScript(t *testing.T) {
	skipAsRoot(t)
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"terminates", "sleep 60 &\necho $! > child.pid\necho started\nwait\n"},
		{"ignores SIGTERM", "trap '' TERM\nsleep 60 &\necho $! > child.pid\necho started\nwhile :; do sleep 1; done\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := cancelGrace
			cancelGrace = 300 * time.Millisecond
			t.Cleanup(func() { cancelGrace = old })
			root := t.TempDir()
			installedTree(t, root)
			final := filepath.Join(root, "binaries", "tool", "1.0")
			if err := os.WriteFile(filepath.Join(final, "s.sh"), []byte(tc.script), 0o755); err != nil {
				t.Fatal(err)
			}
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pw.Close() })
			done := make(chan result, 1)
			go func() { done <- call(t, pr, scriptArgs(root, "j1", "s.sh")...) }()
			child := waitInt(t, filepath.Join(final, "child.pid"))
			t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
			recPath := filepath.Join(root, ".staging", "j1", scriptRecordName)
			raw, err := os.ReadFile(recPath)
			if err != nil {
				t.Fatalf("no process group record while the script runs: %v", err)
			}
			var rec scriptRecord
			if err := json.Unmarshal(raw, &rec); err != nil || rec.Pgid <= 1 || rec.Start == 0 || rec.BootID == "" {
				t.Fatalf("record %s (%v)", raw, err)
			}
			if st, ok := readProcStat(child); !ok || st.pgrp != rec.Pgid {
				t.Fatalf("the child is not in the recorded group: %+v", st)
			}
			start := time.Now()
			wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "j1"))
			if !gone(child) {
				t.Fatal("cancel answered while the script's child still ran")
			}
			if tc.name == "ignores SIGTERM" && time.Since(start) < cancelGrace {
				t.Fatalf("SIGKILL came after %v, before the grace", time.Since(start))
			}
			var r result
			select {
			case r = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("run-script did not return after the cancel")
			}
			wantCode(t, r, CodeCancelled)
			if !strings.Contains(r.Log, "started") {
				t.Fatalf("log %q", r.Log)
			}
			if _, err := os.Lstat(recPath); err == nil {
				t.Fatal("the record outlived the cancel")
			}
			wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "j1")) // idempotent
		})
	}
}

// ownGroupProcess starts sleep in a process group of its own.
func ownGroupProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// TestHelperCancelStaleRecord: a record that does not identify a live group
// as recorded is stale: removed, {}, and nothing is signalled -- another
// boot, a reused pid (another start time), a process that is gone. A
// malformed record, or one naming the helper's own group, is
// helper.protocol and signals nothing either.
func TestHelperCancelStaleRecord(t *testing.T) {
	skipAsRoot(t)
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	live := ownGroupProcess(t)
	pid := live.Process.Pid
	st, ok := readProcStat(pid)
	if !ok {
		t.Fatal("cannot read the test process")
	}
	exited := exec.Command("true")
	exited.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, root string, raw string) string {
		t.Helper()
		dir := filepath.Join(root, ".staging", "j1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, scriptRecordName)
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	recJSON := func(r scriptRecord) string {
		raw, _ := json.Marshal(r)
		return string(raw)
	}
	for name, rec := range map[string]scriptRecord{
		"another boot":       {Pgid: pid, Start: st.start, Sid: st.sid, BootID: "00000000-0000-0000-0000-000000000000"},
		"another start time": {Pgid: pid, Start: st.start + 1, Sid: st.sid, BootID: boot},
		"process gone":       {Pgid: exited.Process.Pid, Start: 1, Sid: st.sid, BootID: boot},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			p := write(t, root, recJSON(rec))
			wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "j1"))
			if _, err := os.Lstat(p); err == nil {
				t.Fatal("a stale record was kept")
			}
			if gone(pid) {
				t.Fatal("a stale record's pid was signalled")
			}
		})
	}
	for name, raw := range map[string]string{
		"not JSON":      "pgid=1",
		"unknown field": `{"pgid":5,"start":1,"sid":1,"boot_id":"x","extra":1}`,
		"pgid 1":        recJSON(scriptRecord{Pgid: 1, Start: 1, Sid: 1, BootID: boot}),
		"own group":     recJSON(scriptRecord{Pgid: syscall.Getpgrp(), Start: 1, Sid: st.sid, BootID: boot}),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, raw)
			wantCode(t, call(t, nil, "cancel", "--root", root, "--job", "j1"), CodeProtocol)
			if gone(pid) {
				t.Fatal("a refused record signalled a process")
			}
		})
	}
	// The real record of the live process stops it: the guard is not what
	// keeps the cases above alive.
	root := t.TempDir()
	write(t, root, recJSON(scriptRecord{Pgid: pid, Start: st.start, Sid: st.sid, BootID: boot}))
	wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "j1"))
	if !gone(pid) {
		t.Fatal("a valid record's group survived the cancel")
	}
}

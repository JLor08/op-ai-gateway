// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package installhelper

import (
	"errors"
	"op-ai-server-agent/internal/install"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// procRoot is where the process table is read.
const procRoot = "/proc"

// cancelGrace is the time between SIGTERM and SIGKILL (the native
// install.ScriptKillGrace); cancelKillWait bounds the wait for the group to
// be gone after SIGKILL; cancelPoll is how often cancel looks. Variables so
// a test can shorten them.
var (
	cancelGrace    = install.ScriptKillGrace
	cancelKillWait = 5 * time.Second
	cancelPoll     = 50 * time.Millisecond
)

// procStat is what cancel reads of one process: /proc/<pid>/stat.
type procStat struct {
	state byte
	pgrp  int
	sid   int
	start uint64
}

// readProcStat reads /proc/<pid>/stat. ok false: no such process (or it
// vanished while being read).
func readProcStat(pid int) (st procStat, ok bool) {
	raw, err := os.ReadFile(procRoot + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return st, false
	}
	// pid (comm) state ppid pgrp session tty_nr tpgid flags minflt cminflt
	// majflt cmajflt utime stime cutime cstime priority nice num_threads
	// itrealvalue starttime ...; comm may hold spaces and parentheses, so
	// the fields are read after its last ')'.
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return st, false
	}
	f := strings.Fields(s[i+1:])
	// f[0] is field 3 (state); starttime is field 22, f[19].
	if len(f) < 20 || len(f[0]) != 1 {
		return st, false
	}
	pgrp, err1 := strconv.Atoi(f[2])
	sid, err2 := strconv.Atoi(f[3])
	start, err3 := strconv.ParseUint(f[19], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return st, false
	}
	return procStat{state: f[0][0], pgrp: pgrp, sid: sid, start: start}, true
}

// dead reports whether a process has exited (a zombie waiting to be
// reaped, or dead): it runs nothing and writes nothing.
func (s procStat) dead() bool { return s.state == 'Z' || s.state == 'X' || s.state == 'x' }

// bootID is this boot's id (/proc/sys/kernel/random/boot_id).
func bootID() (string, error) {
	raw, err := os.ReadFile(procRoot + "/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if id == "" {
		return "", errors.New("installhelper: empty boot id")
	}
	return id, nil
}

// identifyGroup records the process group of the shell just started as pgid
// (scriptRecord). The shell is not reaped yet (install.ScriptRun.Started),
// so its /proc entry exists.
func identifyGroup(pgid int) (rec scriptRecord, supported bool, err error) {
	boot, err := bootID()
	if err != nil {
		return rec, true, err
	}
	st, ok := readProcStat(pgid)
	if !ok || st.pgrp != pgid {
		return rec, true, errors.New("installhelper: the script's process could not be read")
	}
	return scriptRecord{Pgid: pgid, Start: st.start, Sid: st.sid, BootID: boot}, true, nil
}

// groupAlive reports whether the recorded group still has a live process
// that belongs to it. The guard against a reused number:
//
//   - a record of another boot is stale (Start counts from that boot);
//   - the leader (pid == Pgid) still there, even as a zombie, must have the
//     recorded start time: a live group pins its id on Linux (the pid is
//     not handed out again while a process group uses it), so a different
//     process under that pid means the recorded group is gone;
//   - with the leader reaped, a member counts only if it is in the group
//     and in the recorded session and started no earlier than the leader:
//     a new group under the same number would need the number to be freed
//     and handed out again, and its creator to sit in the recorded session
//     (whose id the helper's session pins likewise).
//
// Zombies count as gone.
func groupAlive(rec scriptRecord) (bool, error) {
	boot, err := bootID()
	if err != nil {
		return false, err
	}
	if boot != rec.BootID {
		return false, nil
	}
	if lead, ok := readProcStat(rec.Pgid); ok {
		if lead.start != rec.Start || lead.pgrp != rec.Pgid {
			return false, nil
		}
		if !lead.dead() {
			return true, nil
		}
	}
	return groupMemberAlive(rec)
}

// groupMemberAlive is groupAlive with the leader reaped (or a zombie): it
// scans /proc for a live member of the recorded group in the recorded
// session that started no earlier than the leader.
func groupMemberAlive(rec scriptRecord) (bool, error) {
	d, err := os.Open(procRoot)
	if err != nil {
		return false, err
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return false, err
	}
	for _, n := range names {
		pid, err := strconv.Atoi(n)
		if err != nil || pid <= 1 {
			continue
		}
		st, ok := readProcStat(pid)
		if ok && !st.dead() && st.pgrp == rec.Pgid && st.sid == rec.Sid && st.start >= rec.Start {
			return true, nil
		}
	}
	return false, nil
}

// stopRecordedGroup stops the recorded group with the native timings:
// SIGTERM, SIGKILL cancelGrace later, then waits up to cancelKillWait for
// it to be gone (copy.io_failed if it is not). A group that is not alive
// (groupAlive) is not signalled at all. The helper's own process group is
// never signalled (helper.protocol): run-script always starts the script
// in a group of its own.
func stopRecordedGroup(rec scriptRecord) error {
	if rec.Pgid <= 1 || rec.Pgid == syscall.Getpgrp() {
		return fail(CodeProtocol)
	}
	alive, err := groupAlive(rec)
	if err != nil {
		return fail(install.CodeIOFailed)
	}
	if !alive {
		return nil
	}
	_ = syscall.Kill(-rec.Pgid, syscall.SIGTERM)
	if gone, err := waitGroupGone(rec, cancelGrace); err != nil || gone {
		return err
	}
	_ = syscall.Kill(-rec.Pgid, syscall.SIGKILL)
	gone, err := waitGroupGone(rec, cancelKillWait)
	if err != nil {
		return err
	}
	if !gone {
		return fail(install.CodeIOFailed)
	}
	return nil
}

// waitGroupGone polls groupAlive every cancelPoll for up to d.
func waitGroupGone(rec scriptRecord, d time.Duration) (bool, error) {
	deadline := time.Now().Add(d)
	for {
		alive, err := groupAlive(rec)
		if err != nil {
			return false, fail(install.CodeIOFailed)
		}
		if !alive {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		time.Sleep(cancelPoll)
	}
}

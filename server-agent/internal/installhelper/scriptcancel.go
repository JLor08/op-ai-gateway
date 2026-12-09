// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package installhelper

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/install"
	"os"
	"path"
)

// The deterministic cancel of a WSL install script. Killing wsl.exe does
// not signal the Linux process (ARM 3.8), and whether closing its stdin
// reaches run-script as EOF is not verified on every Windows build, so the
// Windows agent does not rely on either: run-script records its script's
// process group in the job's staging directory, and the cancel command
// (a second wsl.exe call) stops that group and answers once it is gone.
//
//   - <root>/.staging/<job>/script.pid: the record (scriptRecord), written
//     atomically (temp file, rename) by run-script right after the shell
//     started, removed when run-script returns.
//   - <root>/.staging/<job>/script.cancel: the cancel mark, created by
//     cancel before it reads the record. run-script checks it before it
//     starts the shell and again after it wrote the record, so a cancel
//     that overtakes the run (wsl.exe starts the second call first) is never
//     lost: either run-script sees the mark, or cancel sees the record.
const (
	scriptRecordName = "script.pid"
	scriptRecordTemp = "script.pid.tmp"
	scriptCancelName = "script.cancel"
)

// scriptRecordMax bounds the record file read by cancel.
const scriptRecordMax = 4096

// scriptRecord identifies a script's process group beyond its number, so a
// cancel never signals a group that reuses the number (PID reuse):
//
//   - Pgid: the process group id, the shell's pid (run with Setpgid);
//   - Start: the shell's start time, clock ticks since boot (field 22 of
//     /proc/<pid>/stat);
//   - Sid: the shell's session (the helper's own: the script does not start
//     one);
//   - BootID: /proc/sys/kernel/random/boot_id, so a record that survived a
//     restart of the WSL VM (where Start counts from another boot) is stale.
type scriptRecord struct {
	Pgid   int    `json:"pgid"`
	Start  uint64 `json:"start"`
	Sid    int    `json:"sid"`
	BootID string `json:"boot_id"`
}

// cancelRequested reports whether the job's cancel mark exists.
func cancelRequested(root *os.Root, staging string) bool {
	_, err := root.Lstat(path.Join(staging, scriptCancelName))
	return err == nil
}

// markCancel creates the job's cancel mark (idempotent).
func markCancel(root *os.Root, staging string) error {
	f, err := root.OpenFile(path.Join(staging, scriptCancelName), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(install.CodeIOFailed)
	}
	if err := f.Close(); err != nil {
		return fail(install.CodeIOFailed)
	}
	return nil
}

// writeScriptRecord stores rec as the job's record: a temp file first, then
// a rename, so cancel never reads a partial record.
func writeScriptRecord(root *os.Root, staging string, rec scriptRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return fail(install.CodeIOFailed)
	}
	tmp := path.Join(staging, scriptRecordTemp)
	_ = root.Remove(tmp)
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(install.CodeIOFailed)
	}
	_, werr := f.Write(raw)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = root.Remove(tmp)
		return fail(install.CodeIOFailed)
	}
	if err := root.Rename(tmp, path.Join(staging, scriptRecordName)); err != nil {
		_ = root.Remove(tmp)
		return fail(install.CodeIOFailed)
	}
	return nil
}

// removeScriptRecord removes the job's record (best effort).
func removeScriptRecord(root *os.Root, staging string) {
	_ = root.Remove(path.Join(staging, scriptRecordName))
}

// readScriptRecord reads the job's record: ok false when there is none. A
// record that is not a regular file, too large, or not exactly a
// scriptRecord with a pgid above 1 is helper.protocol: nothing could be
// stopped on its word, and the caller must not take the script for gone.
func readScriptRecord(root *os.Root, staging string) (rec scriptRecord, ok bool, err error) {
	p := path.Join(staging, scriptRecordName)
	fi, err := root.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return rec, false, nil
	case err != nil:
		return rec, false, fail(install.CodeIOFailed)
	case !fi.Mode().IsRegular() || fi.Size() > scriptRecordMax:
		return rec, false, fail(CodeProtocol)
	}
	f, err := root.Open(p)
	if err != nil {
		return rec, false, fail(install.CodeIOFailed)
	}
	raw, err := io.ReadAll(io.LimitReader(f, scriptRecordMax+1))
	_ = f.Close()
	if err != nil {
		return rec, false, fail(install.CodeIOFailed)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil || dec.More() || rec.Pgid <= 1 || rec.Start == 0 || rec.BootID == "" {
		return scriptRecord{}, false, fail(CodeProtocol)
	}
	return rec, true, nil
}

// scriptStarted is run-script's install.ScriptRun.Started: it records the
// script's process group (where the host can identify one, see
// identifyGroup), then refuses the run if a cancel came meanwhile.
func scriptStarted(root *os.Root, staging string) func(pgid int) error {
	return func(pgid int) error {
		rec, supported, err := identifyGroup(pgid)
		if err != nil {
			return fail(install.CodeIOFailed)
		}
		if supported {
			if err := writeScriptRecord(root, staging, rec); err != nil {
				return err
			}
		}
		if cancelRequested(root, staging) {
			return errCancelMarked
		}
		return nil
	}
}

// errCancelMarked is scriptStarted's refusal when the cancel mark exists.
var errCancelMarked = errors.New("installhelper: the job was cancelled")

// cmdCancel: --root --job. Stops the install script run-script runs for the
// job, deterministically and without relying on run-script's stdin:
//
//  1. a missing <root>/.staging/<job> answers {} (nothing ever ran there);
//     a linked or non-directory component is helper.bad_path;
//  2. the cancel mark is created (a run-script that has not started its
//     shell yet then never does, see scriptcancel.go);
//  3. the record is read: none answers {} (the script never started, or
//     run-script already returned); a malformed one is helper.protocol;
//  4. a record of another boot, or whose group no longer exists as
//     recorded (groupAlive: PID reuse guarded by the start time, the
//     session and the boot id), is stale: removed, {};
//  5. otherwise the group gets SIGTERM, cancelGrace later SIGKILL (the
//     native timings), and the answer {} comes once no live process is left
//     in it; a group still alive cancelKillWait after SIGKILL is
//     copy.io_failed. The record is then removed.
//
// It is idempotent: a second cancel finds no record, or a stale one.
func cmdCancel(o *opts, _ io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	staging := stagingRel(o.job)
	if err := realDirsOrAbsent(root, staging); err != nil {
		return nil, err
	}
	if _, err := root.Lstat(staging); errors.Is(err, os.ErrNotExist) {
		return answer{}, nil
	} else if err != nil {
		return nil, fail(install.CodeIOFailed)
	}
	if err := markCancel(root, staging); err != nil {
		return nil, err
	}
	rec, ok, err := readScriptRecord(root, staging)
	if err != nil {
		return nil, err
	}
	if !ok {
		return answer{}, nil
	}
	if err := stopRecordedGroup(rec); err != nil {
		return nil, err
	}
	removeScriptRecord(root, staging)
	return answer{}, nil
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Change is one file to write (Data) or delete (Remove). Expected is the
// state the caller based the change on.
type Change struct {
	Expected Snapshot
	Data     []byte
	Remove   bool
}

// ApplyOptions configures Apply. Backups go to
// <BackupRoot>/<Prefix><UTC timestamp>/ together with <StateName>.
type ApplyOptions struct {
	BackupRoot, Prefix, StateName string
	DryRun                        bool
	Now                           func() time.Time
	// BeforeWrite, when set, is called with each target path right before
	// it is written; an error counts as a failed write of that file. It
	// lets callers test their write order and rollback.
	BeforeWrite func(path string) error
}

// ApplyResult reports what Apply did.
type ApplyResult struct {
	Changed            []string
	BackupDir          string
	RollbackIncomplete bool
}

// beforeWrite is a test hook called before the i-th write.
var beforeWrite func(i int)

type stateFile struct {
	Path    string `json:"path"`
	Backup  string `json:"backup"`
	Existed bool   `json:"existed"`
}

func (c Change) noop() bool {
	if c.Remove {
		return !c.Expected.Exists
	}
	return c.Expected.Exists && bytes.Equal(c.Expected.Data, c.Data)
}

// Apply backs up and writes the changes in order. If a write fails, files
// written so far are restored in reverse order, unless another program has
// modified them since.
func Apply(changes []Change, o ApplyOptions) (ApplyResult, error) {
	todo := pending(changes)
	if len(todo) == 0 {
		return ApplyResult{}, nil
	}
	for _, c := range todo {
		if err := c.Expected.Check(); err != nil {
			return ApplyResult{}, err
		}
	}
	var res ApplyResult
	for _, c := range todo {
		res.Changed = append(res.Changed, c.Expected.Path)
	}
	if o.DryRun {
		return res, nil
	}
	backup, err := writeBackup(todo, o)
	if err != nil {
		return ApplyResult{}, err
	}
	res.BackupDir = backup
	out := writeAll(todo, o)
	if out.err == nil {
		return res, nil
	}
	res.RollbackIncomplete = !rollback(todo, out)
	if res.RollbackIncomplete {
		return res, &Error{Msg: "Installation abgebrochen (" + out.err.Error() + "); Wiederherstellung aus Sicherung nötig: " + backup}
	}
	return res, out.err
}

// pending drops the changes that would not alter anything.
func pending(changes []Change) []Change {
	var todo []Change
	for _, c := range changes {
		if !c.noop() {
			todo = append(todo, c)
		}
	}
	return todo
}

// writeOutcome records how far writeAll got.
type writeOutcome struct {
	err       error
	failedIdx int // index whose write itself returned an error, -1 if none
	attempted int // changes whose write was started (the last may have failed)
}

// writeAll writes the pending changes in order, re-verifying before each write and once
// after the last.
func writeAll(todo []Change, o ApplyOptions) writeOutcome {
	for i, c := range todo {
		if err := verify(todo, i); err != nil {
			return writeOutcome{err: err, failedIdx: -1, attempted: i}
		}
		if beforeWrite != nil {
			beforeWrite(i)
		}
		if err := writeOne(c, o); err != nil {
			return writeOutcome{err: err, failedIdx: i, attempted: i + 1}
		}
	}
	if err := verify(todo, len(todo)); err != nil {
		return writeOutcome{err: err, failedIdx: -1, attempted: len(todo)}
	}
	return writeOutcome{failedIdx: -1, attempted: len(todo)}
}

// writeOne runs the BeforeWrite hook, then writes c.
func writeOne(c Change, o ApplyOptions) error {
	if o.BeforeWrite != nil {
		if err := o.BeforeWrite(c.Expected.Path); err != nil {
			return err
		}
	}
	return write(c)
}

// rollback undoes the attempted changes in reverse order and reports
// whether every one of them could be restored.
func rollback(todo []Change, out writeOutcome) bool {
	complete := true
	for i := out.attempted - 1; i >= 0; i-- {
		if rollbackOne(todo[i], i == out.failedIdx) != nil {
			complete = false
		}
	}
	return complete
}

// verify checks that the first written changes still hold exactly what this
// run wrote and that all remaining ones still match their expected snapshot.
func verify(todo []Change, written int) error {
	for i, c := range todo {
		if i >= written {
			if err := c.Expected.Check(); err != nil {
				return err
			}
			continue
		}
		now, err := Read(c.Expected.Path)
		if err != nil {
			return err
		}
		if c.Remove {
			if now.Exists {
				return ErrConcurrentEdit
			}
		} else if !now.Exists || !bytes.Equal(now.Data, c.Data) {
			return ErrConcurrentEdit
		}
	}
	return nil
}

func write(c Change) error {
	if c.Remove {
		return os.Remove(c.Expected.Path)
	}
	return WritePrivate(c.Expected.Path, c.Data)
}

// rollbackOne undoes c only if the file still holds exactly what Apply wrote
// (or already matches the original).
func rollbackOne(c Change, writeFailed bool) error {
	now, err := Read(c.Expected.Path)
	if err != nil {
		if writeFailed {
			return nil // unreadable (e.g. a directory): our write never landed
		}
		return err
	}
	if now.Exists == c.Expected.Exists && bytes.Equal(now.Data, c.Expected.Data) {
		return nil // the write never took effect
	}
	if c.Remove {
		if now.Exists {
			return errors.New("changed by another program")
		}
		return WritePrivate(c.Expected.Path, c.Expected.Data)
	}
	if !now.Exists || !bytes.Equal(now.Data, c.Data) {
		return errors.New("changed by another program")
	}
	if !c.Expected.Exists {
		return os.Remove(c.Expected.Path)
	}
	return WritePrivate(c.Expected.Path, c.Expected.Data)
}

func writeBackup(todo []Change, o ApplyOptions) (string, error) {
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	t := now().UTC()
	if err := os.MkdirAll(o.BackupRoot, 0o700); err != nil {
		return "", err
	}
	dir, err := makeUniqueDir(filepath.Join(o.BackupRoot, o.Prefix+t.Format("20060102-150405")))
	if err != nil {
		return "", err
	}
	if err := SecurePath(dir, true); err != nil {
		return "", err
	}
	files, err := backupFiles(dir, todo, o.StateName)
	if err != nil {
		return "", err
	}
	state, err := json.MarshalIndent(map[string]any{
		"created_at": t.Format(time.RFC3339),
		"files":      files,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := WritePrivate(filepath.Join(dir, o.StateName), append(state, '\n')); err != nil {
		return "", err
	}
	return dir, nil
}

// makeUniqueDir creates base, or base-2, base-3, ... when it already exists.
func makeUniqueDir(base string) (string, error) {
	dir := base
	for n := 2; ; n++ {
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		dir = base + "-" + strconv.Itoa(n)
	}
}

// backupFiles copies the existing originals into dir under unique names
// and returns their state records.
func backupFiles(dir string, todo []Change, stateName string) ([]stateFile, error) {
	files := make([]stateFile, 0, len(todo))
	used := map[string]bool{stateName: true}
	for i, c := range todo {
		sf := stateFile{Path: c.Expected.Path, Existed: c.Expected.Exists}
		if c.Expected.Exists {
			name := filepath.Base(c.Expected.Path)
			if used[name] {
				name = strconv.Itoa(i) + "-" + name
			}
			used[name] = true
			if err := WritePrivate(filepath.Join(dir, name), c.Expected.Data); err != nil {
				return nil, err
			}
			sf.Backup = name
		}
		files = append(files, sf)
	}
	return files, nil
}

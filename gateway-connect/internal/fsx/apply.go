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
	var todo []Change
	for _, c := range changes {
		if !c.noop() {
			todo = append(todo, c)
		}
	}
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
	written := 0
	for i, c := range todo {
		if beforeWrite != nil {
			beforeWrite(i)
		}
		if err = write(c); err != nil {
			break
		}
		written++
	}
	if err == nil {
		return res, nil
	}
	for i := written - 1; i >= 0; i-- {
		if rollbackOne(todo[i]) != nil {
			res.RollbackIncomplete = true
		}
	}
	if res.RollbackIncomplete {
		return res, &Error{Msg: "Installation abgebrochen (" + err.Error() + "); Wiederherstellung aus Sicherung nötig: " + backup}
	}
	return res, err
}

func write(c Change) error {
	if c.Remove {
		return os.Remove(c.Expected.Path)
	}
	return WritePrivate(c.Expected.Path, c.Data)
}

// rollbackOne undoes c only if the file still holds exactly what Apply wrote.
func rollbackOne(c Change) error {
	now, err := Read(c.Expected.Path)
	if err != nil {
		return err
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
	base := filepath.Join(o.BackupRoot, o.Prefix+t.Format("20060102-150405"))
	dir := base
	for n := 2; ; n++ {
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		dir = base + "-" + strconv.Itoa(n)
	}
	if err := SecurePath(dir, true); err != nil {
		return "", err
	}
	files := make([]stateFile, 0, len(todo))
	used := map[string]bool{o.StateName: true}
	for i, c := range todo {
		sf := stateFile{Path: c.Expected.Path, Existed: c.Expected.Exists}
		if c.Expected.Exists {
			name := filepath.Base(c.Expected.Path)
			if used[name] {
				name = strconv.Itoa(i) + "-" + name
			}
			used[name] = true
			if err := WritePrivate(filepath.Join(dir, name), c.Expected.Data); err != nil {
				return "", err
			}
			sf.Backup = name
		}
		files = append(files, sf)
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

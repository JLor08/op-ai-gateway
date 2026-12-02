// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package fsx writes configuration files privately and transactionally: every
// file is replaced atomically, restricted to the current user, and a group of
// changes is backed up first and rolled back if one write fails.
package fsx

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrConcurrentEdit reports that a file changed between reading and writing.
var ErrConcurrentEdit error = &Error{Msg: "Die Datei wurde während des Laufs von einem anderen Programm geändert; keine Änderungen geschrieben."}

// Snapshot is the observed state of one file.
type Snapshot struct {
	Path   string
	Exists bool
	Data   []byte
}

// Read observes path. A missing file yields Exists=false.
func Read(path string) (Snapshot, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Snapshot{Path: path}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Path: path, Exists: true, Data: data}, nil
}

// Check returns ErrConcurrentEdit if the file now differs from the snapshot.
func (s Snapshot) Check() error {
	now, err := Read(s.Path)
	if err != nil {
		return err
	}
	if now.Exists != s.Exists || !bytes.Equal(now.Data, s.Data) {
		return ErrConcurrentEdit
	}
	return nil
}

// afterRename is a test hook simulating a failure right after the rename.
var afterRename func(path string) error

// WritePrivate atomically replaces path with data, mode 0600 (owner-only ACL
// on Windows). Missing parent directories are created private.
func WritePrivate(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err = SecurePath(name, false); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	// The temp file was secured before it received data and keeps its
	// protection across the rename, so nothing can fail after this point
	// except the test hook.
	if afterRename != nil {
		return afterRename(path)
	}
	return nil
}

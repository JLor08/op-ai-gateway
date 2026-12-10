// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package clientcfg

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// FileState is what WriteManaged or RemoveManaged did with a file.
type FileState string

// The file states.
const (
	// StateWritten: the file was absent or the agent's own with other
	// content, and now holds the new content.
	StateWritten FileState = "written"
	// StateUnchanged: the file is the agent's own and already held the
	// content.
	StateUnchanged FileState = "unchanged"
	// StateUserOwned: something is there whose first line is not Marker (or
	// that is not a regular file); it was left alone.
	StateUserOwned FileState = "user_owned"
	// StateRemoved: the agent's own file was removed, or nothing was there.
	StateRemoved FileState = "removed"
)

// FileStatus is one client config file's outcome, as reports carry it.
type FileStatus struct {
	Name  string    `json:"name"`
	State FileState `json:"state"`
}

// managedFileMode and managedDirMode are the modes of a written file and of
// the parent directories WriteManaged creates.
const (
	managedFileMode os.FileMode = 0o644
	managedDirMode  os.FileMode = 0o755
)

// WriteManaged writes content to path when path is absent or the agent's own
// (a regular file whose first line is exactly Marker): atomically, through a
// temporary file in the same directory renamed onto path, mode 0644, the
// parent directories created 0755. Anything else at path (a file without the
// marker, a link, a directory) is user_owned and not touched. content should
// start with the Marker line, or the file becomes the user's.
func WriteManaged(path string, content []byte) (FileState, error) {
	own, cur, err := inspect(path, len(content))
	switch {
	case err != nil:
		return "", err
	case own == ownerUser:
		return StateUserOwned, nil
	case own == ownerAgent && bytes.Equal(cur, content):
		return StateUnchanged, nil
	}
	if err := writeAtomic(path, content); err != nil {
		return "", err
	}
	return StateWritten, nil
}

// RemoveManaged removes path when it is the agent's own file (see
// WriteManaged). A missing file is removed already; anything else is
// user_owned and stays.
func RemoveManaged(path string) (FileState, error) {
	own, _, err := inspect(path, 0)
	switch {
	case err != nil:
		return "", err
	case own == ownerUser:
		return StateUserOwned, nil
	case own == ownerNone:
		return StateRemoved, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return StateRemoved, nil
}

// owner is who a path belongs to.
type owner int

const (
	ownerNone owner = iota
	ownerAgent
	ownerUser
)

// inspect tells who path belongs to (never following a link) and, for the
// agent's own file, returns its content when it is at most want bytes long
// (else a prefix of want+1 bytes, which no content of length want equals).
func inspect(path string, want int) (owner, []byte, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return ownerNone, nil, nil
	case err != nil:
		return 0, nil, err
	case !fi.Mode().IsRegular():
		return ownerUser, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	limit := max(want, len(Marker)+1) + 1
	head, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return 0, nil, err
	}
	line, _, found := bytes.Cut(head, []byte("\n"))
	if !found || string(line) != Marker {
		return ownerUser, nil, nil
	}
	return ownerAgent, head, nil
}

// writeAtomic writes content to a temporary file beside path, syncs it and
// renames it onto path (os.Rename replaces an existing file on every
// platform), mode 0644 regardless of the umask. The temporary file is removed on any failure.
func writeAtomic(path string, content []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, managedDirMode); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	_, werr := f.Write(content)
	serr := f.Sync()
	if err := errors.Join(werr, serr, f.Close()); err != nil {
		return err
	}
	// By path, not (*os.File).Chmod, which Windows does not implement.
	if err := os.Chmod(tmp, managedFileMode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

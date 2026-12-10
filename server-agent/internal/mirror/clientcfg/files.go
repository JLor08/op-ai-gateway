// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package clientcfg

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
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
	// that is not a regular file, or that changed under the check); it was
	// left alone.
	StateUserOwned FileState = "user_owned"
	// StateRemoved: the agent's own file was removed, or nothing was there.
	StateRemoved FileState = "removed"
)

// FileStatus is one client config file's outcome, as reports carry it.
type FileStatus struct {
	Name  string    `json:"name"`
	State FileState `json:"state"`
}

// ErrUnmanagedContent is WriteManaged's refusal of content that does not
// start with the marker line: written, it would belong to the user from then
// on and the agent would lose the file for good.
var ErrUnmanagedContent = errors.New("clientcfg: content does not start with the marker line")

// managedFileMode and managedDirMode are the modes of a written file and of
// the parent directories WriteManaged creates.
const (
	managedFileMode os.FileMode = 0o644
	managedDirMode  os.FileMode = 0o755
)

// Test hooks: afterLstat runs between the first Lstat and the open of an
// existing file, beforeCommit between the ownership check and the link,
// rename or remove that acts on it. nil outside tests.
var testHookAfterLstat, testHookBeforeCommit func(path string)

// Managed reports whether content is something the agent may write: it
// starts with the Marker line, newline included.
func Managed(content []byte) bool { return bytes.HasPrefix(content, []byte(Marker+"\n")) }

// WriteManaged writes content to path when path is absent or the agent's own
// (a regular file whose first line is exactly Marker, terminated by a
// newline: a file holding only Marker without one is the user's). It writes
// atomically, through a temporary file in the same directory, mode 0644, the
// parent directories created 0755. Anything else at path (a file without the
// marker, a link, a directory, a file that changes under the check) is
// user_owned and not touched. content must be Managed (ErrUnmanagedContent
// otherwise, nothing written).
//
// An absent path is created with a hard link of the temporary file, which
// fails rather than replace a file that appeared meanwhile (user_owned); on
// a file system without hard links it falls back to a rename after a last
// check. The agent's own file is replaced by a rename after checking that
// it is still the file whose first line was read; a replacement in the few
// instructions between that check and the rename is not detected.
//
// File identity is the device and inode number (the volume and file ID on
// Windows). A file deleted and recreated in place may get the same number
// again (ext4 and overlayfs reuse a freed inode at once), and no identity
// check can tell such a file from the one before. Recreated between the
// Lstat and the open, it is judged by its own first line, which is read
// from the opened file; recreated after that read, the commit-time recheck
// cannot tell either, the same limit as the window above.
func WriteManaged(path string, content []byte) (FileState, error) {
	if !Managed(content) {
		return "", ErrUnmanagedContent
	}
	cur, err := inspect(path, len(content))
	switch {
	case err != nil:
		return "", err
	case cur.owner == ownerUser:
		return StateUserOwned, nil
	case cur.owner == ownerAgent && bytes.Equal(cur.head, content):
		return StateUnchanged, nil
	}
	return writeAtomic(path, content, cur)
}

// RemoveManaged removes path when it is the agent's own file (see
// WriteManaged), after checking that it is still the file whose first line
// was read. A missing file is removed already; anything else is user_owned
// and stays.
func RemoveManaged(path string) (FileState, error) {
	cur, err := inspect(path, 0)
	switch {
	case err != nil:
		return "", err
	case cur.owner == ownerUser:
		return StateUserOwned, nil
	case cur.owner == ownerNone:
		return StateRemoved, nil
	}
	if !stillSame(path, cur.fi) {
		return StateUserOwned, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return StateRemoved, nil
}

// IsManagedFile reports whether path is the agent's own file: a regular file
// (never a link followed) whose first line is exactly Marker, read from the
// very file Lstat saw, the same inspection WriteManaged and RemoveManaged
// decide by. A missing path is not managed (false, nil).
func IsManagedFile(path string) (bool, error) {
	cur, err := inspect(path, 0)
	if err != nil {
		return false, err
	}
	return cur.owner == ownerAgent, nil
}

// owner is who a path belongs to.
type owner int

const (
	ownerNone owner = iota
	ownerAgent
	ownerUser
)

// current is what inspect found at a path: its owner and, for the agent's
// own file, the file (fi, from Lstat) and its content (head) when at most
// the asked length (else a longer prefix, which equals no content of that
// length).
type current struct {
	owner owner
	fi    os.FileInfo
	head  []byte
}

// inspect tells who path belongs to, never following a link. The first line
// is read only from the very file Lstat saw: its identity is pinned at once
// (pinFileID), the open does not follow a link and does not block on a FIFO
// where the platform allows (openNoFollow), and the opened file must be the
// Lstat'ed one (os.SameFile); anything else is the user's. A delete and
// recreate that reuses the inode number passes the identity check; the
// first line is then the recreated file's own, read from the opened file,
// so ownership is still decided by what is actually there.
func inspect(path string, want int) (current, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return current{owner: ownerNone}, nil
	case err != nil:
		return current{}, err
	case !fi.Mode().IsRegular():
		return current{owner: ownerUser}, nil
	}
	pinFileID(fi)
	if testHookAfterLstat != nil {
		testHookAfterLstat(path)
	}
	f, err := openNoFollow(path)
	if err != nil {
		return openFailure(path, err)
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil {
		return current{}, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(fi, ffi) {
		return current{owner: ownerUser}, nil
	}
	limit := max(want, len(Marker)+1) + 1
	head, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return current{}, err
	}
	line, _, found := bytes.Cut(head, []byte("\n"))
	if !found || string(line) != Marker {
		return current{owner: ownerUser}, nil
	}
	return current{owner: ownerAgent, fi: fi, head: head}, nil
}

// openFailure classifies a failed open after a regular-file Lstat: gone
// meanwhile is absent, anything now there that is not a regular file (a
// link the open refused to follow) is the user's, and a regular file that
// cannot be opened is an error.
func openFailure(path string, openErr error) (current, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return current{owner: ownerNone}, nil
	case err != nil:
		return current{}, err
	case !fi.Mode().IsRegular():
		return current{owner: ownerUser}, nil
	}
	return current{}, openErr
}

// pinFileID makes fi (from Lstat) carry the identity of the file at its
// path now. On Windows os.Lstat keeps only the path and os.SameFile loads
// the file ID at its first comparison (by opening the path, reparse points
// not followed) and caches it; comparing fi with itself right away pins the
// ID of the file Lstat just saw, instead of whatever is at the path when the
// opened file is compared with it later. On unix the identity is already in
// fi (device and inode) and this is a no-op comparison.
func pinFileID(fi os.FileInfo) { _ = os.SameFile(fi, fi) }

// stillSame reports whether path is still the file fi describes (Lstat,
// never followed).
func stillSame(path string, fi os.FileInfo) bool {
	if testHookBeforeCommit != nil {
		testHookBeforeCommit(path)
	}
	now, err := os.Lstat(path)
	return err == nil && now.Mode().IsRegular() && os.SameFile(fi, now)
}

// writeAtomic writes content to a temporary file beside path (synced, mode
// 0644 regardless of the umask) and puts it in place as WriteManaged
// describes for cur. The temporary file never stays behind.
func writeAtomic(path string, content []byte, cur current) (st FileState, err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, managedDirMode); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	_, werr := f.Write(content)
	serr := f.Sync()
	if err := errors.Join(werr, serr, f.Close()); err != nil {
		return "", err
	}
	// By path, not (*os.File).Chmod, which Windows does not implement.
	if err := os.Chmod(tmp, managedFileMode); err != nil {
		return "", err
	}
	if cur.owner == ownerNone {
		return createFrom(tmp, path, &renamed)
	}
	if !stillSame(path, cur.fi) {
		return StateUserOwned, nil
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	renamed = true
	return StateWritten, nil
}

// createFrom puts tmp at the absent path without replacing anything that
// appeared there meanwhile: a hard link (which fails on an existing path),
// else, where hard links are not supported, a rename after a last check.
// *renamed is set once tmp itself became path.
func createFrom(tmp, path string, renamed *bool) (FileState, error) {
	if testHookBeforeCommit != nil {
		testHookBeforeCommit(path)
	}
	err := os.Link(tmp, path)
	switch {
	case err == nil:
		return StateWritten, nil // the deferred removal drops the tmp name
	case errors.Is(err, fs.ErrExist):
		return StateUserOwned, nil
	}
	if _, lerr := os.Lstat(path); !errors.Is(lerr, os.ErrNotExist) {
		return StateUserOwned, nil
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	*renamed = true
	return StateWritten, nil
}

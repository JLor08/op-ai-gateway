// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package install

import (
	"io/fs"
	"syscall"
)

// changeTime returns fi's inode change time (st_ctim) in nanoseconds. Unlike
// the mtime it can not be set from userland: any write, chmod, rename or
// utimes moves it to the current time. ok=false when fi carries no Stat_t.
func changeTime(fi fs.FileInfo) (ns int64, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Ctim.Nano(), true
}

// fileIdentity returns the device and inode os.SameFile compares on Linux.
func fileIdentity(fi fs.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), st.Ino, true //nolint:unconvert // Dev is uint32 on some GOARCHes
}

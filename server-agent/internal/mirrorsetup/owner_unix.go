// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package mirrorsetup

import (
	"os"
	"syscall"
)

// lchownAs gives the link at p the owner of fi (an Lstat of the original
// link), without following it.
func lchownAs(p string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return os.Lchown(p, int(st.Uid), int(st.Gid))
}

// chownAs gives the file at p the owner (uid and gid) of fi.
func chownAs(p string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return os.Chown(p, int(st.Uid), int(st.Gid))
}

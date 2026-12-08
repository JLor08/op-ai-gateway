// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import "os"

// writableByOthers reports whether dir (followed if it is a link) grants
// write permission to its group or to everyone. Such a dir lets another
// local account replace a verified package file between verification and
// its use.
func writableByOthers(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.Mode().Perm()&0o022 != 0
}

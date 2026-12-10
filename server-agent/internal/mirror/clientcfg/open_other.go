// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !unix

package clientcfg

import "os"

// openNoFollow opens path for reading. Windows has no O_NOFOLLOW; the guards
// are inspect's: the Lstat before (a link or reparse point is not a regular
// file, so it is the user's), its file ID pinned right after it (pinFileID:
// os.Lstat alone keeps only the path), and the os.SameFile check of the
// opened file against that ID, which refuses a file or link swapped in
// between. The commit-time recheck (stillSame) applies as on unix.
func openNoFollow(path string) (*os.File, error) { return os.Open(path) }

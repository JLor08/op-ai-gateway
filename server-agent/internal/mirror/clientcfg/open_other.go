// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !unix

package clientcfg

import "os"

// openNoFollow opens path for reading. Windows has no O_NOFOLLOW: the
// protection is the Lstat before (a link or reparse point is not a regular
// file, so it is the user's) and the os.SameFile check after the open, which
// refuses a file swapped in between.
func openNoFollow(path string) (*os.File, error) { return os.Open(path) }

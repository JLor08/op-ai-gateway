// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux && !darwin

package install

import "io/fs"

// changeTime is not used as a cache key here. On Windows the change time
// (ChangeTime) is settable by anyone with write access to the file, so it
// would add nothing a local writer could not forge; the install dir's ACL is
// what has to keep other accounts out (see Options.BinariesDir).
func changeTime(fs.FileInfo) (ns int64, ok bool) { return 0, false }

// fileIdentity is not available here: a StatKey never matches, so a
// StatCache hashes every file.
func fileIdentity(fs.FileInfo) (dev, ino uint64, ok bool) { return 0, 0, false }

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !windows

package storage

import (
	"os"
	"syscall"
)

// serveOpenFlags: O_NONBLOCK makes the open itself never wait on a FIFO
// swapped in after the Lstat (reads of a regular file are unaffected);
// O_NOCTTY keeps a terminal from becoming the controlling terminal.
const serveOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY

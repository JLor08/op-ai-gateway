//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"os"
	"syscall"
)

// extraShutdownSignals adds SIGHUP (terminal closed) on POSIX systems.
var extraShutdownSignals = []os.Signal{syscall.SIGHUP}

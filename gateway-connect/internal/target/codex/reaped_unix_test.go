// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !windows

package codex

import "syscall"

func processExists(pid int) bool { return syscall.Kill(pid, 0) == nil }

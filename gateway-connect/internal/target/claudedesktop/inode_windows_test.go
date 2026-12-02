// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build windows

package claudedesktop

import "testing"

// inode is unavailable on Windows; tests relying on it are skipped.
func inode(t *testing.T, _ string) uint64 {
	t.Helper()
	t.Skip("no inode on Windows")
	return 0
}

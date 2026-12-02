//go:build windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"os"
	"path/filepath"
)

// SecurePath sets an explicit DACL: current user and SYSTEM only, no
// inheritance. chmod does not restrict readers on Windows.
func SecurePath(path string, dir bool) error {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return secureWithICACLS(path, dir, filepath.Join(root, "System32"))
}

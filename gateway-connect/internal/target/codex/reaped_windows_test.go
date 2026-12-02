// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build windows

package codex

// processExists is not checked on Windows: Wait reaping is exercised by the
// other platforms and Windows has no zombie state to distinguish.
func processExists(int) bool { return false }

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !unix

package mirrorsetup

import "os"

// lchownAs is a no-op without unix ownership (mirror-setup runs on Linux
// only).
func lchownAs(string, os.FileInfo) error { return nil }

// chownAs is a no-op without unix ownership.
func chownAs(string, os.FileInfo) error { return nil }

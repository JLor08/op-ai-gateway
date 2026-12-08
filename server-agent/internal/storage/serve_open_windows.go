// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build windows

package storage

import "os"

// serveOpenFlags: os.Root opens every component with OBJ_DONT_REPARSE; the
// opened handle is checked for a regular file afterwards.
const serveOpenFlags = os.O_RDONLY

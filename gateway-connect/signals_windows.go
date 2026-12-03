//go:build windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import "os"

// extraShutdownSignals is empty on Windows, which has no SIGHUP.
var extraShutdownSignals []os.Signal

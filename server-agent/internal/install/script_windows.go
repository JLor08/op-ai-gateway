// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
)

// defaultIsRoot is false on Windows: there is no uid 0, and scripts never run
// natively here anyway (runScript refuses).
func defaultIsRoot() bool { return false }

// NativeScriptsSupported is false on Windows: install scripts are sh scripts
// for Linux and macOS packages and never run natively here.
func NativeScriptsSupported() bool { return false }

// runScript refuses: an install script never runs natively on Windows.
func runScript(context.Context, scriptRun) error {
	return &Error{Code: CodeScriptsNotAllowed, Err: errors.New("install scripts do not run natively on Windows")}
}

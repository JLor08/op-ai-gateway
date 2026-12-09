// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install_test

import (
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/installhelper"
)

// The WSL install tests (finalize_wsl_test.go) run the real install helper
// in-process behind a stubbed wsl.exe runner. installhelper imports install,
// so only this external test package can hand its Main to them.
func init() { install.SetTestHelperMain(installhelper.Main) }

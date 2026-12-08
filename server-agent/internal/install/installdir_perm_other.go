// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !unix

package install

// writableByOthers is not checked here: on Windows the mode bits say nothing
// about who may write (the directory's ACL decides, often inherited from the
// volume root), and the agent reads no ACLs. The operator must restrict the
// install dirs to the agent's account and administrators.
func writableByOthers(string) bool { return false }

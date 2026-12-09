// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package installhelper

// The helper only ever runs inside a WSL distro, which is Linux. Other hosts
// (the agent built for them carries the helper code, and its tests run
// there) cannot identify a process group beyond its number without /proc,
// so run-script records nothing there and cancel finds nothing to stop; the
// cancel mark still works.

// identifyGroup reports that this host records no process group.
func identifyGroup(int) (rec scriptRecord, supported bool, err error) {
	return scriptRecord{}, false, nil
}

// stopRecordedGroup is never reached here (no record is ever written); a
// record found anyway is not acted on.
func stopRecordedGroup(scriptRecord) error { return nil }

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package mirrorsetup

import (
	"os"
	"syscall"
	"testing"
)

// TestSetupDirectoryModesIgnoreTheUmask: under root's hardened umask the
// state directory and /etc/uv stay readable for the agent and every user
// (0755), the backup directory stays root-only (0700), and the files 0644.
func TestSetupDirectoryModesIgnoreTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	o := testOptions(t)
	writeFile(t, rooted(o, pipConfPath), []byte("[global]\n"), 0o644)
	mustRun(t, o, "--system-tools")

	want := map[string]os.FileMode{
		stateDir:    0o755,
		backupDir:   0o700,
		"/etc/uv":   0o755,
		statePath:   0o644,
		pipConfPath: 0o644,
		uvTomlPath:  0o644,
	}
	for p, mode := range want {
		fi, err := os.Stat(rooted(o, p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if got := fi.Mode().Perm(); got != mode {
			t.Errorf("%s mode = %v, want %v", p, got, mode)
		}
	}

	// A backup directory loosened in between is root-only again after the
	// next run; a state directory tightened in between is readable again.
	if err := os.Chmod(rooted(o, backupDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rooted(o, stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	mustRun(t, o)
	for p, mode := range map[string]os.FileMode{backupDir: 0o700, stateDir: 0o755} {
		fi, err := os.Stat(rooted(o, p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if got := fi.Mode().Perm(); got != mode {
			t.Errorf("after a rerun %s mode = %v, want %v", p, got, mode)
		}
	}
}

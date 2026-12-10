// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package mirrorsetup

import (
	"os"
	"strings"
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

// TestSetupWarnsAboutAnUnsearchableUVDirectory: an operator's /etc/uv that
// others cannot search is reported and left as it is.
func TestSetupWarnsAboutAnUnsearchableUVDirectory(t *testing.T) {
	o := testOptions(t)
	if err := os.MkdirAll(rooted(o, "/etc/uv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rooted(o, "/etc/uv"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, o, "--system-tools")
	if !strings.Contains(out, "warning: /etc/uv is not searchable by other users; non-root pip and uv cannot read /etc/uv/uv.toml") {
		t.Fatalf("output %q, want the warning", out)
	}
	if strings.Contains(out, "warning: /etc ") {
		t.Fatalf("output %q warns about /etc", out)
	}
	fi, err := os.Stat(rooted(o, "/etc/uv"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("/etc/uv mode %v (%v), want 0700 unchanged", fi.Mode().Perm(), err)
	}
}

// TestSetupRestoredLinkKeepsItsOwner: a link backup comes back with the
// original link's owner (lchownAs).
func TestSetupRestoredLinkKeepsItsOwner(t *testing.T) {
	o := testOptions(t)
	target := rooted(o, "/opt/conf/pip.conf")
	writeFile(t, target, []byte("[global]\n"), 0o644)
	if err := os.MkdirAll(rooted(o, "/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, rooted(o, pipConfPath)); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(rooted(o, pipConfPath))
	if err != nil {
		t.Fatal(err)
	}
	mustRun(t, o, "--system-tools")
	out := mustRun(t, o, "--remove")
	after, err := os.Lstat(rooted(o, pipConfPath))
	if err != nil || after.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("restored pip.conf is not a link: %v", err)
	}
	b, a := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
	if a.Uid != b.Uid || a.Gid != b.Gid || strings.Contains(out, "warning") {
		t.Fatalf("restored link owner %d:%d, want %d:%d (output %q)", a.Uid, a.Gid, b.Uid, b.Gid, out)
	}
}

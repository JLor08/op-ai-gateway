// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package mirrorsetup

import (
	"io"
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

// TestSetupReportsWhyACreatedDirectoryStays: a removal failing for another
// reason than "not empty" prints that error, not "not empty".
func TestSetupReportsWhyACreatedDirectoryStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission this test relies on")
	}
	o := testOptions(t)
	mustRun(t, o, "--system-tools")
	if err := os.Remove(rooted(o, uvTomlPath)); err != nil {
		t.Fatal(err)
	}
	// /etc read-only for its owner: the empty /etc/uv cannot be unlinked
	// (and /etc/pip.conf neither, so it is dropped from the run first).
	if err := os.Remove(rooted(o, pipConfPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rooted(o, "/etc"), 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(rooted(o, "/etc"), 0o755) }()
	out := mustRun(t, o, "--remove")
	if strings.Contains(out, "not empty") || !strings.Contains(out, "kept /etc/uv: ") || !strings.Contains(out, "permission denied") {
		t.Fatalf("output %q, want the permission error", out)
	}
}

func TestEnvironmentSymlinkLeftAlone(t *testing.T) {
	o := testOptions(t)
	other := rooted(o, "/elsewhere/environment")
	writeFile(t, other, []byte("PATH=x\n"), 0o644)
	if err := os.MkdirAll(rooted(o, "/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, rooted(o, environmentPath)); err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, o, "--system-tools", "--hf", "hf")
	if got := string(readFile(t, other)); got != "PATH=x\n" {
		t.Fatalf("target = %q, want unchanged", got)
	}
	if fi, err := os.Lstat(rooted(o, environmentPath)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("/etc/environment is no longer a link (err %v)", err)
	}
	if !strings.Contains(out, "symlink") {
		t.Fatalf("output %q lacks the warning", out)
	}
	if _, ok := readState(t, o)["environment"]; ok {
		t.Fatal("state records an environment entry")
	}
}

func TestHFKeepsEnvironmentMode(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, environmentPath), []byte("A=1\n"), 0o600)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	fi, err := os.Stat(rooted(o, environmentPath))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v (err %v), want 0600", fi.Mode().Perm(), err)
	}
}

func TestHFFailedRestoreKeepsEnvironmentInState(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a read-only directory does not stop root")
	}
	o := testOptions(t)
	writeFile(t, rooted(o, environmentPath), []byte("A=1\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	etc := rooted(o, "/etc")
	if err := os.Chmod(etc, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(etc, 0o755) }()
	if err := Run(o, []string{"--remove"}, io.Discard); err == nil {
		t.Fatal("--remove succeeded, want the restore failure")
	}
	if _, ok := readState(t, o)["environment"]; !ok {
		t.Fatal("state lost the environment entry of a failed restore")
	}
}

func TestHFKeepsEnvironmentOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown")
	}
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("A=1\n"), 0o644)
	if err := os.Chown(p, 12345, 23456); err != nil {
		t.Fatal(err)
	}
	mustRun(t, o, "--system-tools", "--hf", "hf")
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 12345 || st.Gid != 23456 {
		t.Fatalf("owner = %d:%d, want 12345:23456", st.Uid, st.Gid)
	}
}

// TestAptExclusiveKeepsOwnerAndMode: a 0640 root:adm sources file keeps its
// mode and owner when --exclusive edits it and when --remove restores it.
func TestAptExclusiveKeepsOwnerAndMode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown")
	}
	const admGID = 4
	o := testOptions(t)
	p := rooted(o, ubuntuSourcesPath)
	writeFile(t, p, []byte(ubuntuSources), 0o640)
	// writeFile's mode is masked by the umask; set it exactly.
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(p, 0, admGID); err != nil {
		t.Fatal(err)
	}
	check := func(when, want string) {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: mode = %v, want 0640", when, fi.Mode().Perm())
		}
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 || st.Gid != admGID {
			t.Errorf("%s: owner = %d:%d, want 0:%d", when, st.Uid, st.Gid, admGID)
		}
		if got := string(readFile(t, p)); got != want {
			t.Errorf("%s: content =\n%s\nwant\n%s", when, got, want)
		}
	}
	mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	check("after --exclusive", exclusiveUbuntuSources())
	mustRun(t, o, "--remove")
	check("after --remove", ubuntuSources)
}

// TestDockerKeepsOwnerAndMode: a 0600 root:root daemon.json keeps its mode
// and owner when mirror-setup adds the mirror and when --remove takes it out
// again.
func TestDockerKeepsOwnerAndMode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown")
	}
	o := testOptions(t)
	p := rooted(o, daemonJSONPath)
	writeFile(t, p, []byte(daemonWithMirror), 0o600)
	// writeFile's mode is masked by the umask; set it exactly.
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(p, 0, 0); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode = %v, want 0600", when, fi.Mode().Perm())
		}
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 || st.Gid != 0 {
			t.Errorf("%s: owner = %d:%d, want 0:0", when, st.Uid, st.Gid)
		}
	}
	mustRun(t, o, "--containers", "--oci", ociArg, "--docker", "dockerhub")
	check("after the setup")
	mustRun(t, o, "--remove")
	check("after --remove")
	if got := string(readFile(t, p)); got != daemonWithMirror {
		t.Errorf("content after --remove = %q", got)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fullSetupArgs set up every part restore undoes: the system files, the
// /etc/environment block, the apt twin with disabled originals and a
// daemon.json change.
var fullSetupArgs = []string{
	"--system-tools", "--hf", "hf", "--apt", ubuntuArgs, "--exclusive",
	"--oci", ociArg, "--docker", "dockerhub",
}

// treeSnapshot is every entry below root: a file's bytes, a link's target,
// "dir" for a directory.
func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			m[rel] = "link:" + target
			return err
		case d.IsDir():
			m[rel] = "dir"
			return nil
		}
		b, err := os.ReadFile(p)
		m[rel] = "file:" + string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// sameTree fails unless the tree below root still matches want.
func sameTree(t *testing.T, root string, want map[string]string) {
	t.Helper()
	got := treeSnapshot(t, root)
	for p, w := range want {
		if g, ok := got[p]; !ok {
			t.Errorf("%s is gone", p)
		} else if g != w {
			t.Errorf("%s =\n%q\nwant\n%q", p, g, w)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("%s appeared", p)
		}
	}
}

// fullSetup runs fullSetupArgs over a host with ubuntu.sources, an
// /etc/environment and a daemon.json of the operator's.
func fullSetup(t *testing.T, o Options) {
	t.Helper()
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	writeFile(t, rooted(o, environmentPath), []byte("PATH=\"/usr/bin:/bin\"\n"), 0o644)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	mustRun(t, o, fullSetupArgs...)
	st := readState(t, o)
	if st["docker_file"] == nil || st["environment"] == nil || st["apt"] == nil {
		t.Fatalf("state = %v, want docker_file, environment and apt recorded", st)
	}
	for _, p := range []string{pipConfPath, uvTomlPath, aptSourcesPath} {
		readFile(t, rooted(o, p))
	}
}

// TestRestoreRefusesUnparsableDaemonJSONBeforeAnyChange: a daemon.json that
// is no longer a JSON object (an operator mid-edit) fails the run before
// restore changes anything: the apt twin, the disabled originals, the
// system files, the /etc/environment block, the backups and state.json all
// stay byte for byte, so the setup status (computed from the state) stays
// true to the host.
//
// A daemon.json over 1 MiB is refused the same way, and both messages name
// the file and say that nothing was changed.
func TestRestoreRefusesUnparsableDaemonJSONBeforeAnyChange(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
		args      []string
		broken    func(configured string) string
	}{
		{"rerun", "is not a plain JSON object file", fullSetupArgs, notAnObject},
		{"remove", "is not a plain JSON object file", []string{"--remove"}, notAnObject},
		{"too large rerun", "is larger than 1 MiB", fullSetupArgs, tooLarge},
		{"too large remove", "is larger than 1 MiB", []string{"--remove"}, tooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			o := testOptions(t)
			fullSetup(t, o)
			configured := string(readFile(t, rooted(o, daemonJSONPath)))
			writeFile(t, rooted(o, daemonJSONPath), []byte(tc.broken(configured)), 0o644)
			before := treeSnapshot(t, o.Root)

			var out bytes.Buffer
			err := Run(o, args, &out)
			if err == nil {
				t.Fatalf("Run(%q) succeeded on a daemon.json it cannot restore: %s", args, out.String())
			}
			if want := daemonJSONPath + " " + tc.msg; exitCode(t, err) != 1 || !strings.Contains(err.Error(), want) ||
				!strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("error = %q, want %q and that nothing was changed", err, want)
			}
			sameTree(t, o.Root, before)
			if strings.Contains(out.String(), "restart the Docker daemon") {
				t.Fatalf("output %q asks for a restart", out.String())
			}

			// After the repair the run goes through.
			writeFile(t, rooted(o, daemonJSONPath), []byte(configured), 0o644)
			mustRun(t, o, args...)
		})
	}
}

// notAnObject is daemon.json cut off before its closing brace.
func notAnObject(configured string) string {
	return strings.TrimSuffix(strings.TrimSpace(configured), "}")
}

// tooLarge is daemon.json padded past maxDaemonJSONBytes (still an object).
func tooLarge(configured string) string {
	return strings.Replace(configured, "{", "{"+strings.Repeat(" ", maxDaemonJSONBytes), 1)
}

// TestRestorePartialFailureMarksStateIncomplete: a restore that fails part
// way (here the re-enable of a disabled original, after nothing else) keeps
// the failed entries and writes the state with "incomplete", so the setup
// status cannot read current although restore already took parts away; the
// next run that restores and applies writes a state without it.
func TestRestorePartialFailureMarksStateIncomplete(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	args := []string{"--system-tools", "--apt", ubuntuArgs, "--exclusive"}
	mustRun(t, o, args...)
	if st := readState(t, o); st["incomplete"] != nil {
		t.Fatalf("state after a clean run = %v, want no incomplete marker", st)
	}
	original := rooted(o, ubuntuSourcesPath)
	renameFile = func(from, to string) error {
		if to == original {
			return errors.New("injected no space left on device")
		}
		return os.Rename(from, to)
	}
	defer func() { renameFile = os.Rename }()
	var out bytes.Buffer
	if err := Run(o, args, &out); err == nil {
		t.Fatal("the run succeeded although the re-enable failed")
	}
	renameFile = os.Rename
	// The system files went with the restore; the state says so.
	absent(t, rooted(o, pipConfPath))
	st := readState(t, o)
	if st["incomplete"] != true {
		t.Fatalf("state after a partial restore = %v, want incomplete", st)
	}
	if st["port"] != float64(defaultPort) || st["system_tools"] != true {
		t.Fatalf("state = %v, want the old setup description kept", st)
	}

	mustRun(t, o, args...)
	if st := readState(t, o); st["incomplete"] != nil {
		t.Fatalf("state after the repair run = %v, want no incomplete marker", st)
	}
	readFile(t, rooted(o, pipConfPath))
}

// TestApplyFailureMarksStateIncomplete: an apply that fails part way (here
// uv.toml, after pip.conf was written: /etc/uv is a file) writes its final
// state with "incomplete", so the setup status cannot read current for a
// setup that is only half there; the next successful run clears it.
func TestApplyFailureMarksStateIncomplete(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, "/etc/uv"), []byte("not a directory\n"), 0o644)
	if err := Run(o, []string{"--system-tools"}, io.Discard); err == nil {
		t.Fatal("Run succeeded although uv.toml could not be written")
	}
	readFile(t, rooted(o, pipConfPath))
	if st := readState(t, o); st["incomplete"] != true || st["system_tools"] != true {
		t.Fatalf("state after a failed apply = %v, want incomplete", st)
	}
	if err := os.Remove(rooted(o, "/etc/uv")); err != nil {
		t.Fatal(err)
	}
	mustRun(t, o, "--system-tools")
	if st := readState(t, o); st["incomplete"] != nil {
		t.Fatalf("state after a successful run = %v, want no incomplete marker", st)
	}
}

// TestApplyJournalStateIsIncomplete: every journal write of apply carries
// "incomplete", so a run killed after a change (here: its final state write
// fails, leaving the last journal state on disk) reads outdated, not
// current; only the final state of a successful apply clears it.
func TestApplyJournalStateIsIncomplete(t *testing.T) {
	o := testOptions(t)
	testHookWriteState = func(final bool) error {
		if final {
			return errors.New("injected kill before the final state")
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	if err := Run(o, []string{"--system-tools", "--oci", ociArg}, io.Discard); err == nil {
		t.Fatal("Run succeeded although the final state write failed")
	}
	testHookWriteState = nil
	if st := readState(t, o); st["incomplete"] != true {
		t.Fatalf("journal state = %v, want incomplete", st)
	}
	mustRun(t, o, "--system-tools", "--oci", ociArg)
	if st := readState(t, o); st["incomplete"] != nil {
		t.Fatalf("final state = %v, want no incomplete marker", st)
	}
}

// TestDockerNotConfiguredRecordsNoDockerOrContainers: when daemon.json is
// not changed -- the edit abandoned because the file changed meanwhile, the
// file not a plain JSON object, or no /etc/docker -- the state records
// neither the --docker source nor, when --containers with --oci asked for
// insecure-registries entries, container access, so the setup status reads
// outdated instead of current.
func TestDockerNotConfiguredRecordsNoDockerOrContainers(t *testing.T) {
	args := []string{"--containers", "--oci", ociArg, "--docker", "dockerhub"}
	check := func(t *testing.T, o Options) {
		t.Helper()
		st := readState(t, o)
		if st["docker"] != nil || st["containers"] != false || st["docker_file"] != nil || st["oci"] == nil {
			t.Fatalf("state = %v, want the oci ports, no docker source, no container access", st)
		}
	}
	t.Run("abandoned", func(t *testing.T) {
		o := testOptions(t)
		writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
		testHookWriteState = func(final bool) error {
			if !final {
				writeFile(t, rooted(o, daemonJSONPath), []byte(`{"debug":true}`), 0o644)
			}
			return nil
		}
		defer func() { testHookWriteState = nil }()
		out := mustRun(t, o, args...)
		testHookWriteState = nil
		if !strings.Contains(out, "changed while mirror-setup was editing it") {
			t.Fatalf("output %q lacks the abandon message", out)
		}
		check(t, o)
	})
	t.Run("abandoned insecure only", func(t *testing.T) {
		o := testOptions(t)
		writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
		testHookWriteState = func(final bool) error {
			if !final {
				writeFile(t, rooted(o, daemonJSONPath), []byte(`{"debug":true}`), 0o644)
			}
			return nil
		}
		defer func() { testHookWriteState = nil }()
		mustRun(t, o, "--containers", "--oci", ociArg)
		testHookWriteState = nil
		check(t, o)
	})
	t.Run("not plain", func(t *testing.T) {
		o := testOptions(t)
		writeFile(t, rooted(o, daemonJSONPath), []byte(`{"registry-mirrors":`), 0o644)
		mustRun(t, o, args...)
		check(t, o)
	})
	t.Run("snap", func(t *testing.T) {
		// docker0 is there, /etc/docker is not, and Docker is the snap
		// package, which reads its own daemon.json: /etc/docker is not made.
		o := testOptions(t)
		if err := os.MkdirAll(rooted(o, "/snap/docker"), 0o755); err != nil {
			t.Fatal(err)
		}
		out := mustRun(t, o, args...)
		if !strings.Contains(out, "/var/snap/docker/current/config/daemon.json") {
			t.Fatalf("output %q does not name the snap's daemon.json", out)
		}
		absent(t, rooted(o, dockerDir))
		check(t, o)
	})
	t.Run("containers without oci keeps its record", func(t *testing.T) {
		// --containers without --oci asks for no daemon.json entry: the
		// early return in applyDocker comes before dockerNotConfigured, so
		// the record stays.
		o := testOptions(t)
		mustRun(t, o, "--containers")
		if st := readState(t, o); st["containers"] != true {
			t.Fatalf("state = %v, want container access recorded", st)
		}
	})
}

// TestRestoreJournalsIncompleteBeforeTheFirstChange: once the up-front
// checks pass, restore writes the state with "incomplete" before it changes
// the first file, so a run killed part way through the restore reads
// outdated; the run that finishes writes a state without it.
func TestRestoreJournalsIncompleteBeforeTheFirstChange(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	args := []string{"--system-tools", "--apt", ubuntuArgs, "--exclusive"}
	mustRun(t, o, args...)
	original := rooted(o, ubuntuSourcesPath)
	var atFirstChange []byte
	renameFile = func(from, to string) error {
		// The re-enable of the disabled original is restore's first change.
		if to == original && atFirstChange == nil {
			atFirstChange = readFile(t, rooted(o, statePath))
		}
		return os.Rename(from, to)
	}
	defer func() { renameFile = os.Rename }()
	mustRun(t, o, args...)
	renameFile = os.Rename
	if !strings.Contains(string(atFirstChange), `"incomplete":true`) {
		t.Fatalf("state at restore's first change = %s, want incomplete", atFirstChange)
	}
	if st := readState(t, o); st["incomplete"] != nil {
		t.Fatalf("final state = %v, want no incomplete marker", st)
	}
}

// TestDockerCreatesEtcDockerWhenDockerRuns: with docker0 present (Docker
// installed) but no /etc/docker, the run creates /etc/docker (0755, recorded
// in created_dirs) and writes daemon.json, so the setup converges instead
// of reading outdated for good; --remove takes both away again.
func TestDockerCreatesEtcDockerWhenDockerRuns(t *testing.T) {
	o := testOptions(t)
	out := mustRun(t, o, "--containers", "--oci", ociArg, "--docker", "dockerhub")
	if !strings.Contains(out, dockerRestartMsg) {
		t.Fatalf("output %q lacks the restart message", out)
	}
	obj := daemonObject(t, o)
	if got := daemonStrings(t, obj, keyMirrors); !slices.Equal(got, []string{"http://127.0.0.1:7481"}) {
		t.Fatalf("registry-mirrors = %v", got)
	}
	if got := daemonStrings(t, obj, keyInsecure); !slices.Equal(got, []string{"172.17.0.1:7481", "172.17.0.1:7482"}) {
		t.Fatalf("insecure-registries = %v", got)
	}
	st := readState(t, o)
	if st["docker"] != "dockerhub" || st["containers"] != true || !slices.Contains(anyStrings(st["created_dirs"]), dockerDir) {
		t.Fatalf("state = %v, want docker, containers and /etc/docker in created_dirs", st)
	}
	if fi, err := os.Stat(rooted(o, dockerDir)); err != nil || !fi.IsDir() {
		t.Fatalf("/etc/docker: %v", err)
	} else if !isWindows() && fi.Mode().Perm() != systemDirMode {
		t.Fatalf("/etc/docker mode = %v, want %v", fi.Mode().Perm(), os.FileMode(systemDirMode))
	}
	mustRun(t, o, "--remove")
	absent(t, rooted(o, dockerDir))
	absent(t, rooted(o, statePath))
}

// TestDockerDirUnusable: a file at /etc/docker is reported as "not a
// directory"; a /etc/docker that cannot be looked at (here a link loop) is
// reported with its own error, not as "not a directory". Either way
// nothing is created and the state records no Docker setup.
func TestDockerDirUnusable(t *testing.T) {
	args := []string{"--oci", ociArg, "--docker", "dockerhub"}
	t.Run("file", func(t *testing.T) {
		o := testOptions(t)
		writeFile(t, rooted(o, dockerDir), []byte("x"), 0o644)
		out := mustRun(t, o, args...)
		if !strings.Contains(out, "mirror-setup: /etc/docker is not a directory; daemon.json not changed") {
			t.Fatalf("output %q lacks the not-a-directory warning", out)
		}
		if st := readState(t, o); st["docker"] != nil {
			t.Fatalf("state = %v, want no docker source", st)
		}
	})
	t.Run("link loop", func(t *testing.T) {
		if isWindows() {
			t.Skip("link loop semantics differ on Windows")
		}
		o := testOptions(t)
		if err := os.MkdirAll(rooted(o, "/etc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("docker", rooted(o, dockerDir)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		out := mustRun(t, o, args...)
		if strings.Contains(out, "is not a directory") || !strings.Contains(out, "mirror-setup: /etc/docker: ") ||
			!strings.Contains(out, "; daemon.json not changed") {
			t.Fatalf("output %q, want the stat error reported as it is", out)
		}
		if st := readState(t, o); st["docker"] != nil {
			t.Fatalf("state = %v, want no docker source", st)
		}
	})
}

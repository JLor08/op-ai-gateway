// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
func TestRestoreRefusesUnparsableDaemonJSONBeforeAnyChange(t *testing.T) {
	for name, args := range map[string][]string{
		"rerun":  fullSetupArgs,
		"remove": {"--remove"},
	} {
		t.Run(name, func(t *testing.T) {
			o := testOptions(t)
			fullSetup(t, o)
			configured := string(readFile(t, rooted(o, daemonJSONPath)))
			broken := strings.TrimSuffix(strings.TrimSpace(configured), "}")
			writeFile(t, rooted(o, daemonJSONPath), []byte(broken), 0o644)
			before := treeSnapshot(t, o.Root)

			var out bytes.Buffer
			err := Run(o, args, &out)
			if err == nil {
				t.Fatalf("Run(%q) succeeded on an unparsable daemon.json: %s", args, out.String())
			}
			if exitCode(t, err) != 1 || !strings.Contains(err.Error(), errDaemonNotPlain.Error()) {
				t.Fatalf("error = %q, want the daemon.json message", err)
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

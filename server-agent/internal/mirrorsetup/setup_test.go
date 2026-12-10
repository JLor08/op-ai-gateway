// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)

// testOptions is a root, Linux run below a temp root with docker0 present.
func testOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		Root:      t.TempDir(),
		Euid:      func() int { return 0 },
		GOOS:      "linux",
		Interface: func(name string) bool { return name == "docker0" },
		Now:       func() time.Time { return fixedNow },
	}
}

func isWindows() bool { return runtime.GOOS == "windows" }

func rooted(o Options, p string) string { return filepath.Join(o.Root, filepath.FromSlash(p)) }

func mustRun(t *testing.T, o Options, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := Run(o, args, &out); err != nil {
		t.Fatalf("Run(%q): %v", args, err)
	}
	return out.String()
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func writeFile(t *testing.T, path string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
}

func readState(t *testing.T, o Options) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(readFile(t, rooted(o, statePath)), &m); err != nil {
		t.Fatalf("state.json: %v", err)
	}
	return m
}

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists (err %v), want absent", path, err)
	}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	var ee *ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("error %v is not an *ExitError", err)
	}
	return ee.Code
}

func TestSetupRefusesNonRoot(t *testing.T) {
	o := testOptions(t)
	o.Euid = func() int { return 1000 }
	err := Run(o, []string{"--system-tools"}, io.Discard)
	if err == nil || err.Error() != "mirror-setup must run as root (sudo)" || exitCode(t, err) != 1 {
		t.Fatalf("err = %v, want the root refusal with exit 1", err)
	}
	absent(t, rooted(o, statePath))
	absent(t, rooted(o, pipConfPath))
}

func TestSetupRefusesNonLinux(t *testing.T) {
	for _, goos := range []string{"windows", "darwin"} {
		o := testOptions(t)
		o.GOOS = goos
		err := Run(o, []string{"--system-tools"}, io.Discard)
		if err == nil || err.Error() != "mirror-setup runs on Linux only" || exitCode(t, err) != 1 {
			t.Fatalf("%s: err = %v, want the Linux-only refusal with exit 1", goos, err)
		}
		absent(t, rooted(o, statePath))
	}
}

func TestSetupRefusesLaterPhaseFlags(t *testing.T) {
	cases := map[string][]string{
		"apt":                    {"--apt", "ubuntu"},
		"oci":                    {"--oci=dockerhub"},
		"docker":                 {"--docker"},
		"exclusive":              {"-exclusive"},
		"apt-ignore-valid-until": {"--system-tools", "--apt-ignore-valid-until"},
	}
	for flag, args := range cases {
		o := testOptions(t)
		err := Run(o, args, io.Discard)
		want := "mirror-setup: --" + flag + " is not supported by this agent version"
		if err == nil || err.Error() != want || exitCode(t, err) != 2 {
			t.Fatalf("%v: err = %v, want %q with exit 2", args, err, want)
		}
		absent(t, rooted(o, statePath))
		absent(t, rooted(o, pipConfPath))
	}
}

func TestSetupRefusesBadArguments(t *testing.T) {
	cases := [][]string{
		{"--port", "80"},
		{"--port", "65536"},
		{"--pypi", "Bad_Name"},
		{"--pypi", "files"},
		{"--pypi-extra", "pytorch,v1"},
		{"--pypi-extra", "pytorch,,cu"},
		{"--pypi-extra", "pytorch,pytorch"},
		{"--pypi", "pypi", "--pypi-extra", "pypi"},
		{"--remove", "--system-tools"},
		{"stray"},
		{"--unknown"},
	}
	for _, args := range cases {
		o := testOptions(t)
		err := Run(o, args, io.Discard)
		if err == nil || exitCode(t, err) != 2 {
			t.Fatalf("%v: err = %v, want a usage error (exit 2)", args, err)
		}
		absent(t, rooted(o, statePath))
	}
}

func TestSetupSystemToolsWritesFilesAndState(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools", "--port", "7490", "--pypi", "pypi", "--pypi-extra", "pytorch-cu128,internal")

	profile := clientcfg.Profile{Host: "127.0.0.1", Port: 7490, PyPI: []clientcfg.PySource{
		{Name: "pypi", Primary: true}, {Name: "pytorch-cu128"}, {Name: "internal"},
	}}
	if got, want := readFile(t, rooted(o, pipConfPath)), clientcfg.PipConf(profile); !bytes.Equal(got, want) {
		t.Fatalf("pip.conf =\n%s\nwant\n%s", got, want)
	}
	if got, want := readFile(t, rooted(o, uvTomlPath)), clientcfg.UVToml(profile); !bytes.Equal(got, want) {
		t.Fatalf("uv.toml =\n%s\nwant\n%s", got, want)
	}

	raw := readFile(t, rooted(o, statePath))
	want := `{"version":1,"port":7490,"system_tools":true,"containers":false,"pypi":"pypi",` +
		`"pypi_extra":["pytorch-cu128","internal"],` +
		`"files":[{"path":"/etc/pip.conf"},{"path":"/etc/uv/uv.toml"}],"created_dirs":["/etc/uv"],"at":"2026-12-10T09:30:00Z"}`
	if strings.TrimSpace(string(raw)) != want {
		t.Fatalf("state.json =\n%s\nwant\n%s", raw, want)
	}
	fi, err := os.Stat(rooted(o, statePath))
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); !isWindows() && mode != 0o644 {
		t.Fatalf("state.json mode = %v, want 0644", mode)
	}
}

func TestSetupWithoutSystemToolsWritesOnlyState(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o)
	st := readState(t, o)
	if st["system_tools"] != false || st["port"] != float64(7480) || st["pypi"] != "pypi" {
		t.Fatalf("state = %v", st)
	}
	if files, ok := st["files"].([]any); !ok || len(files) != 0 {
		t.Fatalf("files = %v, want []", st["files"])
	}
	if extra, ok := st["pypi_extra"].([]any); !ok || len(extra) != 0 {
		t.Fatalf("pypi_extra = %v, want []", st["pypi_extra"])
	}
	absent(t, rooted(o, pipConfPath))
	absent(t, rooted(o, uvTomlPath))
}

func TestSetupBacksUpUserFileAndRemoveRestores(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\nindex-url = https://example.test/simple/\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o600)

	mustRun(t, o, "--system-tools")

	if got := readFile(t, rooted(o, pipConfPath)); !clientcfg.Managed(got) {
		t.Fatalf("pip.conf not replaced by the managed file:\n%s", got)
	}
	st := readState(t, o)
	files := st["files"].([]any)
	pip := files[0].(map[string]any)
	backup, _ := pip["backup"].(string)
	if pip["path"] != "/etc/pip.conf" || !strings.HasPrefix(backup, "/etc/op-ai-mirror/backup/") {
		t.Fatalf("files[0] = %v, want /etc/pip.conf with a backup below /etc/op-ai-mirror/backup/", pip)
	}
	if _, has := files[1].(map[string]any)["backup"]; has {
		t.Fatalf("files[1] = %v, want no backup (uv.toml did not exist)", files[1])
	}
	if got := readFile(t, rooted(o, backup)); !bytes.Equal(got, userPip) {
		t.Fatalf("backup = %q, want the user's file", got)
	}

	mustRun(t, o, "--remove")

	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
		t.Fatalf("restored pip.conf = %q, want the user's bytes", got)
	}
	if fi, err := os.Stat(rooted(o, pipConfPath)); err != nil || (!isWindows() && fi.Mode().Perm() != 0o600) {
		t.Fatalf("restored pip.conf mode: %v %v, want 0600", fi, err)
	}
	absent(t, rooted(o, uvTomlPath))
	absent(t, rooted(o, statePath))
	absent(t, rooted(o, backup))
}

func TestSetupRerunIsIdempotent(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\ntimeout = 5\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o644)
	args := []string{"--system-tools", "--containers", "--pypi-extra", "pytorch"}

	mustRun(t, o, args...)
	snapshot := func() map[string][]byte {
		m := map[string][]byte{}
		_ = filepath.WalkDir(o.Root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				m[p] = readFile(t, p)
			}
			return nil
		})
		return m
	}
	first := snapshot()
	mustRun(t, o, args...)
	second := snapshot()
	if len(first) != len(second) {
		t.Fatalf("rerun changed the file set: %d vs %d files", len(first), len(second))
	}
	for p, b := range first {
		if !bytes.Equal(second[p], b) {
			t.Fatalf("rerun changed %s:\n%s\nvs\n%s", p, b, second[p])
		}
	}

	// A later --remove still restores the user's original file.
	mustRun(t, o, "--remove")
	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
		t.Fatalf("after rerun and --remove pip.conf = %q, want the user's bytes", got)
	}
}

func TestSetupChangedFlagsRestoreFirst(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools")
	mustRun(t, o, "--port", "7481")
	absent(t, rooted(o, pipConfPath))
	absent(t, rooted(o, uvTomlPath))
	st := readState(t, o)
	if st["port"] != float64(7481) || st["system_tools"] != false {
		t.Fatalf("state = %v", st)
	}
}

func TestSetupContainersNeedsDocker0(t *testing.T) {
	o := testOptions(t)
	o.Interface = func(string) bool { return false }
	err := Run(o, []string{"--containers"}, io.Discard)
	if err == nil || err.Error() != "docker0 not found; is Docker installed?" || exitCode(t, err) != 1 {
		t.Fatalf("err = %v, want the docker0 refusal with exit 1", err)
	}
	absent(t, rooted(o, statePath))

	o.Interface = func(name string) bool { return name == "docker0" }
	mustRun(t, o, "--containers")
	if st := readState(t, o); st["containers"] != true {
		t.Fatalf("containers = %v, want true", st["containers"])
	}
}

func TestSetupRemoveWithoutStateIsANoOp(t *testing.T) {
	o := testOptions(t)
	if out := mustRun(t, o, "--remove"); !strings.Contains(out, "nothing to remove") {
		t.Fatalf("output %q", out)
	}
	absent(t, rooted(o, statePath))
}

func TestSetupRemoveKeepsAFileTheUserTookOver(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\ntimeout = 5\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o644)
	mustRun(t, o, "--system-tools")
	backup := readState(t, o)["files"].([]any)[0].(map[string]any)["backup"].(string)

	// The user removes the marker line: the file is theirs now.
	edited := []byte("[global]\ntimeout = 9\n")
	writeFile(t, rooted(o, pipConfPath), edited, 0o644)

	mustRun(t, o, "--remove")
	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, edited) {
		t.Fatalf("pip.conf = %q, want the user's edit kept", got)
	}
	if got := readFile(t, rooted(o, backup)); !bytes.Equal(got, userPip) {
		t.Fatalf("backup = %q, want it kept", got)
	}
	absent(t, rooted(o, statePath))

	// A new setup backs the edit up beside the kept backup, never over it.
	mustRun(t, o, "--system-tools")
	files := readState(t, o)["files"].([]any)
	second := files[0].(map[string]any)["backup"].(string)
	if second == backup {
		t.Fatalf("second backup reuses %s", backup)
	}
	if got := readFile(t, rooted(o, backup)); !bytes.Equal(got, userPip) {
		t.Fatalf("first backup overwritten: %q", got)
	}
	if got := readFile(t, rooted(o, second)); !bytes.Equal(got, edited) {
		t.Fatalf("second backup = %q, want the edit", got)
	}
}

func TestSetupRefusesAStateNamingForeignPaths(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, "/etc/passwd"), []byte("root:x:0:0\n"), 0o644)
	bad := `{"version":1,"port":7480,"system_tools":true,"containers":false,"pypi":"pypi","pypi_extra":[],` +
		`"files":[{"path":"/etc/passwd"}],"at":"2026-12-10T09:30:00Z"}`
	writeFile(t, rooted(o, statePath), []byte(bad), 0o644)
	err := Run(o, []string{"--remove"}, io.Discard)
	if err == nil || exitCode(t, err) != 1 {
		t.Fatalf("err = %v, want exit 1", err)
	}
	if got := readFile(t, rooted(o, "/etc/passwd")); string(got) != "root:x:0:0\n" {
		t.Fatalf("/etc/passwd touched: %q", got)
	}
}

func TestMainPrintsTheMessageAndExitCode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"--docker"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if got := stderr.String(); got != "mirror-setup: --docker is not supported by this agent version\n" {
		t.Fatalf("stderr = %q", got)
	}
}

// writeJournal writes a state.json naming pip.conf with a backup, as a run
// killed right after its journal write leaves it.
func writeJournal(t *testing.T, o Options) {
	t.Helper()
	st := `{"version":1,"port":7480,"system_tools":true,"containers":false,"pypi":"pypi","pypi_extra":[],` +
		`"files":[{"path":"/etc/pip.conf","backup":"/etc/op-ai-mirror/backup/pip.conf"}],"at":"2026-12-10T09:30:00Z"}`
	writeFile(t, rooted(o, statePath), []byte(st), 0o644)
}

// TestSetupJournalsBeforeTheBackup: the state names the backup before the
// operator's file moves.
func TestSetupJournalsBeforeTheBackup(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\ntimeout = 5\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o644)
	checked := false
	testHookWriteState = func(final bool) error {
		if final || checked {
			return nil
		}
		checked = true
		if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
			t.Errorf("the operator's file moved before the journal write")
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	mustRun(t, o, "--system-tools")
	if !checked {
		t.Fatal("no journal write before the change")
	}
}

// TestSetupFinalStateFailureStillRestores: when the final state write fails
// after a backup, the journal still names it and --remove restores the
// operator's bytes.
func TestSetupFinalStateFailureStillRestores(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\nindex-url = https://token@example.test/simple/\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o600)
	testHookWriteState = func(final bool) error {
		if final {
			return errors.New("no space left on device")
		}
		return nil
	}
	err := Run(o, []string{"--system-tools"}, io.Discard)
	testHookWriteState = nil
	if err == nil || exitCode(t, err) != 1 {
		t.Fatalf("err = %v, want exit 1", err)
	}
	if got := readFile(t, rooted(o, pipConfPath)); !clientcfg.Managed(got) {
		t.Fatalf("pip.conf = %q, want the managed file", got)
	}
	mustRun(t, o, "--remove")
	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
		t.Fatalf("restored pip.conf = %q, want the operator's bytes", got)
	}
	absent(t, rooted(o, uvTomlPath))
	absent(t, rooted(o, statePath))
}

// TestSetupJournalWithoutTheBackupKeepsTheFile: a journal whose backup was
// never made (killed before the move) leaves the operator's file in place.
func TestSetupJournalWithoutTheBackupKeepsTheFile(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\ntimeout = 5\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o644)
	writeJournal(t, o)
	mustRun(t, o, "--remove")
	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
		t.Fatalf("pip.conf = %q, want the operator's file untouched", got)
	}
	absent(t, rooted(o, statePath))
}

// TestSetupJournalWithTheBackupOnlyRestores: a journal whose backup was made
// but whose managed file was never written (killed in between) gets the
// backup back.
func TestSetupJournalWithTheBackupOnlyRestores(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\ntimeout = 5\n")
	writeFile(t, rooted(o, "/etc/op-ai-mirror/backup/pip.conf"), userPip, 0o644)
	writeJournal(t, o)
	mustRun(t, o, "--remove")
	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
		t.Fatalf("pip.conf = %q, want the backup", got)
	}
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/pip.conf"))
}

// TestSetupSymlinkIsMovedAndRestoredAsALink: a link at /etc/pip.conf is
// backed up as the link itself and comes back as the same link.
func TestSetupSymlinkIsMovedAndRestoredAsALink(t *testing.T) {
	o := testOptions(t)
	target := rooted(o, "/opt/conf/pip.conf")
	writeFile(t, target, []byte("[global]\n"), 0o644)
	if err := os.MkdirAll(filepath.Dir(rooted(o, pipConfPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, rooted(o, pipConfPath)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	mustRun(t, o, "--system-tools")
	if fi, err := os.Lstat(rooted(o, pipConfPath)); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("pip.conf after setup: %v %v, want the managed regular file", fi, err)
	}
	if got := readFile(t, target); string(got) != "[global]\n" {
		t.Fatalf("the link target was written through: %q", got)
	}
	mustRun(t, o, "--remove")
	got, err := os.Readlink(rooted(o, pipConfPath))
	if err != nil || got != target {
		t.Fatalf("restored pip.conf: link to %q (%v), want a link to %q", got, err, target)
	}
}

// TestSetupBackupMissingAtRestore: a backup deleted in between leaves the
// path without the managed file, and the run succeeds.
func TestSetupBackupMissingAtRestore(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, pipConfPath), []byte("[global]\n"), 0o644)
	mustRun(t, o, "--system-tools")
	backup := readState(t, o)["files"].([]any)[0].(map[string]any)["backup"].(string)
	if err := os.Remove(rooted(o, backup)); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, o, "--remove"); !strings.Contains(out, "is gone") {
		t.Fatalf("output %q, want the missing backup named", out)
	}
	absent(t, rooted(o, pipConfPath))
	absent(t, rooted(o, statePath))
}

// TestSetupPutBackRenameFallback: without hard links the backup is renamed
// back, byte for byte.
func TestSetupPutBackRenameFallback(t *testing.T) {
	o := testOptions(t)
	userPip := []byte("[global]\ntimeout = 5\n")
	writeFile(t, rooted(o, pipConfPath), userPip, 0o640)
	mustRun(t, o, "--system-tools")
	backup := readState(t, o)["files"].([]any)[0].(map[string]any)["backup"].(string)
	linkFile = func(string, string) error { return errors.New("operation not supported") }
	defer func() { linkFile = os.Link }()
	mustRun(t, o, "--remove")
	if got := readFile(t, rooted(o, pipConfPath)); !bytes.Equal(got, userPip) {
		t.Fatalf("pip.conf = %q, want the operator's bytes", got)
	}
	absent(t, rooted(o, backup))
}

// TestSetupRemovesTheDirectoryItCreated: /etc/uv created by mirror-setup is
// recorded and removed by --remove; one the operator had stays, unrecorded;
// a created one the operator filled meanwhile stays too.
func TestSetupRemovesTheDirectoryItCreated(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools")
	if dirs, _ := readState(t, o)["created_dirs"].([]any); len(dirs) != 1 || dirs[0] != "/etc/uv" {
		t.Fatalf("created_dirs = %v, want [/etc/uv]", readState(t, o)["created_dirs"])
	}
	mustRun(t, o, "--remove")
	absent(t, rooted(o, "/etc/uv"))

	// The operator's own /etc/uv is neither recorded nor removed.
	if err := os.MkdirAll(rooted(o, "/etc/uv"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(t, o, "--system-tools")
	if _, has := readState(t, o)["created_dirs"]; has {
		t.Fatalf("an existing /etc/uv was recorded as created: %v", readState(t, o))
	}
	mustRun(t, o, "--remove")
	if fi, err := os.Stat(rooted(o, "/etc/uv")); err != nil || !fi.IsDir() {
		t.Fatalf("the operator's /etc/uv was removed: %v", err)
	}

	// A created /etc/uv the operator put a file into stays.
	o = testOptions(t)
	mustRun(t, o, "--system-tools")
	writeFile(t, rooted(o, "/etc/uv/other.toml"), []byte("x\n"), 0o644)
	if out := mustRun(t, o, "--remove"); !strings.Contains(out, "kept /etc/uv (not empty)") {
		t.Fatalf("output %q", out)
	}
	if got := readFile(t, rooted(o, "/etc/uv/other.toml")); string(got) != "x\n" {
		t.Fatalf("other.toml = %q", got)
	}
}

// TestSetupReadsAStateWithoutCreatedDirs: a state of an earlier run (no
// created_dirs) still parses and restores.
func TestSetupReadsAStateWithoutCreatedDirs(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools")
	st := `{"version":1,"port":7480,"system_tools":true,"containers":false,"pypi":"pypi","pypi_extra":[],` +
		`"files":[{"path":"/etc/pip.conf"},{"path":"/etc/uv/uv.toml"}],"at":"2026-12-10T09:30:00Z"}`
	writeFile(t, rooted(o, statePath), []byte(st), 0o644)
	mustRun(t, o, "--remove")
	absent(t, rooted(o, pipConfPath))
	absent(t, rooted(o, uvTomlPath))
	absent(t, rooted(o, statePath))
}

// TestSetupRefusesAStateNamingAForeignDirectory: created_dirs may only name
// /etc/uv.
func TestSetupRefusesAStateNamingAForeignDirectory(t *testing.T) {
	o := testOptions(t)
	if err := os.MkdirAll(rooted(o, "/etc/ssl"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := `{"version":1,"port":7480,"system_tools":false,"containers":false,"pypi":"pypi","pypi_extra":[],` +
		`"files":[],"created_dirs":["/etc/ssl"],"at":"2026-12-10T09:30:00Z"}`
	writeFile(t, rooted(o, statePath), []byte(st), 0o644)
	if err := Run(o, []string{"--remove"}, io.Discard); err == nil || exitCode(t, err) != 1 {
		t.Fatalf("err = %v, want exit 1", err)
	}
	if _, err := os.Stat(rooted(o, "/etc/ssl")); err != nil {
		t.Fatalf("/etc/ssl touched: %v", err)
	}
}

// TestSetupFollowsASymlinkedUVDirectory: an operator's /etc/uv that links to
// a directory is used as it is (not recorded as created); a link in
// mirror-setup's own tree is refused.
func TestSetupFollowsASymlinkedUVDirectory(t *testing.T) {
	o := testOptions(t)
	real := rooted(o, "/srv/uv-config")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rooted(o, "/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, rooted(o, "/etc/uv")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	mustRun(t, o, "--system-tools")
	if got := readFile(t, filepath.Join(real, "uv.toml")); !clientcfg.Managed(got) {
		t.Fatalf("uv.toml in the link target = %q", got)
	}
	if _, has := readState(t, o)["created_dirs"]; has {
		t.Fatal("the linked /etc/uv was recorded as created")
	}
	mustRun(t, o, "--remove")
	if fi, err := os.Lstat(rooted(o, "/etc/uv")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the /etc/uv link did not stay: %v %v", fi, err)
	}

	o = testOptions(t)
	elsewhere := rooted(o, "/srv/mirror-state")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rooted(o, "/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, rooted(o, stateDir)); err != nil {
		t.Fatal(err)
	}
	if err := Run(o, nil, io.Discard); err == nil || exitCode(t, err) != 1 {
		t.Fatalf("err = %v, want a refusal of the linked state directory", err)
	}
	absent(t, filepath.Join(elsewhere, "state.json"))
}

// TestSetupKeepsAnOperatorLinkInPlaceOfTheCreatedDirectory: once the
// operator replaced the /etc/uv mirror-setup created with a link to their
// own directory, --remove leaves the link and its target alone.
func TestSetupKeepsAnOperatorLinkInPlaceOfTheCreatedDirectory(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools")
	theirs := rooted(o, "/srv/uv")
	writeFile(t, filepath.Join(theirs, "uv.toml"), []byte("# theirs\n"), 0o644)
	if err := os.Remove(rooted(o, uvTomlPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rooted(o, "/etc/uv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(theirs, rooted(o, "/etc/uv")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	out := mustRun(t, o, "--remove")
	if !strings.Contains(out, "kept /etc/uv (no longer the directory mirror-setup created)") {
		t.Fatalf("output %q", out)
	}
	if got, err := os.Readlink(rooted(o, "/etc/uv")); err != nil || got != theirs {
		t.Fatalf("/etc/uv link = %q, %v; want it kept", got, err)
	}
	if got := readFile(t, filepath.Join(theirs, "uv.toml")); string(got) != "# theirs\n" {
		t.Fatalf("link target file = %q", got)
	}
	absent(t, rooted(o, statePath))
}

// TestSetupToleratesADirectoryAppearingBeforeMkdir: a directory created
// between the Lstat and the Mkdir is used, not recorded as created.
func TestSetupToleratesADirectoryAppearingBeforeMkdir(t *testing.T) {
	o := testOptions(t)
	if err := os.MkdirAll(rooted(o, "/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	mkdir = func(name string, perm os.FileMode) error {
		if filepath.Base(name) == "uv" {
			if err := os.Mkdir(name, 0o755); err != nil {
				return err
			}
			return os.ErrExist
		}
		return os.Mkdir(name, perm)
	}
	defer func() { mkdir = os.Mkdir }()
	mustRun(t, o, "--system-tools")
	if !clientcfg.Managed(readFile(t, rooted(o, uvTomlPath))) {
		t.Fatal("uv.toml not written")
	}
	if _, has := readState(t, o)["created_dirs"]; has {
		t.Fatal("a directory that appeared meanwhile was recorded as created")
	}
}

const envBlockFmt = "# BEGIN op-ai-server-agent mirror\n" +
	"HF_ENDPOINT=http://127.0.0.1:%d/%s\n" +
	"HF_HUB_DISABLE_XET=1\n" +
	"# END op-ai-server-agent mirror\n"

func envBlock(port int, hf string) string { return fmt.Sprintf(envBlockFmt, port, hf) }

func TestHFFlagWritesEnvironmentBlock(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, environmentPath), []byte("PATH=\"/usr/bin\"\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	got := string(readFile(t, rooted(o, environmentPath)))
	if want := "PATH=\"/usr/bin\"\n" + envBlock(7480, "hf"); got != want {
		t.Fatalf("/etc/environment = %q, want %q", got, want)
	}
	if !isWindows() {
		fi, err := os.Stat(rooted(o, environmentPath))
		if err != nil || fi.Mode().Perm() != 0o644 {
			t.Fatalf("mode = %v (err %v), want 0644", fi.Mode().Perm(), err)
		}
	}
	st := readState(t, o)
	env, _ := st["environment"].(map[string]any)
	if env["backup"] != "/etc/op-ai-mirror/backup/environment" || st["hf"] != "hf" {
		t.Fatalf("state = %v, want hf and the environment backup", st)
	}
	// A state recording the /etc/environment block is version 2: an older
	// binary refuses it instead of restoring the files but not the block.
	if st["version"] != float64(2) {
		t.Fatalf("state version = %v, want 2", st["version"])
	}
	if b := readFile(t, rooted(o, "/etc/op-ai-mirror/backup/environment")); string(b) != "PATH=\"/usr/bin\"\n" {
		t.Fatalf("backup = %q", b)
	}
}

func TestHFMissingEnvironmentFileIsCreated(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools", "--hf", "hf", "--port", "7500")
	if got, want := string(readFile(t, rooted(o, environmentPath))), envBlock(7500, "hf"); got != want {
		t.Fatalf("/etc/environment = %q, want %q", got, want)
	}
	if env, _ := readState(t, o)["environment"].(map[string]any); env == nil || env["backup"] != nil {
		t.Fatalf("state environment = %v, want an entry without backup", env)
	}
	mustRun(t, o, "--remove")
	absent(t, rooted(o, environmentPath))
}

func TestHFRemoveRestoresOtherEdits(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, environmentPath), []byte("PATH=\"/usr/bin\"\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	p := rooted(o, environmentPath)
	writeFile(t, p, append(readFile(t, p), "LANG=C.UTF-8\n"...), 0o644)
	mustRun(t, o, "--remove")
	if got, want := string(readFile(t, p)), "PATH=\"/usr/bin\"\nLANG=C.UTF-8\n"; got != want {
		t.Fatalf("/etc/environment = %q, want %q", got, want)
	}
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/environment"))
}

func TestHFRerunDoesNotStack(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, environmentPath), []byte("PATH=\"/usr/bin\"\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	mustRun(t, o, "--system-tools", "--hf", "hf2")
	got := string(readFile(t, rooted(o, environmentPath)))
	if want := "PATH=\"/usr/bin\"\n" + envBlock(7480, "hf2"); got != want {
		t.Fatalf("/etc/environment = %q, want %q", got, want)
	}
}

func TestHFOperatorLineLeftAlone(t *testing.T) {
	for _, line := range []string{"HF_ENDPOINT=https://x\n", "export HF_HUB_DISABLE_XET=0\n"} {
		o := testOptions(t)
		writeFile(t, rooted(o, environmentPath), []byte(line), 0o644)
		out := mustRun(t, o, "--system-tools", "--hf", "hf")
		if got := string(readFile(t, rooted(o, environmentPath))); got != line {
			t.Fatalf("/etc/environment = %q, want %q unchanged", got, line)
		}
		if !strings.Contains(out, "is already set in /etc/environment; not changed") {
			t.Fatalf("output %q lacks the warning", out)
		}
		if _, ok := readState(t, o)["environment"]; ok {
			t.Fatal("state records an environment entry")
		}
		absent(t, rooted(o, "/etc/op-ai-mirror/backup/environment"))
	}
}

func TestNoPyPI(t *testing.T) {
	o := testOptions(t)
	mustRun(t, o, "--system-tools", "--no-pypi", "--hf", "hf")
	absent(t, rooted(o, pipConfPath))
	absent(t, rooted(o, uvTomlPath))
	if st := readState(t, o); st["pypi"] != "" {
		t.Fatalf("state pypi = %v, want empty", st["pypi"])
	}
	for _, args := range [][]string{{"--no-pypi", "--pypi", "x"}, {"--no-pypi", "--pypi-extra", "a"}, {"--hf", "Bad_Name"}} {
		if err := Run(testOptions(t), args, io.Discard); err == nil || exitCode(t, err) != 2 {
			t.Fatalf("%v: err = %v, want exit 2", args, err)
		}
	}
}

func TestHFNewlineAddedIsTakenAway(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("PATH=x"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	if got, want := string(readFile(t, p)), "PATH=x\n"+envBlock(7480, "hf"); got != want {
		t.Fatalf("/etc/environment = %q, want %q", got, want)
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, p)); got != "PATH=x" {
		t.Fatalf("/etc/environment after remove = %q, want the original bytes", got)
	}
}

func TestHFNewlineKeptWhenTextFollowsTheBlock(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("PATH=x"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	writeFile(t, p, append(readFile(t, p), "LANG=C\n"...), 0o644)
	mustRun(t, o, "--remove")
	if got := string(readFile(t, p)); got != "PATH=x\nLANG=C\n" {
		t.Fatalf("/etc/environment after remove = %q", got)
	}
}

func TestHFCRLFContentKeptByteForByte(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("A=1\r\nB=2\r\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	mustRun(t, o, "--remove")
	if got := string(readFile(t, p)); got != "A=1\r\nB=2\r\n" {
		t.Fatalf("/etc/environment after remove = %q", got)
	}
}

func TestHFStrayBlockWithoutStateIsReplaced(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	stray := "A=1\n" + envBlock(7480, "old") + "B=2\n"
	writeFile(t, p, []byte(stray), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	if got, want := string(readFile(t, p)), "A=1\nB=2\n"+envBlock(7480, "hf"); got != want {
		t.Fatalf("/etc/environment = %q, want %q", got, want)
	}
	if got := string(readFile(t, rooted(o, "/etc/op-ai-mirror/backup/environment"))); got != stray {
		t.Fatalf("backup = %q, want the stray original", got)
	}
}

func TestHFPartialMarkerIsReported(t *testing.T) {
	for _, content := range []string{
		"A=1\n# BEGIN op-ai-server-agent mirror\nHF_ENDPOINT=http://x\n",
		"A=1\nHF_ENDPOINT=http://x\n# END op-ai-server-agent mirror\n",
	} {
		o := testOptions(t)
		p := rooted(o, environmentPath)
		writeFile(t, p, []byte(content), 0o644)
		out := mustRun(t, o, "--system-tools", "--hf", "hf")
		if !strings.Contains(out, "incomplete") || strings.Contains(out, "is already set") {
			t.Fatalf("output %q, want the incomplete-block message", out)
		}
		if got := string(readFile(t, p)); got != content {
			t.Fatalf("/etc/environment = %q, want unchanged", got)
		}
		if _, ok := readState(t, o)["environment"]; ok {
			t.Fatal("state records an environment entry")
		}
	}
}

func TestHFJournalFailureLeavesFileAndNoBackup(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("A=1\n"), 0o644)
	testHookWriteState = func(final bool) error {
		if !final {
			return errors.New("journal failed")
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	if err := Run(o, []string{"--system-tools", "--hf", "hf"}, io.Discard); err == nil {
		t.Fatal("Run succeeded, want the journal failure")
	}
	if got := string(readFile(t, p)); got != "A=1\n" {
		t.Fatalf("/etc/environment = %q, want unchanged", got)
	}
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/environment"))
	if _, ok := readState(t, o)["environment"]; ok {
		t.Fatal("state records an environment entry")
	}
}

func TestHFRemoveKeepsBackupWhenBlockIsGone(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("A=1\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	writeFile(t, p, []byte("A=1\nC=3\n"), 0o644)
	out := mustRun(t, o, "--remove")
	if got := string(readFile(t, p)); got != "A=1\nC=3\n" {
		t.Fatalf("/etc/environment = %q, want unchanged", got)
	}
	if !strings.Contains(out, "/etc/op-ai-mirror/backup/environment") {
		t.Fatalf("output %q does not name the kept backup", out)
	}
	if got := string(readFile(t, rooted(o, "/etc/op-ai-mirror/backup/environment"))); got != "A=1\n" {
		t.Fatalf("backup = %q, want kept", got)
	}
	// The state is gone and the non-empty backup directory stays.
	absent(t, rooted(o, statePath))
}

func TestHFRemoveDropsIdenticalBackupWithoutBlock(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, environmentPath)
	writeFile(t, p, []byte("A=1\n"), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	writeFile(t, p, []byte("A=1\n"), 0o644)
	mustRun(t, o, "--remove")
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/environment"))
}

// TestReadStateVersions: a state of version 1 or 2 is read (and removed); a
// later version is not a setup state of this agent.
func TestReadStateVersions(t *testing.T) {
	for _, v := range []int{1, 2} {
		o := testOptions(t)
		raw, _ := json.Marshal(map[string]any{"version": v, "port": 7480, "files": []any{}, "environment": map[string]any{"backup": "/etc/op-ai-mirror/backup/environment"}})
		writeFile(t, rooted(o, statePath), raw, 0o644)
		mustRun(t, o, "--remove")
	}
	o := testOptions(t)
	writeFile(t, rooted(o, statePath), []byte(`{"version":3,"port":7480,"files":[]}`), 0o644)
	if err := Run(o, []string{"--remove"}, io.Discard); err == nil || !strings.Contains(err.Error(), "not a setup state of this agent") {
		t.Fatalf("version 3: err = %v, want a refusal", err)
	}
}

func TestReadStateRefusesForeignEnvironmentBackup(t *testing.T) {
	for _, bk := range []string{"/etc/shadow", "/etc/op-ai-mirror/backup/pip.conf", "/etc/op-ai-mirror/backup/environment.x", "/etc/op-ai-mirror/backup/sub/environment"} {
		o := testOptions(t)
		st := map[string]any{"version": 1, "port": 7480, "files": []any{}, "environment": map[string]any{"backup": bk}}
		raw, _ := json.Marshal(st)
		writeFile(t, rooted(o, statePath), raw, 0o644)
		if err := Run(o, []string{"--remove"}, io.Discard); err == nil || !strings.Contains(err.Error(), "does not manage") {
			t.Fatalf("backup %q: err = %v, want a refusal", bk, err)
		}
	}
	o := testOptions(t)
	raw, _ := json.Marshal(map[string]any{"version": 1, "port": 7480, "files": []any{}, "environment": map[string]any{"backup": "/etc/op-ai-mirror/backup/environment.2"}})
	writeFile(t, rooted(o, statePath), raw, 0o644)
	mustRun(t, o, "--remove")
}

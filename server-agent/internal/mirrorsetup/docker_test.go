// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	daemonWithMirror = `{"log-driver":"journald","registry-mirrors":["https://m.example"]}`
	dockerRestartMsg = "mirror-setup: docker: restart the Docker daemon to use the mirror (for example systemctl restart docker)"
	dockerBadFileMsg = "mirror-setup: /etc/docker/daemon.json is not a plain JSON object file; not changed"
	dockerBackupPath = "/etc/op-ai-mirror/backup/daemon.json"
	ociArg           = "dockerhub=7481,ghcr=7482"
)

// daemonObject parses daemon.json as an object of raw values.
func daemonObject(t *testing.T, o Options) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(readFile(t, rooted(o, daemonJSONPath)), &obj); err != nil {
		t.Fatalf("daemon.json: %v", err)
	}
	return obj
}

// daemonStrings is the array of strings at key (nil when absent).
func daemonStrings(t *testing.T, obj map[string]json.RawMessage, key string) []string {
	t.Helper()
	raw, ok := obj[key]
	if !ok {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return out
}

// dockerFileState is the state's docker_file record (nil when absent).
func dockerFileState(t *testing.T, o Options) map[string]any {
	t.Helper()
	d, _ := readState(t, o)["docker_file"].(map[string]any)
	return d
}

// anyStrings converts a decoded JSON array to strings.
func anyStrings(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, e := range list {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

func mkdirDocker(t *testing.T, o Options) {
	t.Helper()
	if err := os.MkdirAll(rooted(o, "/etc/docker"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDockerMirrorPrepended(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	out := mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")

	const want = "{\n  \"log-driver\": \"journald\",\n  \"registry-mirrors\": [\n" +
		"    \"http://127.0.0.1:7481\",\n    \"https://m.example\"\n  ]\n}\n"
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != want {
		t.Fatalf("daemon.json =\n%s\nwant\n%s", got, want)
	}
	if !strings.Contains(out, dockerRestartMsg) {
		t.Fatalf("output %q lacks the restart message", out)
	}
	st := readState(t, o)
	if st["version"] != float64(3) || st["docker"] != "dockerhub" {
		t.Fatalf("state = %v", st)
	}
	oci, _ := json.Marshal(st["oci"])
	if string(oci) != `[{"name":"dockerhub","port":7481},{"name":"ghcr","port":7482}]` {
		t.Fatalf("oci = %s", oci)
	}
	d := dockerFileState(t, o)
	if got := anyStrings(d["added_mirrors"]); !slices.Equal(got, []string{"http://127.0.0.1:7481"}) {
		t.Fatalf("added_mirrors = %v", got)
	}
	if d["backup"] != dockerBackupPath || d["created"] != nil || d["added_insecure"] != nil || d["created_keys"] != nil {
		t.Fatalf("docker_file = %v", d)
	}
	if got := string(readFile(t, rooted(o, dockerBackupPath))); got != daemonWithMirror {
		t.Fatalf("backup = %q, want the operator's file", got)
	}

	// Unchanged by the operator, the file comes back byte for byte.
	out = mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json after --remove = %q", got)
	}
	absent(t, rooted(o, dockerBackupPath))
	if !strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("--remove output %q lacks the restart message", out)
	}
}

func TestDockerContainersInsecure(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte("{}\n"), 0o644)
	mustRun(t, o, "--containers", "--oci", ociArg, "--docker", "dockerhub")
	obj := daemonObject(t, o)
	if got := daemonStrings(t, obj, keyInsecure); !slices.Equal(got, []string{"172.17.0.1:7481", "172.17.0.1:7482"}) {
		t.Fatalf("insecure-registries = %v", got)
	}
	if got := daemonStrings(t, obj, keyMirrors); !slices.Equal(got, []string{"http://127.0.0.1:7481"}) {
		t.Fatalf("registry-mirrors = %v", got)
	}
	d := dockerFileState(t, o)
	if got := anyStrings(d["created_keys"]); !slices.Equal(got, []string{keyMirrors, keyInsecure}) {
		t.Fatalf("created_keys = %v", got)
	}
	if got := anyStrings(d["added_insecure"]); !slices.Equal(got, []string{"172.17.0.1:7481", "172.17.0.1:7482"}) {
		t.Fatalf("added_insecure = %v", got)
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != "{}\n" {
		t.Fatalf("daemon.json after --remove = %q", got)
	}
}

// TestDockerContainersInsecureWithoutDocker: --containers with --oci alone
// adds the bridge entries, an existing one not twice, and leaves
// registry-mirrors alone.
func TestDockerContainersInsecureWithoutDocker(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(`{"insecure-registries":["172.17.0.1:7482"]}`), 0o644)
	out := mustRun(t, o, "--containers", "--oci", "dockerhub=7481,ghcr=7482")
	obj := daemonObject(t, o)
	if got := daemonStrings(t, obj, keyInsecure); !slices.Equal(got, []string{"172.17.0.1:7482", "172.17.0.1:7481"}) {
		t.Fatalf("insecure-registries = %v", got)
	}
	if _, ok := obj[keyMirrors]; ok {
		t.Fatal("registry-mirrors added without --docker")
	}
	d := dockerFileState(t, o)
	if got := anyStrings(d["added_insecure"]); !slices.Equal(got, []string{"172.17.0.1:7481"}) || d["created_keys"] != nil {
		t.Fatalf("docker_file = %v", d)
	}
	if !strings.Contains(out, dockerRestartMsg) {
		t.Fatalf("output %q lacks the restart message", out)
	}
	mustRun(t, o, "--remove")
	if got := daemonStrings(t, daemonObject(t, o), keyInsecure); !slices.Equal(got, []string{"172.17.0.1:7482"}) {
		t.Fatalf("insecure-registries after --remove = %v", got)
	}
}

func TestDockerContainersNeedsDocker0Address(t *testing.T) {
	o := testOptions(t)
	mkdirDocker(t, o)
	o.InterfaceAddr = func(string) (netip.Addr, bool) { return netip.Addr{}, false }
	err := Run(o, []string{"--containers", "--oci", "dockerhub=7481"}, io.Discard)
	if err == nil || exitCode(t, err) != 1 || !strings.Contains(err.Error(), "docker0 has no IPv4 address") {
		t.Fatalf("err = %v, want the docker0 address refusal", err)
	}
	absent(t, rooted(o, statePath))
	absent(t, rooted(o, daemonJSONPath))
	// Without --oci the address is not needed.
	mustRun(t, o, "--containers")
}

func TestDockerRestoreKeepsOperatorEdits(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	mustRun(t, o, "--containers", "--oci", ociArg, "--docker", "dockerhub")

	obj := daemonObject(t, o)
	obj["debug"] = json.RawMessage("true")
	mirrors := append(daemonStrings(t, obj, keyMirrors), "https://m2.example")
	obj[keyMirrors], _ = json.Marshal(mirrors)
	raw, _ := json.Marshal(obj)
	writeFile(t, rooted(o, daemonJSONPath), raw, 0o644)

	mustRun(t, o, "--remove")
	obj = daemonObject(t, o)
	if string(obj["debug"]) != "true" || string(obj["log-driver"]) != `"journald"` {
		t.Fatalf("daemon.json lost the operator's keys: %v", obj)
	}
	if got := daemonStrings(t, obj, keyMirrors); !slices.Equal(got, []string{"https://m.example", "https://m2.example"}) {
		t.Fatalf("registry-mirrors = %v, want the operator's", got)
	}
	if _, ok := obj[keyInsecure]; ok {
		t.Fatal("insecure-registries kept, want the created key gone")
	}
	absent(t, rooted(o, dockerBackupPath))
}

// TestDockerRestoreKeepsBackupWithoutAddedEntries: when the operator removed
// every added string and the file differs from the backup, it stays as it
// is and so does the backup.
func TestDockerRestoreKeepsBackupWithoutAddedEntries(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
	const edited = `{"registry-mirrors":["https://other.example"]}`
	writeFile(t, rooted(o, daemonJSONPath), []byte(edited), 0o644)
	out := mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != edited {
		t.Fatalf("daemon.json = %q, want the operator's file", got)
	}
	if got := string(readFile(t, rooted(o, dockerBackupPath))); got != daemonWithMirror {
		t.Fatalf("backup = %q", got)
	}
	if !strings.Contains(out, "kept the earlier "+daemonJSONPath) {
		t.Fatalf("output %q does not report the kept backup", out)
	}
	if strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("output %q asks for a restart though nothing changed", out)
	}
}

func TestDockerCreatedFileRemoved(t *testing.T) {
	o := testOptions(t)
	mkdirDocker(t, o)
	mustRun(t, o, "--oci", "dockerhub=7481", "--docker", "dockerhub")
	if got := daemonStrings(t, daemonObject(t, o), keyMirrors); !slices.Equal(got, []string{"http://127.0.0.1:7481"}) {
		t.Fatalf("registry-mirrors = %v", got)
	}
	fi, err := os.Stat(rooted(o, daemonJSONPath))
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); !isWindows() && mode != 0o644 {
		t.Fatalf("mode = %v, want 0644", mode)
	}
	if d := dockerFileState(t, o); d["created"] != true || d["backup"] != nil {
		t.Fatalf("docker_file = %v", d)
	}
	mustRun(t, o, "--remove")
	absent(t, rooted(o, daemonJSONPath))

	// A key the operator added in between keeps the created file.
	mustRun(t, o, "--oci", "dockerhub=7481", "--docker", "dockerhub")
	obj := daemonObject(t, o)
	obj["debug"] = json.RawMessage("true")
	raw, _ := json.Marshal(obj)
	writeFile(t, rooted(o, daemonJSONPath), raw, 0o644)
	mustRun(t, o, "--remove")
	if obj := daemonObject(t, o); len(obj) != 1 || string(obj["debug"]) != "true" {
		t.Fatalf("daemon.json = %v, want only the operator's key", obj)
	}

	// Emptied by the operator, the created file goes on --remove.
	if err := os.Remove(rooted(o, daemonJSONPath)); err != nil {
		t.Fatal(err)
	}
	mustRun(t, o, "--oci", "dockerhub=7481", "--docker", "dockerhub")
	writeFile(t, rooted(o, daemonJSONPath), []byte("{}\n"), 0o644)
	mustRun(t, o, "--remove")
	absent(t, rooted(o, daemonJSONPath))
}

// TestDockerRestartOnlyWhenChanged: the restart message comes only with a
// run that leaves daemon.json different from how it found it.
func TestDockerRestartOnlyWhenChanged(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	steps := []struct {
		args []string
		want string // "" for no restart message
	}{
		{[]string{"--oci", ociArg, "--docker", "dockerhub"}, dockerRestartMsg},
		{[]string{"--oci", ociArg, "--docker", "dockerhub"}, ""},
		{[]string{"--oci", ociArg}, "restart the Docker daemon to stop using the mirror"},
		{[]string{"--oci", ociArg}, ""},
		{[]string{"--remove"}, ""},
	}
	for i, step := range steps {
		out := mustRun(t, o, step.args...)
		switch {
		case step.want == "" && strings.Contains(out, "restart the Docker daemon"):
			t.Fatalf("step %d %v: output %q asks for a restart", i, step.args, out)
		case step.want != "" && !strings.Contains(out, step.want):
			t.Fatalf("step %d %v: output %q lacks %q", i, step.args, out, step.want)
		}
	}
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json = %q", got)
	}
}

// TestDockerFinalStateFailureStillAsksForRestart: daemon.json changed, so
// the restart message comes even when the final state write fails.
func TestDockerFinalStateFailureStillAsksForRestart(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	testHookWriteState = func(final bool) error {
		if final {
			return errors.New("injected final failure")
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	var out strings.Builder
	err := Run(o, []string{"--oci", ociArg, "--docker", "dockerhub"}, &out)
	testHookWriteState = nil
	if err == nil || !strings.Contains(err.Error(), "write the setup state") {
		t.Fatalf("err = %v, want the state write failure", err)
	}
	if !strings.Contains(out.String(), dockerRestartMsg) {
		t.Fatalf("output %q lacks the restart message", out.String())
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json after --remove = %q", got)
	}
}

func TestDockerRerunDoesNotStack(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	args := []string{"--containers", "--oci", ociArg, "--docker", "dockerhub"}
	mustRun(t, o, args...)
	first := readFile(t, rooted(o, daemonJSONPath))
	if out := mustRun(t, o, args...); strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("an unchanged re-run asks for a restart: %q", out)
	}
	if got := readFile(t, rooted(o, daemonJSONPath)); string(got) != string(first) {
		t.Fatalf("second run =\n%s\nwant\n%s", got, first)
	}
	if got := string(readFile(t, rooted(o, dockerBackupPath))); got != daemonWithMirror {
		t.Fatalf("backup = %q, want the operator's file", got)
	}
	absent(t, rooted(o, dockerBackupPath+".1"))
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json after --remove = %q", got)
	}
}

func TestDockerBadFileLeftAlone(t *testing.T) {
	for name, content := range map[string]string{
		"invalid":        `{"registry-mirrors":`,
		"array":          `[]`,
		"null":           `null`,
		"string mirrors": `{"registry-mirrors":"x"}`,
		"null mirrors":   `{"registry-mirrors":null}`,
		"number entry":   `{"insecure-registries":[1]}`,
	} {
		t.Run(name, func(t *testing.T) {
			o := testOptions(t)
			writeFile(t, rooted(o, daemonJSONPath), []byte(content), 0o644)
			out := mustRun(t, o, "--containers", "--oci", ociArg, "--docker", "dockerhub")
			if got := string(readFile(t, rooted(o, daemonJSONPath))); got != content {
				t.Fatalf("daemon.json = %q, want unchanged", got)
			}
			badFileChecks(t, o, out)
		})
	}
	t.Run("symlink", func(t *testing.T) {
		o := testOptions(t)
		target := rooted(o, "/opt/daemon.json")
		writeFile(t, target, []byte(daemonWithMirror), 0o644)
		mkdirDocker(t, o)
		if err := os.Symlink(target, rooted(o, daemonJSONPath)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		out := mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
		if got, err := os.Readlink(rooted(o, daemonJSONPath)); err != nil || got != target {
			t.Fatalf("link = %q (%v)", got, err)
		}
		if got := string(readFile(t, target)); got != daemonWithMirror {
			t.Fatalf("link target = %q, want unchanged", got)
		}
		badFileChecks(t, o, out)
	})
	t.Run("directory", func(t *testing.T) {
		o := testOptions(t)
		if err := os.MkdirAll(rooted(o, daemonJSONPath), 0o755); err != nil {
			t.Fatal(err)
		}
		out := mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
		badFileChecks(t, o, out)
	})
}

// badFileChecks: the warning, no restart message, no docker_file record,
// and no --docker source recorded (the setup status reads outdated).
func badFileChecks(t *testing.T, o Options, out string) {
	t.Helper()
	if !strings.Contains(out, dockerBadFileMsg) {
		t.Fatalf("output %q lacks the warning", out)
	}
	if st := readState(t, o); st["docker"] != nil || st["oci"] == nil {
		t.Fatalf("state = %v, want the oci ports and no docker source", st)
	}
	if strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("output %q asks for a restart", out)
	}
	if d := dockerFileState(t, o); d != nil {
		t.Fatalf("docker_file = %v, want none", d)
	}
	absent(t, rooted(o, dockerBackupPath))
}

// TestDockerNotInstalled: without docker0 and without /etc/docker, Docker
// is not installed: daemon.json is not written and /etc/docker not made.
func TestDockerNotInstalled(t *testing.T) {
	o := testOptions(t)
	o.Interface = func(string) bool { return false }
	out := mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
	if !strings.Contains(out, "mirror-setup: Docker not installed (no /etc/docker); daemon.json not changed") {
		t.Fatalf("output %q lacks the warning", out)
	}
	absent(t, rooted(o, "/etc/docker"))
	// No --docker source is recorded: Docker was not configured, so the
	// setup status must not read current.
	st := readState(t, o)
	if st["docker_file"] != nil || st["docker"] != nil || st["oci"] == nil || st["version"] != float64(3) {
		t.Fatalf("state = %v", st)
	}
}

// TestDockerRestoreKeepsRecordOfUnparsableFile: when daemon.json is no
// longer a JSON object at restore time (an operator mid-edit), --remove
// fails and keeps the docker_file record, so a run after the repair takes
// the mirror's entries out.
func TestDockerRestoreKeepsRecordOfUnparsableFile(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
	configured := string(readFile(t, rooted(o, daemonJSONPath)))
	broken := strings.TrimSuffix(strings.TrimSpace(configured), "}")
	writeFile(t, rooted(o, daemonJSONPath), []byte(broken), 0o644)
	var out bytes.Buffer
	if err := Run(o, []string{"--remove"}, &out); err == nil {
		t.Fatalf("--remove succeeded on an unparsable daemon.json: %s", out.String())
	}
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != broken {
		t.Fatalf("daemon.json = %q, want untouched", got)
	}
	if d := dockerFileState(t, o); d == nil {
		t.Fatal("the docker_file record was dropped")
	}
	writeFile(t, rooted(o, daemonJSONPath), []byte(configured), 0o644)
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json = %q, want the original", got)
	}
	absent(t, rooted(o, statePath))
}

// TestOCIRecordedWithoutDocker: --oci alone is recorded (version 3) and
// leaves daemon.json alone.
func TestOCIRecordedWithoutDocker(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	out := mustRun(t, o, "--oci", ociArg)
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json = %q", got)
	}
	if strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("output %q asks for a restart", out)
	}
	st := readState(t, o)
	if st["version"] != float64(3) || st["oci"] == nil || st["docker"] != nil || st["docker_file"] != nil {
		t.Fatalf("state = %v", st)
	}
}

func TestOCIFlagValidation(t *testing.T) {
	cases := [][]string{
		{"--docker", "x"},
		{"--docker", "x", "--oci", "y=7481"},
		{"--oci", "a=7480", "--port", "7480"},
		{"--oci", "a=7480"},
		{"--oci", "a=7481,b=7481"},
		{"--oci", "a=7481", "--oci", "b=7481"},
		{"--oci", "a=80"},
		{"--oci", "a=65536"},
		{"--oci", "a=x"},
		{"--oci", "a"},
		{"--oci", "Bad=7481"},
		{"--oci", "v1=7481"},
		{"--oci", "a=7481,a=7482"},
		{"--oci", "a=7481", "--docker", "Bad"},
	}
	for _, args := range cases {
		o := testOptions(t)
		mkdirDocker(t, o)
		err := Run(o, args, io.Discard)
		if err == nil || exitCode(t, err) != 2 {
			t.Fatalf("%v: err = %v, want a usage error (exit 2)", args, err)
		}
		absent(t, rooted(o, statePath))
		absent(t, rooted(o, daemonJSONPath))
	}
	o := testOptions(t)
	mustRun(t, o, "--oci", "a=7481", "--oci", "b=7482,c=7483", "--docker", "b")
	oci, _ := json.Marshal(readState(t, o)["oci"])
	if string(oci) != `[{"name":"a","port":7481},{"name":"b","port":7482},{"name":"c","port":7483}]` {
		t.Fatalf("oci = %s", oci)
	}
}

// TestNoLaterPhaseFlagsLeft: no flag is refused by name as a later phase's;
// each reaches its own validation.
func TestNoLaterPhaseFlagsLeft(t *testing.T) {
	for want, args := range map[string][]string{
		"mirror-setup: --apt takes NAME=URL":                 {"--apt", "x"},
		"mirror-setup: --oci takes NAME=PORT":                {"--oci", "x"},
		"mirror-setup: --docker needs --oci":                 {"--docker", "x"},
		"mirror-setup: --exclusive needs --apt":              {"--exclusive"},
		"mirror-setup: --apt-ignore-valid-until needs --apt": {"--apt-ignore-valid-until"},
	} {
		o := testOptions(t)
		err := Run(o, args, io.Discard)
		if err == nil || exitCode(t, err) != 2 || err.Error() != want {
			t.Fatalf("%v: err = %v, want %q (exit 2)", args, err, want)
		}
	}
}

// TestReadStateRefusesForeignDockerRecord: a docker_file backup outside the
// backup directory or a created key mirror-setup never adds is refused,
// nothing touched.
func TestReadStateRefusesForeignDockerRecord(t *testing.T) {
	const victim = `{"log-driver":[]}`
	for _, d := range []map[string]any{
		{"backup": "/etc/shadow"},
		{"backup": "/etc/op-ai-mirror/backup/../../shadow"},
		{"created_keys": []string{"log-driver"}},
		{"created": true, "backup": dockerBackupPath},
		{"added_mirrors": []string{"https://m.example"}},
		{"added_mirrors": []string{"http://127.0.0.1:80"}},
		{"added_mirrors": []string{"http://127.0.0.1:07481"}},
		{"added_insecure": []string{"registry.example:7481"}},
		{"added_insecure": []string{"[::1]:7481"}},
		{"added_insecure": []string{"172.17.0.1:80"}},
	} {
		o := testOptions(t)
		writeFile(t, rooted(o, daemonJSONPath), []byte(victim), 0o644)
		writeFile(t, rooted(o, "/etc/shadow"), []byte("s\n"), 0o600)
		raw, _ := json.Marshal(map[string]any{"version": 3, "port": 7480, "files": []any{}, "docker_file": d})
		writeFile(t, rooted(o, statePath), raw, 0o644)
		err := Run(o, []string{"--remove"}, io.Discard)
		if err == nil || exitCode(t, err) != 1 || !strings.Contains(err.Error(), "does not manage") {
			t.Fatalf("%v: err = %v, want a refusal", d, err)
		}
		if got := string(readFile(t, rooted(o, daemonJSONPath))); got != victim {
			t.Fatalf("%v: daemon.json touched: %q", d, got)
		}
		if got := string(readFile(t, rooted(o, "/etc/shadow"))); got != "s\n" {
			t.Fatalf("%v: /etc/shadow touched", d)
		}
	}
}

// TestDockerFileChangedWhileEdited: a daemon.json that changes after it was
// read is not replaced; its backup and record go again.
func TestDockerFileChangedWhileEdited(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	const changed = `{"debug":true}`
	testHookWriteState = func(final bool) error {
		if !final {
			writeFile(t, rooted(o, daemonJSONPath), []byte(changed), 0o644)
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	out := mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
	testHookWriteState = nil
	if want := "mirror-setup: " + daemonJSONPath + " changed while mirror-setup was editing it; not changed"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != changed {
		t.Fatalf("daemon.json = %q, want the operator's change", got)
	}
	absent(t, rooted(o, dockerBackupPath))
	if d := dockerFileState(t, o); d != nil {
		t.Fatalf("docker_file = %v", d)
	}
	if strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("output %q asks for a restart", out)
	}
}

// TestDockerJournalFailureLeavesFile: a failed journal write changes
// nothing.
func TestDockerJournalFailureLeavesFile(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	testHookWriteState = func(final bool) error {
		if !final {
			return errors.New("injected journal failure")
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	err := Run(o, []string{"--oci", ociArg, "--docker", "dockerhub"}, io.Discard)
	testHookWriteState = nil
	if err == nil || !strings.Contains(err.Error(), "mirror-setup: write the setup state: injected journal failure") ||
		strings.Contains(err.Error(), "write "+daemonJSONPath) {
		t.Fatalf("err = %v, want the state write failure named", err)
	}
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != daemonWithMirror {
		t.Fatalf("daemon.json = %q", got)
	}
	absent(t, rooted(o, dockerBackupPath))
	if _, err := os.Stat(filepath.Dir(rooted(o, dockerBackupPath))); err == nil {
		entries, _ := os.ReadDir(filepath.Dir(rooted(o, dockerBackupPath)))
		if len(entries) != 0 {
			t.Fatalf("backup directory holds %v", entries)
		}
	}
}

// TestDockerEmptyArrayKeyKept: an existing empty registry-mirrors is an
// array of strings; it is not recorded as created, so --remove keeps it.
func TestDockerEmptyArrayKeyKept(t *testing.T) {
	o := testOptions(t)
	const content = "{\n    \"registry-mirrors\": [],\n    \"debug\": true\n}\n"
	writeFile(t, rooted(o, daemonJSONPath), []byte(content), 0o644)
	mustRun(t, o, "--oci", ociArg, "--docker", "dockerhub")
	if d := dockerFileState(t, o); d["created_keys"] != nil {
		t.Fatalf("docker_file = %v, want no created key", d)
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != content {
		t.Fatalf("daemon.json after --remove = %q, want the operator's bytes", got)
	}
}

// TestDockerReformattedFileKeptOnRerun: the operator reformats daemon.json
// (and adds a key) after the setup; a re-run that wants the same entries
// leaves the file's bytes alone, asks for no restart and keeps the record,
// so --remove still takes the entries out.
func TestDockerReformattedFileKeptOnRerun(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	args := []string{"--containers", "--oci", ociArg, "--docker", "dockerhub"}
	mustRun(t, o, args...)
	before := dockerFileState(t, o)
	const reformatted = `{ "insecure-registries": [ "172.17.0.1:7481", "172.17.0.1:7482" ],` +
		` "log-driver": "journald", "debug": true,` +
		` "registry-mirrors": [ "http://127.0.0.1:7481", "https://m.example" ] }`
	writeFile(t, rooted(o, daemonJSONPath), []byte(reformatted), 0o644)

	out := mustRun(t, o, append(args, "--system-tools")...)
	if got := string(readFile(t, rooted(o, daemonJSONPath))); got != reformatted {
		t.Fatalf("daemon.json = %q, want the operator's bytes untouched", got)
	}
	if strings.Contains(out, "restart the Docker daemon") {
		t.Fatalf("output %q asks for a restart", out)
	}
	if after := dockerFileState(t, o); !jsonEqual(before, after) {
		t.Fatalf("docker_file = %v, want the kept record %v", after, before)
	}
	if got := string(readFile(t, rooted(o, dockerBackupPath))); got != daemonWithMirror {
		t.Fatalf("backup = %q", got)
	}

	out = mustRun(t, o, "--remove")
	obj := daemonObject(t, o)
	if string(obj["debug"]) != "true" || !slices.Equal(daemonStrings(t, obj, keyMirrors), []string{"https://m.example"}) {
		t.Fatalf("daemon.json after --remove = %v", obj)
	}
	if _, ok := obj[keyInsecure]; ok {
		t.Fatal("insecure-registries kept after --remove")
	}
	if !strings.Contains(out, "restart the Docker daemon to stop using the mirror") {
		t.Fatalf("--remove output %q lacks the restart message", out)
	}
}

// TestDockerSemanticChangeOnly: sayDockerRestart compares the parsed
// objects, so a daemon.json the run rewrote into the same object in
// another formatting asks for no restart.
func TestDockerSemanticChangeOnly(t *testing.T) {
	o := testOptions(t)
	const operator = `{"registry-mirrors": ["http://127.0.0.1:7481", "https://m.example"],   "log-driver": "journald"}`
	const canonical = "{\n  \"log-driver\": \"journald\",\n  \"registry-mirrors\": [\n" +
		"    \"http://127.0.0.1:7481\",\n    \"https://m.example\"\n  ]\n}\n"
	writeFile(t, rooted(o, daemonJSONPath), []byte(operator), 0o644)
	var out strings.Builder
	s := &setup{o: o, out: &out}
	s.daemonBefore = s.daemonSnapshot()
	writeFile(t, rooted(o, daemonJSONPath), []byte(canonical), 0o644)
	s.daemonWritten = true
	s.sayDockerRestart(true)
	if out.Len() != 0 {
		t.Fatalf("output %q, want no restart for the same object", out.String())
	}
	// A different object does ask.
	writeFile(t, rooted(o, daemonJSONPath), []byte(`{"log-driver":"journald"}`), 0o644)
	s.sayDockerRestart(false)
	if !strings.Contains(out.String(), "stop using the mirror") {
		t.Fatalf("output %q lacks the restart message", out.String())
	}
}

// jsonEqual compares two decoded JSON values by their encoding.
func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

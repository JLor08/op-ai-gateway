// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package clientcfg

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testProfile is the forwarder on port 7480 with pypi as the primary index
// and pytorch-cu128 as an extra.
func testProfile() Profile {
	return Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{
		{Name: "pytorch-cu128"},
		{Name: "pypi", Primary: true},
	}}
}

func TestEnvExactValues(t *testing.T) {
	got := Env(testProfile())
	want := []string{
		"OP_MIRROR_URL=http://127.0.0.1:7480/",
		"OP_MIRROR_PYPI_URL=http://127.0.0.1:7480/pypi/",
		"OP_MIRROR_PIP_INDEX_URL=http://127.0.0.1:7480/pypi/simple/",
		"OP_MIRROR_CA_FILE=",
		"PIP_INDEX_URL=http://127.0.0.1:7480/pypi/simple/",
		"PIP_EXTRA_INDEX_URL=http://127.0.0.1:7480/pytorch-cu128/simple/",
		"UV_DEFAULT_INDEX=http://127.0.0.1:7480/pypi/simple/",
		"UV_INDEX=pytorch-cu128=http://127.0.0.1:7480/pytorch-cu128/simple/",
		"UV_INDEX_STRATEGY=unsafe-best-match",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Env =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, kv := range got {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(EnvNames, name) {
			t.Errorf("Env produced %s, which is not in EnvNames", name)
		}
	}
}

func TestEnvSeveralExtras(t *testing.T) {
	p := Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{
		{Name: "pypi", Primary: true}, {Name: "a"}, {Name: "b"},
	}}
	env := Env(p)
	for _, want := range []string{
		"PIP_EXTRA_INDEX_URL=http://127.0.0.1:7480/a/simple/ http://127.0.0.1:7480/b/simple/",
		"UV_INDEX=a=http://127.0.0.1:7480/a/simple/ b=http://127.0.0.1:7480/b/simple/",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("Env lacks %q: %v", want, env)
		}
	}
}

func TestEnvNoExtras(t *testing.T) {
	env := Env(Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "pypi", Primary: true}}})
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "PIP_EXTRA_INDEX_URL" || name == "UV_INDEX" {
			t.Errorf("Env without extras carries %s", kv)
		}
	}
	if !slices.Contains(env, "PIP_INDEX_URL=http://127.0.0.1:7480/pypi/simple/") {
		t.Errorf("Env lacks the primary index: %v", env)
	}
}

func TestEnvNoPyPI(t *testing.T) {
	got := Env(Profile{Host: "127.0.0.1", Port: 7480})
	want := []string{"OP_MIRROR_URL=http://127.0.0.1:7480/", "OP_MIRROR_CA_FILE="}
	if !slices.Equal(got, want) {
		t.Fatalf("Env = %v, want %v", got, want)
	}
}

func TestPipConfExact(t *testing.T) {
	want := Marker + "\n" +
		"[global]\n" +
		"index-url = http://127.0.0.1:7480/pypi/simple/\n" +
		"extra-index-url = http://127.0.0.1:7480/pytorch-cu128/simple/\n"
	if got := string(PipConf(testProfile())); got != want {
		t.Fatalf("PipConf =\n%s\nwant\n%s", got, want)
	}
	only := Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "pypi", Primary: true}}}
	want = Marker + "\n[global]\nindex-url = http://127.0.0.1:7480/pypi/simple/\n"
	if got := string(PipConf(only)); got != want {
		t.Fatalf("PipConf without extras =\n%s\nwant\n%s", got, want)
	}
	if got := PipConf(Profile{Host: "127.0.0.1", Port: 7480}); got != nil {
		t.Fatalf("PipConf without pypi sources = %q, want nil", got)
	}
}

func TestUVTomlExact(t *testing.T) {
	want := Marker + "\n" +
		"index-strategy = \"unsafe-best-match\"\n" +
		"\n" +
		"[[index]]\n" +
		"name = \"pytorch-cu128\"\n" +
		"url = \"http://127.0.0.1:7480/pytorch-cu128/simple/\"\n" +
		"\n" +
		"[[index]]\n" +
		"name = \"pypi\"\n" +
		"url = \"http://127.0.0.1:7480/pypi/simple/\"\n" +
		"default = true\n"
	if got := string(UVToml(testProfile())); got != want {
		t.Fatalf("UVToml =\n%s\nwant\n%s", got, want)
	}
	if got := UVToml(Profile{Host: "127.0.0.1", Port: 7480}); got != nil {
		t.Fatalf("UVToml without pypi sources = %q, want nil", got)
	}
}

func TestPrimaryFallsBackToFirst(t *testing.T) {
	p := Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "x"}, {Name: "y"}}}
	if env := Env(p); !slices.Contains(env, "PIP_INDEX_URL=http://127.0.0.1:7480/x/simple/") {
		t.Fatalf("Env without a primary flag does not use the first source: %v", env)
	}
}

func TestEmptyHostIsLoopback(t *testing.T) {
	if env := Env(Profile{Port: 7480}); env[0] != "OP_MIRROR_URL=http://127.0.0.1:7480/" {
		t.Fatalf("Env with an empty host = %v", env)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUserConfigRespectsOwnership(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".config", "pip", "pip.conf")
	first := PipConf(testProfile())

	// Absent: written, with the parent directories created.
	st, err := WriteManaged(p, first)
	if err != nil || st != StateWritten {
		t.Fatalf("WriteManaged(absent) = %q, %v; want written", st, err)
	}
	if got := readFile(t, p); got != string(first) {
		t.Fatalf("file = %q, want %q", got, first)
	}
	assertMode(t, p, 0o644)
	assertMode(t, filepath.Dir(p), 0o755)

	// Own file, same content: unchanged.
	if st, err := WriteManaged(p, first); err != nil || st != StateUnchanged {
		t.Fatalf("WriteManaged(same) = %q, %v; want unchanged", st, err)
	}
	// Own file, new content: rewritten.
	second := PipConf(Profile{Host: "127.0.0.1", Port: 7481, PyPI: []PySource{{Name: "pypi", Primary: true}}})
	if st, err := WriteManaged(p, second); err != nil || st != StateWritten {
		t.Fatalf("WriteManaged(changed) = %q, %v; want written", st, err)
	}
	if got := readFile(t, p); got != string(second) {
		t.Fatalf("file = %q, want %q", got, second)
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries after the rewrite, want 1 (no temp file left)", len(entries))
	}

	// A file without the marker belongs to the user: untouched.
	user := filepath.Join(dir, "user.conf")
	userBytes := "[global]\nindex-url = https://example.invalid/simple/\n"
	if err := os.WriteFile(user, []byte(userBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := WriteManaged(user, first); err != nil || st != StateUserOwned {
		t.Fatalf("WriteManaged(user) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, user); got != userBytes {
		t.Fatalf("user file changed: %q", got)
	}
	// The marker only counts as the first line, exactly.
	for i, body := range []string{
		"[global]\n" + Marker + "\n",
		" " + Marker + "\n",
		Marker + " extra\n",
		"",
	} {
		f := filepath.Join(dir, "variant"+string(rune('a'+i)))
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if st, err := WriteManaged(f, first); err != nil || st != StateUserOwned {
			t.Errorf("WriteManaged(%q) = %q, %v; want user_owned", body, st, err)
		}
		if got := readFile(t, f); got != body {
			t.Errorf("variant %q changed to %q", body, got)
		}
	}
	if st, err := RemoveManaged(user); err != nil || st != StateUserOwned {
		t.Fatalf("RemoveManaged(user) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, user); got != userBytes {
		t.Fatalf("user file changed by RemoveManaged: %q", got)
	}

	// Own file: removed; removing again is still removed.
	if st, err := RemoveManaged(p); err != nil || st != StateRemoved {
		t.Fatalf("RemoveManaged(own) = %q, %v; want removed", st, err)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("own file still there: %v", err)
	}
	if st, err := RemoveManaged(p); err != nil || st != StateRemoved {
		t.Fatalf("RemoveManaged(absent) = %q, %v; want removed", st, err)
	}
}

func TestManagedLeavesLinksAndDirsAlone(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if st, err := WriteManaged(sub, PipConf(testProfile())); err != nil || st != StateUserOwned {
		t.Fatalf("WriteManaged(dir) = %q, %v; want user_owned", st, err)
	}
	if st, err := RemoveManaged(sub); err != nil || st != StateUserOwned {
		t.Fatalf("RemoveManaged(dir) = %q, %v; want user_owned", st, err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte(Marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if st, err := WriteManaged(link, PipConf(testProfile())); err != nil || st != StateUserOwned {
		t.Fatalf("WriteManaged(link) = %q, %v; want user_owned", st, err)
	}
	if st, err := RemoveManaged(link); err != nil || st != StateUserOwned {
		t.Fatalf("RemoveManaged(link) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, target); got != Marker+"\n" {
		t.Fatalf("link target changed: %q", got)
	}
}

func assertMode(t *testing.T, p string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %o, want %o", filepath.Base(p), got, want)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package clientcfg

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
		Marker, // the marker without its newline is not the marker line
		Marker + "\r\n",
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

func TestWriteManagedRefusesUnmanagedContent(t *testing.T) {
	dir := t.TempDir()
	absent := filepath.Join(dir, "absent.conf")
	own := filepath.Join(dir, "own.conf")
	ownBytes := PipConf(testProfile())
	if err := os.WriteFile(own, ownBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, content := range [][]byte{nil, {}, []byte("[global]\n"), []byte(Marker), []byte(" " + Marker + "\n")} {
		for _, p := range []string{absent, own} {
			st, err := WriteManaged(p, content)
			if !errors.Is(err, ErrUnmanagedContent) || st != "" {
				t.Errorf("WriteManaged(%s, %q) = %q, %v; want ErrUnmanagedContent", filepath.Base(p), content, st, err)
			}
		}
	}
	if _, err := os.Lstat(absent); !os.IsNotExist(err) {
		t.Fatalf("an unmanaged write created the file: %v", err)
	}
	if got := readFile(t, own); got != string(ownBytes) {
		t.Fatalf("an unmanaged write changed the agent's file: %q", got)
	}
	if !Managed([]byte(Marker+"\n")) || Managed([]byte(Marker)) {
		t.Fatal("Managed does not require the marker line with its newline")
	}
}

func TestValidSourceName(t *testing.T) {
	for _, ok := range []string{"pypi", "pytorch-cu128", "a", "0", "a-", strings.Repeat("a", 32)} {
		if !ValidSourceName(ok) {
			t.Errorf("ValidSourceName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "-a", "A", "py pi", "a\nb", "a/b", "a_b", "a.b", "é", strings.Repeat("a", 33), "v1", "r", "files"} {
		if ValidSourceName(bad) {
			t.Errorf("ValidSourceName(%q) = true", bad)
		}
	}
}

func TestInvalidSourceNamesAreSkipped(t *testing.T) {
	p := Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{
		{Name: "evil\nextra-index-url = http://attacker.invalid/"},
		{Name: "pypi", Primary: true},
		{Name: "two words"},
		{Name: "files"},
		{Name: "extra"},
	}}
	want := Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "pypi", Primary: true}, {Name: "extra"}}}
	if got, w := Env(p), Env(want); !slices.Equal(got, w) {
		t.Errorf("Env = %v, want %v", got, w)
	}
	if got, w := string(PipConf(p)), string(PipConf(want)); got != w {
		t.Errorf("PipConf =\n%s\nwant\n%s", got, w)
	}
	if got, w := string(UVToml(p)), string(UVToml(want)); got != w {
		t.Errorf("UVToml =\n%s\nwant\n%s", got, w)
	}
	none := Profile{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "Bad", Primary: true}}}
	if got := Env(none); !slices.Equal(got, Env(Profile{Host: "127.0.0.1", Port: 7480})) || PipConf(none) != nil || UVToml(none) != nil {
		t.Errorf("a profile of invalid sources is not treated as having none: %v", got)
	}
}

func TestValidEnvEntry(t *testing.T) {
	for _, kv := range testEnvAll() {
		if _, ok := ValidEnvEntry(kv); !ok {
			t.Errorf("ValidEnvEntry(%q) = false for an Env entry", kv)
		}
	}
	for _, kv := range []string{
		"OP_MIRROR_CA_FILE=/etc/ssl/evil.pem", "PATH=/x", "pip_index_url=http://a/", "PIP_INDEX_URL", "PIP_INDEX_URL=a\x00b", "=x",
	} {
		if _, ok := ValidEnvEntry(kv); ok {
			t.Errorf("ValidEnvEntry(%q) = true", kv)
		}
	}
	if name, ok := ValidEnvEntry("PIP_INDEX_URL=http://a/"); !ok || name != "PIP_INDEX_URL" {
		t.Errorf("ValidEnvEntry name = %q, %v", name, ok)
	}
}

func testEnvAll() []string { return append(Env(testProfile()), Env(Profile{Port: 7480})...) }

// moveAside renames path out of the way instead of removing it, so its
// inode stays in use and whatever is created at path next gets another one.
// A removed file's inode number may be reused at once (overlayfs, ext4), and
// then no identity check can see the swap; these tests are about identity,
// not about inode numbers never being reused.
func moveAside(path string) {
	for i := 0; ; i++ {
		aside := path + ".aside-" + strconv.Itoa(i)
		if _, err := os.Lstat(aside); os.IsNotExist(err) {
			_ = os.Rename(path, aside)
			return
		}
	}
}

// setHook installs a test hook for one test.
func setHook(t *testing.T, hook *func(string), fn func(string)) {
	t.Helper()
	*hook = fn
	t.Cleanup(func() { *hook = nil })
}

func TestInspectReadsOnlyTheLstatedFile(t *testing.T) {
	dir := t.TempDir()
	content := PipConf(testProfile())
	newer := PipConf(Profile{Port: 7481, PyPI: []PySource{{Name: "pypi"}}})

	// The agent's file is swapped for another regular file (with the
	// marker, even) between Lstat and open: not trusted, left alone.
	p := filepath.Join(dir, "swapped.conf")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	setHook(t, &testHookAfterLstat, func(path string) {
		moveAside(path)
		_ = os.WriteFile(path, []byte(Marker+"\nswapped\n"), 0o644)
	})
	if st, err := WriteManaged(p, newer); err != nil || st != StateUserOwned {
		t.Fatalf("WriteManaged(swapped file) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, p); got != Marker+"\nswapped\n" {
		t.Fatalf("swapped file changed: %q", got)
	}
	// inspect itself does not trust the swapped file's first line (the
	// commit's own recheck is a second guard, pinned below).
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if cur, err := inspect(p, len(content)); err != nil || cur.owner != ownerUser {
		t.Fatalf("inspect(swapped file) = %v, %v; want the user's", cur.owner, err)
	}

	// Swapped for a link to an agent-looking file: the open does not follow
	// it.
	target := filepath.Join(dir, "target.conf")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	q := filepath.Join(dir, "linked.conf")
	if err := os.WriteFile(q, content, 0o644); err != nil {
		t.Fatal(err)
	}
	linked := true
	setHook(t, &testHookAfterLstat, func(path string) {
		moveAside(path)
		if os.Symlink(target, path) != nil {
			linked = false
		}
	})
	st, err := RemoveManaged(q)
	if !linked {
		t.Skip("no symlinks here")
	}
	if err != nil || st != StateUserOwned {
		t.Fatalf("RemoveManaged(swapped link) = %q, %v; want user_owned", st, err)
	}
	if fi, err := os.Lstat(q); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was touched: %v", err)
	}
	if got := readFile(t, target); got != string(content) {
		t.Fatalf("link target changed: %q", got)
	}
}

func TestCommitRechecksTheFile(t *testing.T) {
	dir := t.TempDir()
	content := PipConf(testProfile())
	newer := PipConf(Profile{Port: 7481, PyPI: []PySource{{Name: "pypi"}}})
	user := "[global]\nindex-url = https://example.invalid/simple/\n"
	replaceWithUser := func(path string) {
		moveAside(path)
		_ = os.WriteFile(path, []byte(user), 0o644)
	}

	// Rewrite: the agent's file becomes the user's just before the rename.
	p := filepath.Join(dir, "rewrite.conf")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	setHook(t, &testHookBeforeCommit, replaceWithUser)
	if st, err := WriteManaged(p, newer); err != nil || st != StateUserOwned {
		t.Fatalf("WriteManaged(replaced before rename) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, p); got != user {
		t.Fatalf("user file clobbered: %q", got)
	}

	// Create: a user file appears where nothing was.
	q := filepath.Join(dir, "create.conf")
	setHook(t, &testHookBeforeCommit, func(path string) { _ = os.WriteFile(path, []byte(user), 0o644) })
	if st, err := WriteManaged(q, newer); err != nil || st != StateUserOwned {
		t.Fatalf("WriteManaged(created meanwhile) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, q); got != user {
		t.Fatalf("user file clobbered: %q", got)
	}

	// Remove: the agent's file becomes the user's just before the removal.
	r := filepath.Join(dir, "remove.conf")
	if err := os.WriteFile(r, content, 0o644); err != nil {
		t.Fatal(err)
	}
	setHook(t, &testHookBeforeCommit, replaceWithUser)
	if st, err := RemoveManaged(r); err != nil || st != StateUserOwned {
		t.Fatalf("RemoveManaged(replaced before removal) = %q, %v; want user_owned", st, err)
	}
	if got := readFile(t, r); got != user {
		t.Fatalf("user file removed or changed: %q", got)
	}

	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
}

// TestInvalidPrimaryFailsClosed: an invalid primary is never replaced by
// another source (which may be an extra index such as pytorch's): the
// profile then has no pypi sources at all.
func TestInvalidPrimaryFailsClosed(t *testing.T) {
	noPyPI := Env(Profile{Host: "127.0.0.1", Port: 7480})
	for _, p := range []Profile{
		{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "pytorch-cu128"}, {Name: "Bad Name", Primary: true}, {Name: "pypi"}}},
		{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "v1", Primary: true}, {Name: "pytorch-cu128"}}},
		{Host: "127.0.0.1", Port: 7480, PyPI: []PySource{{Name: "bad\nname"}, {Name: "pytorch-cu128"}}}, // no flag: the first is the primary
	} {
		if got := Env(p); !slices.Equal(got, noPyPI) {
			t.Errorf("Env(%v) = %v, want %v", p.PyPI, got, noPyPI)
		}
		if PipConf(p) != nil || UVToml(p) != nil {
			t.Errorf("PipConf/UVToml(%v) not nil", p.PyPI)
		}
	}
}

// TestIsManagedFile: only a regular file starting with the marker line is the
// agent's; a missing path, the user's file, a marker without its newline, a
// link to the agent's file and a directory are not.
func TestIsManagedFile(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, "own.conf")
	user := filepath.Join(dir, "user.conf")
	bare := filepath.Join(dir, "bare.conf")
	for p, c := range map[string]string{own: Marker + "\n[global]\n", user: "[global]\n", bare: Marker} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]bool{own: true, user: false, bare: false, filepath.Join(dir, "missing"): false, dir: false}
	link := filepath.Join(dir, "link.conf")
	if err := os.Symlink(own, link); err == nil {
		cases[link] = false
	}
	for p, want := range cases {
		got, err := IsManagedFile(p)
		if err != nil || got != want {
			t.Errorf("IsManagedFile(%s) = %v, %v; want %v", filepath.Base(p), got, err, want)
		}
	}
}

func TestEnvHuggingFaceAndFiles(t *testing.T) {
	got := Env(Profile{Port: 7480, PyPI: []PySource{{Name: "pypi", Primary: true}}, HF: "hf", Files: "github"})
	want := []string{
		"OP_MIRROR_HUGGINGFACE_URL=http://127.0.0.1:7480/hf/",
		"OP_MIRROR_FILES_URL=http://127.0.0.1:7480/github/",
		"HF_ENDPOINT=http://127.0.0.1:7480/hf",
		"HF_HUB_DISABLE_XET=1",
	}
	if tail := got[len(got)-len(want):]; !slices.Equal(tail, want) {
		t.Fatalf("storage entries =\n%s\nwant\n%s", strings.Join(tail, "\n"), strings.Join(want, "\n"))
	}
	// Env follows the EnvNames order.
	last := -1
	for _, kv := range got {
		name, _, _ := strings.Cut(kv, "=")
		at := slices.Index(EnvNames, name)
		if at <= last {
			t.Errorf("%s out of EnvNames order", name)
		}
		last = at
	}
}

func TestEnvHFWithoutPyPI(t *testing.T) {
	got := Env(Profile{Port: 7480, HF: "hf"})
	want := []string{
		"OP_MIRROR_URL=http://127.0.0.1:7480/",
		"OP_MIRROR_CA_FILE=",
		"OP_MIRROR_HUGGINGFACE_URL=http://127.0.0.1:7480/hf/",
		"HF_ENDPOINT=http://127.0.0.1:7480/hf",
		"HF_HUB_DISABLE_XET=1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Env = %v, want %v", got, want)
	}
}

func TestEnvInvalidHFNameSkipped(t *testing.T) {
	for _, kv := range Env(Profile{Port: 7480, HF: "files", Files: "Bad Name"}) {
		if strings.Contains(kv, "HF_") || strings.Contains(kv, "HUGGINGFACE") || strings.Contains(kv, "FILES") {
			t.Errorf("entry %q for an invalid source name", kv)
		}
	}
}

func TestValidEnvEntryNewNames(t *testing.T) {
	for kv, want := range map[string]bool{
		"HF_HUB_DISABLE_XET=1":                   true,
		"HF_HUB_DISABLE_XET=0":                   false,
		"HF_ENDPOINT=http://127.0.0.1:7480/hf":   true,
		"OP_MIRROR_HUGGINGFACE_URL=http://x/hf/": true,
		"OP_MIRROR_FILES_URL=http://x/github/":   true,
		"HF_TOKEN=secret":                        false,
	} {
		if _, ok := ValidEnvEntry(kv); ok != want {
			t.Errorf("ValidEnvEntry(%q) = %v, want %v", kv, ok, want)
		}
	}
}

func TestFilterEnvAndV1Names(t *testing.T) {
	env := Env(Profile{Port: 7480, PyPI: []PySource{{Name: "pypi", Primary: true}}, HF: "hf", Files: "github"})
	got := FilterEnv(env, EnvNamesV1)
	if len(got) != len(env)-4 {
		t.Fatalf("FilterEnv = %v", got)
	}
	for _, kv := range got {
		if strings.Contains(kv, "HF_") || strings.Contains(kv, "HUGGINGFACE") || strings.Contains(kv, "FILES") {
			t.Errorf("V1 filter kept %q", kv)
		}
	}
}

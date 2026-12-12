// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	ubuntuSourcesPath = "/etc/apt/sources.list.d/ubuntu.sources"
	ubuntuArgs        = "ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/"
	ubuntuArchiveArg  = "ubuntu=https://archive.ubuntu.com/ubuntu/"
	aptUpdateMsg      = "mirror-setup: apt: run apt-get update"
)

// goldenAptState is the state.json of TestAptExclusiveAndRestore's
// --exclusive run: the exact shape of the apt record ({"requested": [...],
// "disabled": [...]}) the forwarder's setup status reads. Keep a copy of it
// in the forwarder's tests in step with this one.
const goldenAptState = `{"version":3,"port":7480,"system_tools":false,"containers":false,"pypi":"pypi","pypi_extra":[],` +
	`"files":[{"path":"/etc/apt/sources.list.d/op-ai-mirror.sources"}],` +
	`"apt":{"requested":[{"name":"ubuntu","url":"https://archive.ubuntu.com/ubuntu/"},` +
	`{"name":"ubuntu-security","url":"https://security.ubuntu.com/ubuntu/"}],` +
	`"disabled":[{"path":"/etc/apt/sources.list","backup":"/etc/op-ai-mirror/backup/sources.list"},` +
	`{"path":"/etc/apt/sources.list.d/ubuntu.sources","backup":"/etc/op-ai-mirror/backup/ubuntu.sources"}]},` +
	`"at":"2026-12-10T09:30:00Z"}`

// mirrorSources is the op-ai-mirror.sources of the given stanzas.
func mirrorSources(stanzas ...string) string {
	return clientcfg.Marker + "\n\n" + strings.Join(stanzas, "\n")
}

const (
	archiveStanza = "Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble noble-updates noble-backports\n" +
		"Components: main restricted universe multiverse\nSigned-By: " + ubuntuKeyring + "\n"
	securityStanza = "Types: deb\nURIs: http://127.0.0.1:7480/ubuntu-security/\nSuites: noble-security\n" +
		"Components: main restricted universe multiverse\nSigned-By: " + ubuntuKeyring + "\n"
)

// exclusiveUbuntuSources is ubuntuSources with both stanzas disabled by
// --exclusive.
func exclusiveUbuntuSources() string {
	pair := stanzaMarker + "\nEnabled: no\n"
	return strings.Replace(ubuntuSources, ubuntuKeyring+"\n\n", ubuntuKeyring+"\n"+pair+"\n", 1) + pair
}

// snapshot reads the files at the host paths.
func snapshot(t *testing.T, o Options, paths ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, p := range paths {
		m[p] = string(readFile(t, rooted(o, p)))
	}
	return m
}

// sameFiles fails unless every file still has the snapshot's bytes.
func sameFiles(t *testing.T, o Options, want map[string]string) {
	t.Helper()
	for p, w := range want {
		if got := string(readFile(t, rooted(o, p))); got != w {
			t.Errorf("%s =\n%q\nwant\n%q", p, got, w)
		}
	}
}

func TestAptStanzaFromDeb822(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	out := mustRun(t, o, "--apt", ubuntuArgs)
	if got, want := string(readFile(t, rooted(o, aptSourcesPath))), mirrorSources(archiveStanza, securityStanza); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources {
		t.Fatalf("ubuntu.sources changed:\n%s", got)
	}
	if !strings.Contains(out, aptUpdateMsg) {
		t.Fatalf("output %q lacks the apt-get update hint", out)
	}
	if v := readState(t, o)["version"]; v != float64(3) {
		t.Fatalf("version = %v, want 3", v)
	}
}

func TestAptInlineSignedByCopied(t *testing.T) {
	o := testOptions(t)
	key := "Signed-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n .\n mQINBGT0aGkBEADexample+key+material+line\n =AbCd\n -----END PGP PUBLIC KEY BLOCK-----\n"
	stanza := "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu\nSuites: noble\nComponents: main\n" + key
	writeFile(t, rooted(o, "/etc/apt/sources.list.d/inline.sources"), []byte(stanza), 0o644)
	mustRun(t, o, "--apt", ubuntuArchiveArg)
	want := mirrorSources("Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\n" + key)
	if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%q\nwant\n%q", got, want)
	}
}

func TestAptExclusiveAndRestore(t *testing.T) {
	o := testOptions(t)
	list := "# main archive\ndeb http://archive.ubuntu.com/ubuntu noble main\n"
	writeFile(t, rooted(o, aptSourcesListPath), []byte(list), 0o644)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")

	listStanza := "Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\n"
	if got, want := string(readFile(t, rooted(o, aptSourcesPath))), mirrorSources(listStanza, archiveStanza, securityStanza); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
	if got, want := string(readFile(t, rooted(o, aptSourcesListPath))), "# main archive\n"+disabledMarker+"deb http://archive.ubuntu.com/ubuntu noble main\n"; got != want {
		t.Fatalf("sources.list = %q, want %q", got, want)
	}
	if got, disabled := string(readFile(t, rooted(o, ubuntuSourcesPath))), exclusiveUbuntuSources(); got != disabled {
		t.Fatalf("ubuntu.sources =\n%s\nwant\n%s", got, disabled)
	}
	if got := strings.TrimSpace(string(readFile(t, rooted(o, statePath)))); got != goldenAptState {
		t.Fatalf("state.json =\n%s\nwant\n%s", got, goldenAptState)
	}
	if got := string(readFile(t, rooted(o, "/etc/op-ai-mirror/backup/ubuntu.sources"))); got != ubuntuSources {
		t.Fatalf("backup = %q", got)
	}

	// The operator adds a line meanwhile; it survives the restore.
	f, err := os.OpenFile(rooted(o, aptSourcesListPath), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("deb http://example.org/extra noble main\n")
	_ = f.Close()

	mustRun(t, o, "--remove")
	if got, want := string(readFile(t, rooted(o, aptSourcesListPath))), list+"deb http://example.org/extra noble main\n"; got != want {
		t.Fatalf("sources.list = %q, want %q", got, want)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources {
		t.Fatalf("ubuntu.sources =\n%s\nwant the original", got)
	}
	absent(t, rooted(o, aptSourcesPath))
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/sources.list"))
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/ubuntu.sources"))
	absent(t, rooted(o, statePath))
}

// TestAptRerunDoesNotStack: a second --exclusive run restores the first
// one's markers before it sets the originals aside again.
func TestAptRerunDoesNotStack(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	first := snapshot(t, o, ubuntuSourcesPath, aptSourcesPath)
	mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	sameFiles(t, o, first)
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources {
		t.Fatalf("ubuntu.sources =\n%s", got)
	}
}

// TestAptExclusiveWithoutFinalNewline: a stanza at the end of a file
// without a final newline is disabled and restored byte for byte.
func TestAptExclusiveWithoutFinalNewline(t *testing.T) {
	o := testOptions(t)
	orig := "Types: deb\r\nURIs: http://archive.ubuntu.com/ubuntu/\r\nSuites: noble\r\nComponents: main\r\n\r\n" +
		"Types: deb\nURIs: http://security.ubuntu.com/ubuntu/\nSuites: noble-security\nComponents: main"
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(orig), 0o644)
	mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	want := "Types: deb\r\nURIs: http://archive.ubuntu.com/ubuntu/\r\nSuites: noble\r\nComponents: main\r\n" +
		stanzaMarker + "\r\nEnabled: no\r\n\r\n" +
		"Types: deb\nURIs: http://security.ubuntu.com/ubuntu/\nSuites: noble-security\nComponents: main\n" +
		stanzaMarker + "\nEnabled: no"
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != want {
		t.Fatalf("ubuntu.sources = %q, want %q", got, want)
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != orig {
		t.Fatalf("ubuntu.sources = %q, want the original %q", got, orig)
	}
}

func TestAptOwnEnabledFieldNotDisabled(t *testing.T) {
	o := testOptions(t)
	orig := "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble\nComponents: main\nEnabled: yes\n"
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(orig), 0o644)
	out := mustRun(t, o, "--apt", ubuntuArchiveArg, "--exclusive")
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != orig {
		t.Fatalf("ubuntu.sources = %q, want unchanged", got)
	}
	if want := "mirror-setup: " + ubuntuSourcesPath + ": a matched entry has its own Enabled field; not disabled"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	if !strings.Contains(string(readFile(t, rooted(o, aptSourcesPath))), "URIs: http://127.0.0.1:7480/ubuntu/\n") {
		t.Fatal("the matched entry got no mirror stanza")
	}
	apt, _ := readState(t, o)["apt"].(map[string]any)
	if _, ok := apt["disabled"]; ok {
		t.Fatalf("state records disabled files: %v", apt)
	}
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/ubuntu.sources"))
}

func TestAptIgnoreValidUntil(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	mustRun(t, o, "--apt", ubuntuArgs, "--apt-ignore-valid-until")
	want := mirrorSources(archiveStanza+"Check-Valid-Until: no\n", securityStanza+"Check-Valid-Until: no\n")
	if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources {
		t.Fatal("ubuntu.sources changed")
	}
}

func TestAptUnmatchedSourceSkipped(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	out := mustRun(t, o, "--apt", "x=https://example.org/debian/")
	if want := "mirror-setup: apt source x: no matching entry in the host's apt sources; skipped\n"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	if strings.Contains(out, aptUpdateMsg) {
		t.Fatalf("output %q asks for apt-get update without a stanza", out)
	}
	absent(t, rooted(o, aptSourcesPath))
	raw, _ := json.Marshal(readState(t, o)["apt"])
	if got := string(raw); got != `{"requested":[{"name":"x","url":"https://example.org/debian/"}]}` {
		t.Fatalf("apt state = %s", got)
	}
}

// TestAptIdenticalStanzasOnce: the same entry in two files gives one stanza.
func TestAptIdenticalStanzasOnce(t *testing.T) {
	o := testOptions(t)
	line := "deb http://archive.ubuntu.com/ubuntu noble main\n"
	writeFile(t, rooted(o, aptSourcesListPath), []byte(line), 0o644)
	writeFile(t, rooted(o, "/etc/apt/sources.list.d/again.list"), []byte(line), 0o644)
	mustRun(t, o, "--apt", ubuntuArchiveArg)
	want := mirrorSources("Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\n")
	if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
}

// unrecognisedList holds only lines mirror-setup must not match.
const unrecognisedList = "# a comment with a CRLF ending\r\n" +
	"deb-src http://archive.ubuntu.com/ubuntu noble main\n" +
	"deb cdrom:[Ubuntu]/ noble main\n" +
	"deb file:/srv/repo noble main\n" +
	"deb mirror+http://archive.ubuntu.com/ubuntu noble main\n" +
	"deb http://x\n" +
	"# deb http://archive.ubuntu.com/ubuntu noble main\n" +
	"deb http://de.archive.ubuntu.com/ubuntu noble main\n"

// unrecognisedSources holds only stanzas mirror-setup must not match: one
// disabled, one deb-src only, one with two Enabled fields (a parse error).
const unrecognisedSources = "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble\nComponents: main\nEnabled: no\n\n" +
	"Types: deb-src\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble\nComponents: main\n\n" +
	"Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble-updates\nComponents: main\nEnabled: yes\nEnabled: yes\n"

func TestAptSourcesUnrecognisedLeftAlone(t *testing.T) {
	t.Run("nothing recognised", func(t *testing.T) {
		o := testOptions(t)
		writeFile(t, rooted(o, aptSourcesListPath), []byte(unrecognisedList), 0o644)
		writeFile(t, rooted(o, "/etc/apt/sources.list.d/other.sources"), []byte(unrecognisedSources), 0o644)
		orig := snapshot(t, o, aptSourcesListPath, "/etc/apt/sources.list.d/other.sources")
		out := mustRun(t, o, "--apt", ubuntuArchiveArg, "--exclusive")
		if !strings.Contains(out, "apt source ubuntu: no matching entry in the host's apt sources; skipped") {
			t.Fatalf("output %q lacks the skip message", out)
		}
		sameFiles(t, o, orig)
		absent(t, rooted(o, aptSourcesPath))
		mustRun(t, o, "--remove")
		sameFiles(t, o, orig)
	})
	t.Run("recognised forms among them", func(t *testing.T) {
		o := testOptions(t)
		key := "Signed-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n .\n mQINBGT0aGkBEADexample\n =AbCd\n -----END PGP PUBLIC KEY BLOCK-----\n"
		inline := "Types: deb\nURIs: https://archive.ubuntu.com/ubuntu\nSuites: noble-updates\nComponents: universe\n" + key
		crlf := "# options with spaces\r\ndeb [ arch=amd64 signed-by=/usr/share/keyrings/x.gpg ] http://archive.ubuntu.com/ubuntu noble main\r\n"
		files := map[string]string{
			aptSourcesListPath:                       unrecognisedList,
			"/etc/apt/sources.list.d/other.sources":  unrecognisedSources,
			"/etc/apt/sources.list.d/crlf.list":      crlf,
			"/etc/apt/sources.list.d/inline.sources": inline,
		}
		for p, c := range files {
			writeFile(t, rooted(o, p), []byte(c), 0o644)
		}
		out := mustRun(t, o, "--apt", ubuntuArchiveArg, "--apt", "other=https://example.org/debian/", "--exclusive")
		if !strings.Contains(out, "apt source other: no matching entry in the host's apt sources; skipped") {
			t.Fatalf("output %q lacks the skip message", out)
		}
		want := mirrorSources(
			"Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\nSigned-By: /usr/share/keyrings/x.gpg\nArchitectures: amd64\n",
			"Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble-updates\nComponents: universe\n"+key)
		if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
			t.Fatalf("op-ai-mirror.sources =\n%q\nwant\n%q", got, want)
		}
		sameFiles(t, o, map[string]string{
			aptSourcesListPath:                       unrecognisedList,
			"/etc/apt/sources.list.d/other.sources":  unrecognisedSources,
			"/etc/apt/sources.list.d/crlf.list":      "# options with spaces\r\n" + disabledMarker + "deb [ arch=amd64 signed-by=/usr/share/keyrings/x.gpg ] http://archive.ubuntu.com/ubuntu noble main\r\n",
			"/etc/apt/sources.list.d/inline.sources": inline + stanzaMarker + "\nEnabled: no\n",
		})
		mustRun(t, o, "--remove")
		sameFiles(t, o, files)
		absent(t, rooted(o, aptSourcesPath))
	})
}

func TestAptSymlinkedFileReadButNotEdited(t *testing.T) {
	o := testOptions(t)
	target := rooted(o, "/srv/ubuntu.sources")
	writeFile(t, target, []byte(ubuntuSources), 0o644)
	link := rooted(o, ubuntuSourcesPath)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	out := mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	if got, want := string(readFile(t, rooted(o, aptSourcesPath))), mirrorSources(archiveStanza, securityStanza); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
	if got := string(readFile(t, target)); got != ubuntuSources {
		t.Fatal("the link target changed")
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced (err %v)", err)
	}
	if !strings.Contains(out, ubuntuSourcesPath+": a symlink") {
		t.Fatalf("output %q does not name the symlink", out)
	}
}

func TestAptFlagsNeedApt(t *testing.T) {
	var many []string
	for i := range 17 {
		many = append(many, "s"+string(rune('a'+i))+"=https://example.org/")
	}
	cases := [][]string{
		{"--exclusive"},
		{"--apt-ignore-valid-until"},
		{"--apt", "ubuntu"},
		{"--apt", "v1=https://x/"},
		{"--apt", "ubuntu=https://a/", "--apt", "ubuntu=https://b/"},
		{"--apt", "ubuntu=https://a/,ubuntu=https://b/"},
		{"--apt", "Bad=https://a/"},
		{"--apt", "u=ftp://a/"},
		{"--apt", "u=https:///path"},
		{"--apt", "u=https://user:secret@a/"},
		{"--apt", "u=not a url"},
		{"--apt", "u=https://a/,"},
		{"--apt", strings.Join(many, ",")},
		{"--remove", "--apt", "u=https://a/"},
	}
	for _, args := range cases {
		o := testOptions(t)
		err := Run(o, args, io.Discard)
		if err == nil || exitCode(t, err) != 2 {
			t.Fatalf("%v: err = %v, want a usage error (exit 2)", args, err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("%v: the error shows the credential: %v", args, err)
		}
		absent(t, rooted(o, statePath))
	}
	o := testOptions(t)
	mustRun(t, o, "--apt", strings.Join(many[:16], ","))
}

func TestStateV3WithApt(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, environmentPath), []byte("A=1\n"), 0o644)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	mustRun(t, o, "--system-tools", "--hf", "hf")
	if v := readState(t, o)["version"]; v != float64(2) {
		t.Fatalf("version = %v, want 2", v)
	}
	// The v2 state is read and restored before the apt run applies.
	mustRun(t, o, "--apt", ubuntuArgs)
	st := readState(t, o)
	if st["version"] != float64(3) || st["environment"] != nil {
		t.Fatalf("state = %v, want version 3 without the environment block", st)
	}
	if got := string(readFile(t, rooted(o, environmentPath))); got != "A=1\n" {
		t.Fatalf("/etc/environment = %q, want restored", got)
	}
	// With both, the state is version 3 and restores both.
	mustRun(t, o, "--system-tools", "--hf", "hf", "--apt", ubuntuArgs, "--exclusive")
	if v := readState(t, o)["version"]; v != float64(3) {
		t.Fatalf("version = %v, want 3", v)
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, environmentPath))); got != "A=1\n" {
		t.Fatalf("/etc/environment = %q", got)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources {
		t.Fatalf("ubuntu.sources = %q", got)
	}
	absent(t, rooted(o, aptSourcesPath))
}

// TestReadStateRefusesForeignAptPaths: a state naming a file outside the apt
// sources or a backup outside the backup directory is refused, nothing
// touched.
func TestReadStateRefusesForeignAptPaths(t *testing.T) {
	const victim = "deb http://example.org/x noble main\n" + disabledMarker + "keep\n"
	cases := []map[string]string{
		{"path": "/etc/passwd", "backup": "/etc/op-ai-mirror/backup/passwd"},
		{"path": "/etc/apt/sources.list.d/../../passwd", "backup": "/etc/op-ai-mirror/backup/passwd"},
		{"path": "/etc/apt/sources.list.d/a..b.list", "backup": "/etc/op-ai-mirror/backup/a"},
		{"path": "/etc/apt/sources.list.d/sub/x.list", "backup": "/etc/op-ai-mirror/backup/x.list"},
		{"path": "/etc/apt/sources.list.d/x.conf", "backup": "/etc/op-ai-mirror/backup/x.conf"},
		{"path": "/etc/apt/sources.list.d/.list", "backup": "/etc/op-ai-mirror/backup/x"},
		{"path": aptSourcesPath, "backup": "/etc/op-ai-mirror/backup/x"},
		{"path": aptSourcesListPath, "backup": "/etc/shadow"},
		{"path": aptSourcesListPath, "backup": "/etc/op-ai-mirror/backup/../../shadow"},
	}
	for _, d := range cases {
		o := testOptions(t)
		writeFile(t, rooted(o, "/etc/passwd"), []byte(victim), 0o644)
		writeFile(t, rooted(o, aptSourcesListPath), []byte(victim), 0o644)
		writeFile(t, rooted(o, "/etc/shadow"), []byte("s\n"), 0o600)
		raw, _ := json.Marshal(map[string]any{
			"version": 3, "port": 7480, "files": []any{},
			"apt": map[string]any{"requested": []any{}, "disabled": []any{d}},
		})
		writeFile(t, rooted(o, statePath), raw, 0o644)
		err := Run(o, []string{"--remove"}, io.Discard)
		if err == nil || exitCode(t, err) != 1 || !strings.Contains(err.Error(), "does not manage") {
			t.Fatalf("%v: err = %v, want a refusal", d, err)
		}
		for _, p := range []string{"/etc/passwd", aptSourcesListPath} {
			if got := string(readFile(t, rooted(o, p))); got != victim {
				t.Fatalf("%v: %s touched: %q", d, p, got)
			}
		}
		if got := readFile(t, rooted(o, "/etc/shadow")); !bytes.Equal(got, []byte("s\n")) {
			t.Fatalf("%v: /etc/shadow touched", d)
		}
	}
}

// TestAptExclusiveMixedURIStanza: a stanza is disabled only when every one
// of its URIs is mirrored by an --apt source; one naming a URI no source
// mirrors stays enabled (with a warning), its twin is still written.
func TestAptExclusiveMixedURIStanza(t *testing.T) {
	const both = "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/ http://security.ubuntu.com/ubuntu/\nSuites: noble\nComponents: main\n"
	t.Run("all covered", func(t *testing.T) {
		o := testOptions(t)
		writeFile(t, rooted(o, ubuntuSourcesPath), []byte(both), 0o644)
		mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
		if got, want := string(readFile(t, rooted(o, ubuntuSourcesPath))), both+stanzaMarker+"\nEnabled: no\n"; got != want {
			t.Fatalf("ubuntu.sources = %q, want %q", got, want)
		}
		mustRun(t, o, "--remove")
		if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != both {
			t.Fatalf("ubuntu.sources = %q, want the original", got)
		}
	})
	t.Run("one URI not mirrored", func(t *testing.T) {
		o := testOptions(t)
		mixed := "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/ http://repo.example.org/ubuntu/\nSuites: noble\nComponents: main\n"
		writeFile(t, rooted(o, ubuntuSourcesPath), []byte(mixed), 0o644)
		out := mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
		if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != mixed {
			t.Fatalf("ubuntu.sources = %q, want unchanged", got)
		}
		if want := "mirror-setup: " + ubuntuSourcesPath + ": a matched entry also names URIs no --apt source mirrors; not disabled"; !strings.Contains(out, want) {
			t.Fatalf("output %q lacks %q", out, want)
		}
		if strings.Contains(out, "repo.example.org") {
			t.Fatalf("output %q names a URL", out)
		}
		want := mirrorSources("Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\n")
		if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
			t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
		}
		absent(t, rooted(o, "/etc/op-ai-mirror/backup/ubuntu.sources"))
	})
}

// TestAptFailureMidSetupRestores: a run that fails after the first original
// was disabled (the journal write of the second fails) leaves a state from
// which --remove restores every file byte for byte.
func TestAptFailureMidSetupRestores(t *testing.T) {
	o := testOptions(t)
	list := "deb http://archive.ubuntu.com/ubuntu noble main\n"
	writeFile(t, rooted(o, aptSourcesListPath), []byte(list), 0o644)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	journal := 0
	testHookWriteState = func(final bool) error {
		if final {
			return nil
		}
		// 1: op-ai-mirror.sources, 2: sources.list, 3: ubuntu.sources.
		if journal++; journal == 3 {
			return errors.New("injected journal failure")
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	if err := Run(o, []string{"--apt", ubuntuArgs, "--exclusive"}, io.Discard); err == nil {
		t.Fatal("Run succeeded, want the injected failure")
	}
	testHookWriteState = nil
	if got := string(readFile(t, rooted(o, aptSourcesListPath))); got != disabledMarker+list {
		t.Fatalf("sources.list = %q, want disabled before the failure", got)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources {
		t.Fatal("ubuntu.sources changed though its journal write failed")
	}
	mustRun(t, o, "--remove")
	sameFiles(t, o, map[string]string{aptSourcesListPath: list, ubuntuSourcesPath: ubuntuSources})
	absent(t, rooted(o, aptSourcesPath))
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/sources.list"))
	absent(t, rooted(o, statePath))
}

// TestAptFileChangedWhileEdited: a file that changes after it was read is
// not edited; its backup and journal entry go again, and --remove leaves
// the operator's change in place.
func TestAptFileChangedWhileEdited(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	changed := ubuntuSources + "# edited meanwhile\n"
	journal := 0
	testHookWriteState = func(final bool) error {
		// The second journal write is the one of ubuntu.sources, after it
		// was read for matching.
		if journal++; !final && journal == 2 {
			writeFile(t, rooted(o, ubuntuSourcesPath), []byte(changed), 0o644)
		}
		return nil
	}
	defer func() { testHookWriteState = nil }()
	out := mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	testHookWriteState = nil
	if want := "mirror-setup: " + ubuntuSourcesPath + ": changed while mirror-setup was editing it; its matched entries are not disabled"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != changed {
		t.Fatalf("ubuntu.sources = %q, want the operator's change", got)
	}
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/ubuntu.sources"))
	if apt, _ := readState(t, o)["apt"].(map[string]any); apt["disabled"] != nil {
		t.Fatalf("state records disabled files: %v", apt)
	}
	mustRun(t, o, "--remove")
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != changed {
		t.Fatalf("ubuntu.sources = %q after --remove", got)
	}
}

// TestAptAbandonedBackupNotKeptAsEarlierFile: when the backup of an
// abandoned edit cannot be removed, it is reported as unused and a later
// --remove does not keep it as "the earlier file".
func TestAptAbandonedBackupNotKeptAsEarlierFile(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	changed := ubuntuSources + "# edited meanwhile\n"
	journal := 0
	testHookWriteState = func(final bool) error {
		if journal++; !final && journal == 2 {
			writeFile(t, rooted(o, ubuntuSourcesPath), []byte(changed), 0o644)
		}
		return nil
	}
	removeBackup = func(string) error { return errors.New("injected remove failure") }
	defer func() { testHookWriteState, removeBackup = nil, os.Remove }()
	out := mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	testHookWriteState, removeBackup = nil, os.Remove
	if want := "warning: the unused backup /etc/op-ai-mirror/backup/ubuntu.sources could not be removed"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	if apt, _ := readState(t, o)["apt"].(map[string]any); apt["disabled"] != nil {
		t.Fatalf("state records the abandoned file: %v", apt)
	}
	if out := mustRun(t, o, "--remove"); strings.Contains(out, "kept the earlier") {
		t.Fatalf("--remove output %q keeps the unused backup as the earlier file", out)
	}
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != changed {
		t.Fatalf("ubuntu.sources = %q", got)
	}
}

// TestAptRestoreKeepsTwinWhileOriginalDisabled: when re-enabling an
// original fails (a full disk: writes fail, unlinks succeed), --remove
// keeps op-ai-mirror.sources and both records, so apt still has the
// mirrored repositories; the next --remove restores everything.
func TestAptRestoreKeepsTwinWhileOriginalDisabled(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	twin := string(readFile(t, rooted(o, aptSourcesPath)))
	original := rooted(o, ubuntuSourcesPath)
	renameFile = func(from, to string) error {
		if to == original {
			return errors.New("injected no space left on device")
		}
		return os.Rename(from, to)
	}
	defer func() { renameFile = os.Rename }()
	var out bytes.Buffer
	if err := Run(o, []string{"--remove"}, &out); err == nil {
		t.Fatal("--remove succeeded although the re-enable failed")
	}
	renameFile = os.Rename
	if got := string(readFile(t, rooted(o, aptSourcesPath))); got != twin {
		t.Fatalf("op-ai-mirror.sources = %q, want the twin kept", got)
	}
	if got := string(readFile(t, original)); got != exclusiveUbuntuSources() {
		t.Fatalf("ubuntu.sources = %q, want it still disabled", got)
	}
	st := readState(t, o)
	if files, _ := st["files"].([]any); len(files) != 1 {
		t.Fatalf("state files = %v, want the twin recorded", st["files"])
	}
	if apt, _ := st["apt"].(map[string]any); apt["disabled"] == nil {
		t.Fatalf("state apt = %v, want the disabled original recorded", apt)
	}

	mustRun(t, o, "--remove")
	if got := string(readFile(t, original)); got != ubuntuSources {
		t.Fatalf("ubuntu.sources =\n%s\nwant the original", got)
	}
	absent(t, rooted(o, aptSourcesPath))
	absent(t, rooted(o, statePath))
}

// TestAptDebSrcStanzaNotDisabled: --exclusive leaves a matched stanza whose
// Types also names deb-src enabled (with a warning): the twin carries deb
// only, so disabling it would drop the source packages.
func TestAptDebSrcStanzaNotDisabled(t *testing.T) {
	o := testOptions(t)
	orig := "Types: deb deb-src\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble\nComponents: main\n"
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(orig), 0o644)
	out := mustRun(t, o, "--apt", ubuntuArchiveArg, "--exclusive")
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != orig {
		t.Fatalf("ubuntu.sources = %q, want unchanged", got)
	}
	if want := "mirror-setup: " + ubuntuSourcesPath + ": a matched entry also names deb-src, which the mirror does not serve; not disabled"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	want := mirrorSources("Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\n")
	if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
		t.Fatalf("op-ai-mirror.sources = %q, want %q", got, want)
	}
	absent(t, rooted(o, "/etc/op-ai-mirror/backup/ubuntu.sources"))
}

// TestAptSchemeTwinsWithConflictingSignedBy: an http and an https original
// of one repository (two sources to apt) with different Signed-By would
// share one twin URI, and apt refuses a configuration whose entries of one
// URI and suite differ in Signed-By. The later entry is skipped with a
// message and, with --exclusive, stays enabled.
func TestAptSchemeTwinsWithConflictingSignedBy(t *testing.T) {
	o := testOptions(t)
	list := "deb https://archive.ubuntu.com/ubuntu noble main\n"
	writeFile(t, rooted(o, aptSourcesListPath), []byte(list), 0o644)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	out := mustRun(t, o, "--apt", ubuntuArgs, "--exclusive")
	if want := "mirror-setup: apt source ubuntu: an entry in " + ubuntuSourcesPath + " differs in Signed-By or Trusted"; !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	listStanza := "Types: deb\nURIs: http://127.0.0.1:7480/ubuntu/\nSuites: noble\nComponents: main\n"
	if got, want := string(readFile(t, rooted(o, aptSourcesPath))), mirrorSources(listStanza, securityStanza); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
	// The skipped archive stanza stays enabled; the security one, mirrored,
	// is disabled.
	pair := stanzaMarker + "\nEnabled: no\n"
	if got := string(readFile(t, rooted(o, ubuntuSourcesPath))); got != ubuntuSources+pair {
		t.Fatalf("ubuntu.sources =\n%s", got)
	}
	if got := string(readFile(t, rooted(o, aptSourcesListPath))); got != disabledMarker+list {
		t.Fatalf("sources.list = %q", got)
	}
	mustRun(t, o, "--remove")
	sameFiles(t, o, map[string]string{aptSourcesListPath: list, ubuntuSourcesPath: ubuntuSources})
}

// TestValidDisabledPathNeedsANameAptReads: a state may name only files apt
// reads as edited files.
func TestValidDisabledPathNeedsANameAptReads(t *testing.T) {
	for p, want := range map[string]bool{
		aptSourcesListPath:                      true,
		aptSourcesDir + "/ubuntu.sources":       true,
		aptSourcesDir + "/a_b-c:d.list":         true,
		aptSourcesDir + "/.hidden.sources":      false,
		aptSourcesDir + "/my repo.list":         false,
		aptSourcesDir + "/x~.list":              false,
		aptSourcesDir + "/op-ai-mirror.sources": false,
		aptSourcesDir + "/.list":                false,
		aptSourcesDir + "/sub/x.list":           false,
	} {
		if got := validDisabledPath(p); got != want {
			t.Errorf("validDisabledPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// TestCreateRootOnlyRemovesAPartialFile: a failed backup write leaves no
// partial backup behind.
func TestCreateRootOnlyRemovesAPartialFile(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "backup")
	err := createRootOnly(dst, func(f *os.File) error {
		_, _ = f.WriteString("half")
		return errors.New("injected copy failure")
	})
	if err == nil {
		t.Fatal("createRootOnly succeeded")
	}
	absent(t, dst)
	if err := writeNewFile(dst, []byte("whole")); err != nil || string(readFile(t, dst)) != "whole" {
		t.Fatalf("writeNewFile: %v", err)
	}
	if err := writeNewFile(dst, []byte("again")); err == nil || string(readFile(t, dst)) != "whole" {
		t.Fatalf("writeNewFile replaced an existing file (err %v)", err)
	}
}

func TestAptTrustedCopied(t *testing.T) {
	o := testOptions(t)
	writeFile(t, rooted(o, aptSourcesListPath), []byte("deb [trusted=yes] http://repo.example.org/debian bookworm main\n"), 0o644)
	writeFile(t, rooted(o, "/etc/apt/sources.list.d/internal.sources"),
		[]byte("Types: deb\nURIs: http://repo.example.org/debian\nSuites: bookworm-updates\nComponents: main\nTrusted: yes\n"), 0o644)
	mustRun(t, o, "--apt", "internal=http://repo.example.org/debian/")
	want := mirrorSources(
		"Types: deb\nURIs: http://127.0.0.1:7480/internal/\nSuites: bookworm\nComponents: main\nTrusted: yes\n",
		"Types: deb\nURIs: http://127.0.0.1:7480/internal/\nSuites: bookworm-updates\nComponents: main\nTrusted: yes\n")
	if got := string(readFile(t, rooted(o, aptSourcesPath))); got != want {
		t.Fatalf("op-ai-mirror.sources =\n%s\nwant\n%s", got, want)
	}
}

// TestAptIgnoresNamesAptIgnores: a sources.list.d file apt does not read
// (a name outside its characters) is neither matched nor edited.
func TestAptIgnoresNamesAptIgnores(t *testing.T) {
	o := testOptions(t)
	p := rooted(o, "/etc/apt/sources.list.d/my repo.list")
	writeFile(t, p, []byte("deb http://archive.ubuntu.com/ubuntu noble main\n"), 0o644)
	out := mustRun(t, o, "--apt", ubuntuArchiveArg, "--exclusive")
	if !strings.Contains(out, "apt source ubuntu: no matching entry") {
		t.Fatalf("output %q: the ignored file was matched", out)
	}
	absent(t, rooted(o, aptSourcesPath))
	if got := string(readFile(t, p)); got != "deb http://archive.ubuntu.com/ubuntu noble main\n" {
		t.Fatalf("ignored file changed: %q", got)
	}
}

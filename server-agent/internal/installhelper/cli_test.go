// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package installhelper

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// result is a decoded helper answer.
type result struct {
	OK       bool                    `json:"ok"`
	Code     string                  `json:"code"`
	Message  string                  `json:"message"`
	Protocol int                     `json:"protocol"`
	Platform string                  `json:"platform"`
	Total    uint64                  `json:"total"`
	Free     uint64                  `json:"free"`
	Exit     *int                    `json:"exit"`
	Log      string                  `json:"log"`
	Entries  []install.SnapshotEntry `json:"entries"`
	Digest   string                  `json:"digest"`
	Verified bool                    `json:"verified"`
	Class    string                  `json:"class"`
	Rehashed *int                    `json:"rehashed"`
	Stats    []StatKey               `json:"stats"`
	Final    *bool                   `json:"final_exists"`
	Staged   *bool                   `json:"staging_tree_exists"`
	Jobs     []string                `json:"jobs"`
	Features []string                `json:"features"`
	Files    []clientcfg.FileStatus  `json:"files"`
	Setup    json.RawMessage         `json:"setup"`
	Failed   []string                `json:"failed"`
}

// call runs Main and decodes its single JSON answer. It fails the test when
// stdout is not exactly one JSON object or the exit code does not match ok.
func call(t *testing.T, stdin io.Reader, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := Main(args, stdin, &out, &errb)
	dec := json.NewDecoder(bytes.NewReader(out.Bytes()))
	var r result
	if err := dec.Decode(&r); err != nil {
		t.Fatalf("%v: stdout is not JSON: %q (%v)", args, out.String(), err)
	}
	if dec.More() {
		t.Fatalf("%v: stdout holds more than one JSON value: %q", args, out.String())
	}
	if (code == 0) != r.OK || (code != 0 && code != 1) {
		t.Fatalf("%v: exit %d with ok=%v", args, code, r.OK)
	}
	if !r.OK && r.Message == "" {
		t.Fatalf("%v: failure %s without a message", args, r.Code)
	}
	return r
}

// wantCode fails unless r is a failure with code.
func wantCode(t *testing.T, r result, code string) {
	t.Helper()
	if r.OK || r.Code != code {
		t.Fatalf("got ok=%v code=%q message=%q, want code %q", r.OK, r.Code, r.Message, code)
	}
}

func wantOK(t *testing.T, r result) {
	t.Helper()
	if !r.OK {
		t.Fatalf("got code %q (%s), want ok", r.Code, r.Message)
	}
}

// frame builds the stdin of a command with a header.
func frame(t *testing.T, header any, payload []byte) io.Reader {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(len(h)))
	b.Write(h)
	b.Write(payload)
	return &b
}

// skipAsRoot skips a test of a command the helper refuses as uid 0
// (TestHelperRefusesRoot covers that case).
func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the helper refuses every command but version as root")
	}
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// tarFile is one regular file of a test archive.
type tarFile struct {
	name string
	mode int64
	body string
}

func tarGz(t *testing.T, files ...tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Typeflag: tar.TypeReg, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// listing is the archive's entry listing as the Windows agent sends it.
func listing(t *testing.T, archive []byte) []pkgfmt.Entry {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := pkgfmt.Inspect(p, pkgfmt.FormatTarGz, pkgfmt.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	return l.Entries
}

func extractHdr(entries []pkgfmt.Entry) map[string]any {
	return map[string]any{"format": pkgfmt.FormatTarGz, "entries": entries}
}

// installedTree extracts and renames a small binary package to
// <root>/binaries/tool/1.0 through the helper.
func installedTree(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() { _ = install.Unseal(root) }) // so TempDir can remove a sealed tree
	arch := tarGz(t, tarFile{"bin/tool", 0o755, "#!/bin/sh\necho hi\n"}, tarFile{"lib/data.txt", 0o644, "data"})
	wantOK(t, call(t, frame(t, extractHdr(listing(t, arch)), arch), "extract", "--root", root, "--job", "j1"))
	wantOK(t, call(t, nil, "rename", "--root", root, "--job", "j1", "--rel", "binaries/tool/1.0"))
}

func TestHelperVersion(t *testing.T) {
	r := call(t, nil, "version")
	wantOK(t, r)
	if r.Protocol != Protocol || Protocol != 1 {
		t.Fatalf("protocol %d, want %d", r.Protocol, Protocol)
	}
	if want := pkgfmt.HostPlatform(runtime.GOOS, runtime.GOARCH); r.Platform != want {
		t.Fatalf("platform %q, want %q", r.Platform, want)
	}
}

func TestHelperRefusesRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		old := geteuid
		geteuid = func() int { return 0 }
		t.Cleanup(func() { geteuid = old })
	}
	root := t.TempDir()
	for _, args := range [][]string{
		{"statfs", "--root", root},
		{"rename", "--root", root, "--job", "j", "--rel", "binaries/a/b"},
		{"run-script", "--root", root, "--rel", "binaries/a/b", "--job", "j", "--script", "s.sh", "--timeout", "1m"},
		{"seal-snapshot", "--root", root, "--rel", "binaries/a/b"},
		{"remove", "--root", root, "--staging", "--job", "j"},
		{"cancel", "--root", root, "--job", "j"},
		{"mirror-config"},
		{},                               // no command
		{"bogus"},                        // an unknown command
		{"statfs", "--no-such-flag"},     // a flag nothing defines
		{"verify", "--root", "relative"}, // a bad argument
	} {
		wantCode(t, call(t, nil, args...), CodeRootRefused)
	}
	wantOK(t, call(t, nil, "version"))
}

func TestHelperRefusesPathEscape(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	for _, args := range [][]string{
		{"statfs", "--root", "/"},
		{"statfs", "--root", root + "/../x"},
		{"statfs", "--root", "relative/dir"},
		{"statfs", "--root", root + "/"},
		{"statfs"},
		{"seal-snapshot", "--root", root, "--rel", "../x"},
		{"seal-snapshot", "--root", root, "--rel", "binaries/../../x"},
		{"seal-snapshot", "--root", root, "--rel", "binaries/a"},
		{"seal-snapshot", "--root", root, "--rel", "binaries/a/b/c"},
		{"seal-snapshot", "--root", root, "--rel", "models/nocategory/x"},
		{"seal-snapshot", "--root", root, "--rel", "other/a/b"},
		{"rename", "--root", root, "--job", "../j", "--rel", "binaries/a/b"},
		{"remove", "--root", root, "--staging", "--job", ".."},
		{"cancel", "--root", root, "--job", "../j"},
		{"cancel", "--root", root, "--job", ""},
		{"cancel", "--root", "relative", "--job", "j"},
		{
			"run-script", "--root", root, "--rel", "binaries/a/b", "--job", "j", "--script", "../s.sh", "--timeout", "1m",
			"--env", "OP_PACKAGE_NAME=a", "--env", "OP_PACKAGE_VERSION=b", "--env", "OP_PLATFORM=" + install.NativePlatform(),
		},
	} {
		wantCode(t, call(t, nil, args...), CodeBadPath)
	}
	// Nothing was created outside the root.
	if _, err := os.Lstat(filepath.Join(filepath.Dir(root), "x")); err == nil {
		t.Fatal("a path outside the root was created")
	}
}

func TestHelperRefusesLinkedComponent(t *testing.T) {
	skipAsRoot(t)
	root, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "tool", "1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "binaries")); err != nil {
		t.Fatal(err)
	}
	r := call(t, nil, "seal-snapshot", "--root", root, "--rel", "binaries/tool/1.0")
	wantCode(t, r, CodeBadPath)
	r = call(t, frame(t, map[string]any{"mode": "snapshot", "entries": []install.SnapshotEntry{{Path: "x", Type: install.EntryDir, Mode: 0o555}}}, nil),
		"verify", "--root", root, "--rel", "binaries/tool/1.0")
	wantOK(t, r)
	if r.Verified || r.Class != "unexpected file" {
		t.Fatalf("verify through a linked component: verified=%v class=%q", r.Verified, r.Class)
	}
	// rename refuses to create the final path through the link.
	arch := tarGz(t, tarFile{"x", 0o644, "x"})
	wantOK(t, call(t, frame(t, extractHdr(listing(t, arch)), arch), "extract", "--root", root, "--job", "j"))
	wantCode(t, call(t, nil, "rename", "--root", root, "--job", "j", "--rel", "binaries/tool/2.0"), CodeBadPath)
	if _, err := os.Lstat(filepath.Join(outside, "tool", "2.0")); err == nil {
		t.Fatal("rename followed the linked component")
	}
}

func TestHelperStatfs(t *testing.T) {
	skipAsRoot(t)
	r := call(t, nil, "statfs", "--root", t.TempDir())
	wantOK(t, r)
	if r.Total == 0 || r.Free > r.Total {
		t.Fatalf("total %d free %d", r.Total, r.Free)
	}
	wantCode(t, call(t, nil, "statfs", "--root", filepath.Join(t.TempDir(), "missing")), CodeRootMissing)
}

func TestHelperExtractMatchesListing(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	arch := tarGz(t, tarFile{"bin/tool", 0o755, "#!/bin/sh\n"}, tarFile{"README", 0o644, "read me"})
	entries := listing(t, arch)
	wantOK(t, call(t, frame(t, extractHdr(entries), arch), "extract", "--root", root, "--job", "j1"))
	tree := filepath.Join(root, ".staging", "j1", "tree")
	got, err := os.ReadFile(filepath.Join(tree, "README"))
	if err != nil || string(got) != "read me" {
		t.Fatalf("extracted README: %q, %v", got, err)
	}
	if fi, err := os.Stat(filepath.Join(tree, "bin", "tool")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("bin/tool not executable: %v", err)
	}

	bad := append([]pkgfmt.Entry(nil), entries...)
	for i := range bad {
		if bad[i].Path == "README" {
			bad[i].SHA256 = shaHex([]byte("other"))
		}
	}
	wantCode(t, call(t, frame(t, extractHdr(bad), arch), "extract", "--root", root, "--job", "j2"), pkgfmt.CodeListingMismatch)

	// Framing and header errors.
	wantCode(t, call(t, strings.NewReader("\x00\x00"), "extract", "--root", root, "--job", "j3"), CodeProtocol)
	wantCode(t, call(t, frame(t, map[string]any{"format": pkgfmt.FormatTarGz, "entries": entries, "extra": 1}, arch),
		"extract", "--root", root, "--job", "j3"), CodeProtocol)
	wantCode(t, call(t, frame(t, map[string]any{"format": "rar", "entries": entries}, arch),
		"extract", "--root", root, "--job", "j3"), pkgfmt.CodeFormat)
}

func TestHelperModelPutAssembleRename(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	a, b := []byte("weights-a"), []byte("tokenizer")
	put := func(i int, body []byte, size int, sum string) result {
		return call(t, frame(t, map[string]any{}, body), "model-put", "--root", root, "--job", "m1",
			"--index", strconv.Itoa(i), "--size", strconv.Itoa(size), "--sha256", sum)
	}
	wantCode(t, put(0, a, len(a)+1, shaHex(a)), install.CodeSizeMismatch)
	wantCode(t, put(0, a, len(a)-1, shaHex(a)), install.CodeSizeMismatch)
	wantCode(t, put(0, a, len(a), shaHex(b)), install.CodeHashMismatch)
	if _, err := os.Lstat(filepath.Join(root, ".staging", "m1", "files", "0")); err == nil {
		t.Fatal("a mismatched file stayed staged")
	}
	wantCode(t, put(0, a, len(a), "XYZ"), CodeBadArgs)
	wantOK(t, put(0, a, len(a), shaHex(a)))
	wantOK(t, put(1, b, len(b), shaHex(b)))

	files := map[string]any{"files": []map[string]any{{"index": 0, "rel_path": "w/a.bin"}, {"index": 1, "rel_path": "tok.json"}}}
	wantCode(t, call(t, frame(t, map[string]any{"files": []map[string]any{{"index": 0, "rel_path": "../x"}}}, nil),
		"assemble", "--root", root, "--job", "m1"), CodeBadArgs)
	wantOK(t, call(t, frame(t, files, nil), "assemble", "--root", root, "--job", "m1"))
	wantOK(t, call(t, nil, "rename", "--root", root, "--job", "m1", "--rel", "models/chat/m"))
	got, err := os.ReadFile(filepath.Join(root, "models", "chat", "m", "w", "a.bin"))
	if err != nil || !bytes.Equal(got, a) {
		t.Fatalf("installed model file: %q, %v", got, err)
	}
	// The final path exists now: a second rename refuses.
	wantOK(t, put(0, a, len(a), shaHex(a)))
	wantOK(t, call(t, frame(t, map[string]any{"files": []map[string]any{{"index": 0, "rel_path": "a"}}}, nil), "assemble", "--root", root, "--job", "m1"))
	wantCode(t, call(t, nil, "rename", "--root", root, "--job", "m1", "--rel", "models/chat/m"), install.CodeTargetExists)
	wantCode(t, call(t, nil, "rename", "--root", root, "--job", "nope", "--rel", "models/chat/n"), install.CodeIOFailed)

	wantOK(t, call(t, nil, "remove", "--root", root, "--staging", "--job", "m1"))
	if _, err := os.Lstat(filepath.Join(root, ".staging", "m1")); err == nil {
		t.Fatal("staging of the job was not removed")
	}
	wantOK(t, call(t, nil, "remove", "--root", root, "--staging", "--job", "m1")) // idempotent
}

func TestHelperRunScript(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	script := "#!/bin/sh\necho \"dir=$OP_INSTALL_DIR name=$OP_PACKAGE_NAME path=$PATH\"\necho built > out.txt\nenv | sort > env.txt\nexit ${FAIL:-0}\n"
	if err := os.WriteFile(filepath.Join(final, "setup.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"--env", "OP_PACKAGE_NAME=tool", "--env", "OP_PACKAGE_VERSION=1.0", "--env", "OP_PLATFORM=" + install.NativePlatform()}
	args := append([]string{"run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "setup.sh", "--timeout", "1m"}, env...)

	r := call(t, nil, args...)
	wantOK(t, r)
	if r.Exit == nil || *r.Exit != 0 || !strings.Contains(r.Log, "dir="+final+" name=tool") {
		t.Fatalf("exit %v log %q", r.Exit, r.Log)
	}
	raw, err := os.ReadFile(filepath.Join(final, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		k, _, _ := strings.Cut(line, "=")
		if k != "PWD" && k != "SHLVL" && k != "_" && k != "OLDPWD" { // set by sh itself
			names = append(names, k)
		}
	}
	want := "HOME LANG OP_INSTALL_DIR OP_MIRROR_CA_FILE OP_MIRROR_PIP_INDEX_URL OP_PACKAGE_NAME OP_PACKAGE_VERSION OP_PLATFORM PATH TMPDIR"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("script env names %q, want %q", got, want)
	}

	for _, bad := range [][]string{
		{"--env", "FAIL=3"},
		{"--env", "PATH=/tmp"},
		{"--env", "OP_INSTALL_DIR=/elsewhere"},
		{"--env", "OP_PACKAGE_NAME=other"}, // a duplicate
		{"--env", "NOEQUALS"},
		{"--env", "HOME=/somewhere/else"},
		{"--env", "TMPDIR=/somewhere/else"},
	} {
		wantCode(t, call(t, nil, append(append([]string(nil), args...), bad...)...), CodeBadArgs)
	}
	// HOME and TMPDIR may only be repeated with the helper's own values.
	home, tmp := os.Getenv("HOME"), os.Getenv("TMPDIR")
	if tmp == "" {
		tmp = "/tmp"
	}
	if home != "" {
		wantOK(t, call(t, nil, append(append([]string(nil), args...), "--env", "HOME="+home, "--env", "TMPDIR="+tmp)...))
	}
	// The package facts must be rel's name and version.
	base := args[:len(args)-len(env)]
	for _, facts := range [][]string{
		{"OP_PACKAGE_NAME=other", "OP_PACKAGE_VERSION=1.0"},
		{"OP_PACKAGE_NAME=tool", "OP_PACKAGE_VERSION=2.0"},
	} {
		wantCode(t, call(t, nil, append(append([]string(nil), base...), "--env", facts[0], "--env", facts[1],
			"--env", "OP_PLATFORM="+install.NativePlatform())...), CodeBadArgs)
	}
	// Only binary packages have install scripts.
	wantCode(t, call(t, nil, "run-script", "--root", root, "--rel", "models/chat/m", "--job", "j1", "--script", "setup.sh", "--timeout", "1m",
		"--env", "OP_PACKAGE_NAME=m", "--env", "OP_PACKAGE_VERSION=1", "--env", "OP_PLATFORM="+install.NativePlatform()), CodeBadPath)
	// A helper built for an unknown platform runs no script.
	nativePlatform = func() string { return "" }
	wantCode(t, call(t, nil, append(append([]string(nil), base...), "--env", "OP_PACKAGE_NAME=tool", "--env", "OP_PACKAGE_VERSION=1.0",
		"--env", "OP_PLATFORM=")...), install.CodePlatformMismatch)
	nativePlatform = install.NativePlatform
	wantCode(t, call(t, nil, "run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "setup.sh", "--timeout", "1m"), CodeBadArgs)
	wantCode(t, call(t, nil, append(append([]string(nil), args[:len(args)-len(env)]...),
		"--env", "OP_PACKAGE_NAME=tool", "--env", "OP_PACKAGE_VERSION=1.0", "--env", "OP_PLATFORM=other-platform")...), install.CodePlatformMismatch)
	wantCode(t, call(t, nil, "run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "setup.sh", "--timeout", "0s"), CodeBadArgs)

	// A failing script: its exit code and log.
	if err := os.WriteFile(filepath.Join(final, "fail.sh"), []byte("echo oops; exit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r = call(t, nil, append([]string{"run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "fail.sh", "--timeout", "1m"}, env...)...)
	wantCode(t, r, install.CodeScriptFailed)
	if r.Exit == nil || *r.Exit != 3 || !strings.Contains(r.Log, "oops") {
		t.Fatalf("failed script: exit %v log %q", r.Exit, r.Log)
	}

	// The helper's own timeout.
	if err := os.WriteFile(filepath.Join(final, "slow.sh"), []byte("echo slow; sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r = call(t, nil, append([]string{"run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "slow.sh", "--timeout", "300ms"}, env...)...)
	wantCode(t, r, install.CodeScriptTimeout)
	if time.Since(start) > 10*time.Second || !strings.Contains(r.Log, "slow") {
		t.Fatalf("timeout took %v, log %q", time.Since(start), r.Log)
	}
}

func TestHelperRunScriptCancelOnEOF(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	// The script starts a grandchild in its group and records its pid.
	script := "sleep 60 &\necho $! > child.pid\necho started\nwait\n"
	if err := os.WriteFile(filepath.Join(final, "s.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	done := make(chan result, 1)
	go func() {
		done <- call(t, pr, "run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "s.sh", "--timeout", "1m",
			"--env", "OP_PACKAGE_NAME=tool", "--env", "OP_PACKAGE_VERSION=1.0", "--env", "OP_PLATFORM="+install.NativePlatform())
	}()
	var pid int
	deadline := time.Now().Add(10 * time.Second)
	for pid == 0 {
		if raw, err := os.ReadFile(filepath.Join(final, "child.pid")); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the script never started its child")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = pw.Close() // EOF on stdin: cancel
	start := time.Now()
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run-script did not return after stdin EOF")
	}
	wantCode(t, r, CodeCancelled)
	for syscall.Kill(pid, 0) == nil {
		if time.Since(start) > 2*time.Second {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the script's child survived the cancel for 2 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(r.Log, "started") {
		t.Fatalf("log %q", r.Log)
	}
}

func TestHelperSealSnapshotVerify(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	if err := os.Symlink("/usr/bin/python3", filepath.Join(final, "bin", "python")); err != nil {
		t.Fatal(err)
	}
	r := call(t, nil, "seal-snapshot", "--root", root, "--rel", "binaries/tool/1.0", "--entrypoint", "bin/tool")
	wantOK(t, r)
	disk, err := install.TakeSnapshot(final)
	if err != nil {
		t.Fatal(err)
	}
	if r.Digest != install.SnapshotDigest(disk) || r.Digest != install.SnapshotDigest(r.Entries) || len(r.Entries) != len(disk) {
		t.Fatalf("digest %s, entries %d; the tree's %s, %d", r.Digest, len(r.Entries), install.SnapshotDigest(disk), len(disk))
	}
	if fi, _ := os.Stat(filepath.Join(final, "lib", "data.txt")); fi.Mode().Perm()&0o222 != 0 {
		t.Fatal("seal-snapshot did not seal")
	}
	if len(r.Stats) != 2 { // the two files
		t.Fatalf("seal-snapshot stats %d, want 2", len(r.Stats))
	}

	verify := func(cache []StatKey) result {
		return call(t, frame(t, map[string]any{"mode": "snapshot", "entries": r.Entries, "cache": cache}, nil),
			"verify", "--root", root, "--rel", "binaries/tool/1.0")
	}
	if fromSeal := verify(r.Stats); !fromSeal.Verified || *fromSeal.Rehashed != 0 {
		t.Fatalf("verify with seal-snapshot stats: verified=%v rehashed %d", fromSeal.Verified, *fromSeal.Rehashed)
	}
	cold := verify(nil)
	wantOK(t, cold)
	if !cold.Verified || cold.Class != "" || cold.Rehashed == nil || *cold.Rehashed != 2 || len(cold.Stats) != 2 {
		t.Fatalf("cold verify: verified=%v class=%q rehashed=%v stats=%d", cold.Verified, cold.Class, cold.Rehashed, len(cold.Stats))
	}
	warm := verify(cold.Stats)
	if !warm.Verified || *warm.Rehashed != 0 || len(warm.Stats) != 2 {
		t.Fatalf("warm verify: verified=%v rehashed=%d stats=%d", warm.Verified, *warm.Rehashed, len(warm.Stats))
	}
	// A file changed since the cache was taken is hashed again, not trusted.
	_ = os.Chmod(filepath.Join(final, "lib"), 0o755)
	_ = os.Chmod(filepath.Join(final, "lib", "data.txt"), 0o644)
	if err := os.WriteFile(filepath.Join(final, "lib", "data.txt"), []byte("DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(final, "lib", "data.txt"), 0o444)
	_ = os.Chmod(filepath.Join(final, "lib"), 0o555)
	changed := verify(warm.Stats)
	if changed.Verified || changed.Class != "file changed" || *changed.Rehashed != 1 {
		t.Fatalf("changed file: verified=%v class=%q rehashed=%d", changed.Verified, changed.Class, *changed.Rehashed)
	}
	// A foreign file (data.txt restored first).
	_ = os.Chmod(filepath.Join(final, "lib"), 0o755)
	_ = os.Chmod(filepath.Join(final, "lib", "data.txt"), 0o644)
	if err := os.WriteFile(filepath.Join(final, "lib", "data.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(final, "lib", "data.txt"), 0o444)
	_ = os.Chmod(filepath.Join(final, "lib"), 0o555)
	if v := verify(warm.Stats); !v.Verified {
		t.Fatalf("restored file: class %q", v.Class)
	}
	_ = os.Chmod(final, 0o755)
	if err := os.WriteFile(filepath.Join(final, "planted.so"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if v := verify(nil); v.Verified || v.Class != "unexpected file" {
		t.Fatalf("planted file: verified=%v class=%q", v.Verified, v.Class)
	}
	wantCode(t, call(t, frame(t, map[string]any{"mode": "other", "entries": r.Entries}, nil),
		"verify", "--root", root, "--rel", "binaries/tool/1.0"), CodeBadArgs)
	_ = os.Remove(filepath.Join(final, "planted.so"))
	// A cache key with the file's stat but another hash: the hash comes from
	// the key, so the file is refused without being hashed.
	if v := verify(nil); !v.Verified {
		t.Fatalf("restored tree: class %q", v.Class)
	}
	fresh := verify(nil).Stats
	for i := range fresh {
		if fresh[i].Path == "bin/tool" {
			fresh[i].SHA256 = shaHex([]byte("something else"))
		}
	}
	if v := verify(fresh); v.Verified || v.Class != "file changed" || *v.Rehashed != 0 {
		t.Fatalf("forged cache hash: verified=%v class=%q rehashed=%d", v.Verified, v.Class, *v.Rehashed)
	}
	// An empty snapshot is never one the agent took.
	wantCode(t, call(t, frame(t, map[string]any{"mode": "snapshot", "entries": []install.SnapshotEntry{}}, nil),
		"verify", "--root", root, "--rel", "binaries/tool/1.0"), CodeBadArgs)
	wantCode(t, call(t, frame(t, map[string]any{"mode": "snapshot", "entries": []install.SnapshotEntry{}}, nil),
		"remove", "--root", root, "--rel", "binaries/tool/1.0"), CodeBadArgs)
	wantCode(t, call(t, nil, "seal-snapshot", "--root", root, "--rel", "binaries/tool/1.0", "--entrypoint", "lib/data.txt"), install.CodeEntrypointMissing)
}

func TestHelperVerifyAndRemoveArchive(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	files := []map[string]any{
		{"rel_path": "bin/tool", "size": len("#!/bin/sh\necho hi\n"), "sha256": shaHex([]byte("#!/bin/sh\necho hi\n")), "executable": true},
		{"rel_path": "lib/data.txt", "size": 4, "sha256": shaHex([]byte("data"))},
	}
	verify := func(cache []StatKey) result {
		return call(t, frame(t, map[string]any{"mode": "archive", "entries": files, "cache": cache}, nil),
			"verify", "--root", root, "--rel", "binaries/tool/1.0")
	}
	cold := verify(nil)
	if !cold.Verified || *cold.Rehashed != 2 {
		t.Fatalf("archive verify: verified=%v class=%q rehashed=%v", cold.Verified, cold.Class, cold.Rehashed)
	}
	if warm := verify(cold.Stats); !warm.Verified || *warm.Rehashed != 0 {
		t.Fatalf("warm archive verify rehashed %d", *warm.Rehashed)
	}
	// Today's tree rules: no symlinks in an archive package.
	if err := os.Symlink("tool", filepath.Join(final, "bin", "alias")); err != nil {
		t.Fatal(err)
	}
	if v := verify(cold.Stats); v.Verified || v.Class != "unexpected file" {
		t.Fatalf("symlink in an archive package: verified=%v class=%q", v.Verified, v.Class)
	}
	_ = os.Remove(filepath.Join(final, "bin", "alias"))

	// remove follows the file list, keeps foreign files, is idempotent.
	rm := func() result {
		return call(t, frame(t, map[string]any{"mode": "archive", "entries": files}, nil), "remove", "--root", root, "--rel", "binaries/tool/1.0")
	}
	if err := os.WriteFile(filepath.Join(final, "foreign"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantOK(t, rm())
	if _, err := os.Lstat(filepath.Join(final, "foreign")); err != nil {
		t.Fatal("a foreign file was removed")
	}
	if _, err := os.Lstat(filepath.Join(final, "bin", "tool")); err == nil {
		t.Fatal("a listed file stayed")
	}
	_ = os.Remove(filepath.Join(final, "foreign"))
	wantOK(t, rm())
	if _, err := os.Lstat(final); err == nil {
		t.Fatal("the emptied package directory stayed")
	}
	wantOK(t, rm())
}

func TestHelperRemoveSnapshot(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	outside := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(final, "lib", "link")); err != nil {
		t.Fatal(err)
	}
	snap := call(t, nil, "seal-snapshot", "--root", root, "--rel", "binaries/tool/1.0")
	wantOK(t, snap)
	rm := func() result {
		return call(t, frame(t, map[string]any{"mode": "snapshot", "entries": snap.Entries}, nil), "remove", "--root", root, "--rel", "binaries/tool/1.0")
	}
	// A foreign file in a sealed directory: package_changed, the rest goes.
	_ = os.Chmod(filepath.Join(final, "bin"), 0o755)
	if err := os.WriteFile(filepath.Join(final, "bin", "foreign"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(final, "bin"), 0o555)
	wantCode(t, rm(), install.CodePackageChanged)
	if _, err := os.Lstat(filepath.Join(final, "lib")); err == nil {
		t.Fatal("the package's own entries stayed")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
		t.Fatal("the link target outside the package was touched")
	}
	_ = os.Remove(filepath.Join(final, "bin", "foreign"))
	wantOK(t, rm())
	if _, err := os.Lstat(final); err == nil {
		t.Fatal("the package stayed")
	}
	wantOK(t, rm())
	wantCode(t, call(t, frame(t, map[string]any{"mode": "snapshot", "entries": []map[string]any{{"path": "../x", "type": "file"}}}, nil),
		"remove", "--root", root, "--rel", "binaries/tool/1.0"), CodeBadArgs)
}

func TestHelperHeaderFraming(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	raw := func(n uint32, body string) io.Reader {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.BigEndian, n)
		b.WriteString(body)
		return &b
	}
	for name, in := range map[string]io.Reader{
		"empty stdin":      strings.NewReader(""),
		"short length":     strings.NewReader("\x00\x00"),
		"zero length":      raw(0, "{}"),
		"oversize length":  raw(maxHeaderBytes+1, "{}"),
		"maximal, no body": raw(maxHeaderBytes, ""),
		"truncated body":   raw(100, `{"mode":"snapshot"`),
		"two values":       raw(4, "{}{}"),
		"not an object":    raw(2, "[]"),
		"unknown field":    raw(11, `{"other":1}`),
	} {
		r := call(t, in, "verify", "--root", root, "--rel", "binaries/tool/1.0")
		if r.OK || r.Code != CodeProtocol {
			t.Errorf("%s: got ok=%v code=%q, want %s", name, r.OK, r.Code, CodeProtocol)
		}
	}
	// A truncated extract header never reaches the archive.
	wantCode(t, call(t, raw(1000, `{"format":"tar.gz"`), "extract", "--root", root, "--job", "j"), CodeProtocol)
	if _, err := os.Lstat(filepath.Join(root, ".staging")); err == nil {
		t.Fatal("a refused header created staging")
	}
}

// TestHelperStagingLinks plants links at .staging and .staging/<job>: no
// command writes through one.
func TestHelperStagingLinks(t *testing.T) {
	skipAsRoot(t)
	arch := tarGz(t, tarFile{"x", 0o644, "x"})
	extract := func(root string) result {
		return call(t, frame(t, extractHdr(listing(t, arch)), arch), "extract", "--root", root, "--job", "j")
	}
	put := func(root string) result {
		return call(t, frame(t, map[string]any{}, []byte("a")), "model-put", "--root", root, "--job", "j",
			"--index", "0", "--size", "1", "--sha256", shaHex([]byte("a")))
	}
	for _, at := range []string{".staging", ".staging/j"} {
		root, outside := t.TempDir(), t.TempDir()
		if at == ".staging/j" {
			if err := os.Mkdir(filepath.Join(root, ".staging"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(outside, filepath.Join(root, filepath.FromSlash(at))); err != nil {
			t.Fatal(err)
		}
		wantCode(t, extract(root), CodeBadPath)
		wantCode(t, put(root), CodeBadPath)
		if names, _ := os.ReadDir(outside); len(names) != 0 {
			t.Fatalf("link at %s: %d entries written through it", at, len(names))
		}
		marker := filepath.Join(outside, "keep")
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		r := call(t, nil, "remove", "--root", root, "--staging", "--job", "j")
		if at == ".staging" {
			wantCode(t, r, CodeBadPath)
		} else {
			// The job's staging entry is a link: it is removed as a link.
			wantOK(t, r)
			if _, err := os.Lstat(filepath.Join(root, ".staging", "j")); err == nil {
				t.Fatal("the planted link stayed")
			}
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("link at %s: remove --staging reached through it", at)
		}
	}
}

// TestHelperRemoveTree: remove mode "tree" removes an unsnapshotted
// (interrupted or failed scripted) package tree whole, whatever the script
// left in it, never following a link; it refuses entries and a cache, a
// linked parent component, and is idempotent.
func TestHelperRemoveTree(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	outside := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// What a script leaves: new files, a link out of the package, a
	// directory without any permission, and a sealed tree.
	if err := os.MkdirAll(filepath.Join(final, "venv", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(final, "venv", "deep", "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(final, "venv", "python")); err != nil {
		t.Fatal(err)
	}
	if err := install.Seal(final); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(final, "venv", "deep"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(final, 0o000); err != nil {
		t.Fatal(err)
	}
	rm := func(header any, rel string) result {
		return call(t, frame(t, header, nil), "remove", "--root", root, "--rel", rel)
	}
	tree := map[string]any{"mode": "tree"}
	wantCode(t, rm(map[string]any{"mode": "tree", "entries": []any{}}, "binaries/tool/1.0"), CodeBadArgs)
	wantCode(t, rm(map[string]any{"mode": "tree", "cache": []StatKey{{Path: "a"}}}, "binaries/tool/1.0"), CodeBadArgs)
	if _, err := os.Lstat(final); err != nil {
		t.Fatal("a refused remove touched the package")
	}
	wantOK(t, rm(tree, "binaries/tool/1.0"))
	if _, err := os.Lstat(final); !os.IsNotExist(err) {
		t.Fatalf("the package stayed: %v", err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
		t.Fatal("the link target outside the package was touched")
	}
	wantOK(t, rm(tree, "binaries/tool/1.0")) // idempotent
	wantOK(t, rm(tree, "models/chat/none"))  // a missing parent: nothing there

	// A link at the package path is removed as a link.
	if err := os.Symlink(filepath.Dir(outside), final); err != nil {
		t.Fatal(err)
	}
	wantOK(t, rm(tree, "binaries/tool/1.0"))
	if _, err := os.Lstat(final); !os.IsNotExist(err) {
		t.Fatal("the link at the package path stayed")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
		t.Fatal("the link at the package path was followed")
	}

	// A linked parent component: refused, the target untouched.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "2.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "binaries", "linked")); err != nil {
		t.Fatal(err)
	}
	wantCode(t, rm(tree, "binaries/linked/2.0"), CodeBadPath)
	if _, err := os.Lstat(filepath.Join(other, "2.0")); err != nil {
		t.Fatal("a remove through a linked component touched its target")
	}
}

// TestHelperProbe: probe tells whether the final path and the job's staged
// tree exist, never following a link and changing nothing.
func TestHelperProbe(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	probe := func(rel, job string) result {
		return call(t, nil, "probe", "--root", root, "--rel", rel, "--job", job)
	}
	want := func(r result, final, staged bool) {
		t.Helper()
		wantOK(t, r)
		if r.Final == nil || r.Staged == nil || *r.Final != final || *r.Staged != staged {
			t.Fatalf("probe = final %v staged %v, want %v %v", r.Final, r.Staged, final, staged)
		}
	}
	want(probe("binaries/tool/1.0", "j1"), false, false)
	arch := tarGz(t, tarFile{"bin/tool", 0o755, "#!/bin/sh\n"})
	wantOK(t, call(t, frame(t, extractHdr(listing(t, arch)), arch), "extract", "--root", root, "--job", "j1"))
	want(probe("binaries/tool/1.0", "j1"), false, true)
	wantOK(t, call(t, nil, "rename", "--root", root, "--job", "j1", "--rel", "binaries/tool/1.0"))
	want(probe("binaries/tool/1.0", "j1"), true, false)

	// A link at the final path exists (not followed); a link as the staged
	// tree is not a staged tree.
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "binaries", "tool", "2.0")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".staging", "j2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".staging", "j2", "tree")); err != nil {
		t.Fatal(err)
	}
	want(probe("binaries/tool/2.0", "j2"), true, false)

	// Linked components are refused, bad shapes too.
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "binaries", "linked")); err != nil {
		t.Fatal(err)
	}
	wantCode(t, probe("binaries/linked/1.0", "j1"), CodeBadPath)
	wantCode(t, probe("../x", "j1"), CodeBadPath)
	wantCode(t, probe("binaries/tool/1.0", "../j"), CodeBadPath)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".staging", "j3")); err != nil {
		t.Fatal(err)
	}
	wantCode(t, probe("binaries/tool/1.0", "j3"), CodeBadPath)
}

// TestHelperStagingList lists the job directories below .staging.
func TestHelperStagingList(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	list := func() result { return call(t, nil, "staging-list", "--root", root) }
	if r := list(); !r.OK || r.Jobs == nil || len(r.Jobs) != 0 {
		t.Fatalf("no staging: %+v", r)
	}
	for _, d := range []string{"job-b", "job-a", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(root, ".staging", d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if r := list(); !r.OK || strings.Join(r.Jobs, ",") != "job-a,job-b" {
		t.Fatalf("jobs = %v", r.Jobs)
	}
	other := t.TempDir()
	if err := os.RemoveAll(filepath.Join(root, ".staging")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, ".staging")); err != nil {
		t.Fatal(err)
	}
	wantCode(t, list(), CodeBadPath)
}

func TestHelperVersionFeatures(t *testing.T) {
	r := call(t, nil, "version")
	wantOK(t, r)
	if got := strings.Join(r.Features, ","); got != "mirror_env,mirror_config,mirror_env_hf,mirror_setup_apt_oci" {
		t.Fatalf("features = %v, want [mirror_env mirror_config mirror_env_hf mirror_setup_apt_oci]", r.Features)
	}
}

// helperMirrorEnv is the agent's own clientcfg.Env for a profile with a
// primary and an extra pypi source.
func helperMirrorEnv() []string {
	return clientcfg.Env(clientcfg.Profile{Host: "127.0.0.1", Port: 7480, PyPI: []clientcfg.PySource{
		{Name: "pypi", Primary: true}, {Name: "pytorch-cu128"},
	}})
}

func TestHelperAcceptsMirrorEnv(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	if err := os.WriteFile(filepath.Join(final, "setup.sh"), []byte("#!/bin/sh\nenv | sort > env.txt\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", "j1", "--script", "setup.sh", "--timeout", "1m",
		"--env", "OP_PACKAGE_NAME=tool", "--env", "OP_PACKAGE_VERSION=1.0", "--env", "OP_PLATFORM=" + install.NativePlatform(),
	}
	withMirror := append([]string(nil), args...)
	for _, kv := range helperMirrorEnv() {
		withMirror = append(withMirror, "--env", kv)
	}
	wantOK(t, call(t, nil, withMirror...))
	raw, err := os.ReadFile(filepath.Join(final, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	for _, kv := range helperMirrorEnv() {
		k, v, _ := strings.Cut(kv, "=")
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("script env %s = %q (set %v), want %q", k, g, ok, v)
		}
	}

	// A mirror without pypi sources: the helper still sets the empty
	// OP_MIRROR_PIP_INDEX_URL hook.
	noPyPI := append([]string(nil), args...)
	for _, kv := range clientcfg.Env(clientcfg.Profile{Host: "127.0.0.1", Port: 7480}) {
		noPyPI = append(noPyPI, "--env", kv)
	}
	wantOK(t, call(t, nil, noPyPI...))
	raw, err = os.ReadFile(filepath.Join(final, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\nOP_MIRROR_PIP_INDEX_URL=\n") || !strings.Contains(string(raw), "\nOP_MIRROR_URL=http://127.0.0.1:7480/\n") {
		t.Fatalf("script env without pypi:\n%s", raw)
	}

	// A mirror name twice, or a name outside clientcfg.EnvNames, is refused.
	for _, bad := range [][]string{
		{"--env", "PIP_INDEX_URL=http://a/", "--env", "PIP_INDEX_URL=http://b/"},
		{"--env", "PIP_TRUSTED_HOST=x"},
		{"--env", "pip_index_url=http://a/"},
		{"--env", "OP_MIRROR_CA_FILE=/etc/ssl/evil.pem"}, // always empty
	} {
		wantCode(t, call(t, nil, append(append([]string(nil), args...), bad...)...), CodeBadArgs)
	}
}

// mirrorHome points HOME and the setup state at temp paths for one test.
func mirrorHome(t *testing.T) (home, state string) {
	t.Helper()
	skipAsRoot(t)
	home = t.TempDir()
	t.Setenv("HOME", home)
	state = filepath.Join(t.TempDir(), "state.json")
	old := setupStatePath
	setupStatePath = state
	t.Cleanup(func() { setupStatePath = old })
	return home, state
}

func filesOf(r result) string {
	var parts []string
	for _, f := range r.Files {
		parts = append(parts, f.Name+"="+string(f.State))
	}
	return strings.Join(parts, " ")
}

func TestHelperMirrorConfig(t *testing.T) {
	home, state := mirrorHome(t)
	profile := clientcfg.Profile{Host: "127.0.0.1", Port: 7480, PyPI: []clientcfg.PySource{{Name: "pypi", Primary: true}}}
	hdr := map[string]any{"pip_conf": string(clientcfg.PipConf(profile)), "uv_toml": string(clientcfg.UVToml(profile))}
	pip := filepath.Join(home, ".config", "pip", "pip.conf")
	uv := filepath.Join(home, ".config", "uv", "uv.toml")

	// Written, then unchanged; no setup state yet.
	r := call(t, frame(t, hdr, nil), "mirror-config")
	wantOK(t, r)
	if got := filesOf(r); got != "pip.conf=written uv.toml=written" {
		t.Fatalf("files = %s", got)
	}
	if string(r.Setup) != "null" {
		t.Fatalf("setup = %s, want null", r.Setup)
	}
	for p, want := range map[string][]byte{pip: clientcfg.PipConf(profile), uv: clientcfg.UVToml(profile)} {
		if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, want) {
			t.Fatalf("%s = %q (%v), want %q", filepath.Base(p), b, err, want)
		}
	}
	// The --root every WSLTarget.Call adds is ignored.
	r = call(t, frame(t, hdr, nil), "mirror-config", "--root", "/srv/ai")
	wantOK(t, r)
	if got := filesOf(r); got != "pip.conf=unchanged uv.toml=unchanged" {
		t.Fatalf("files = %s", got)
	}

	// The setup state travels verbatim when it is valid JSON.
	if err := os.WriteFile(state, []byte(`{"port":7480,"system_tools":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r = call(t, frame(t, hdr, nil), "mirror-config")
	wantOK(t, r)
	if string(r.Setup) != `{"port":7480,"system_tools":true}` {
		t.Fatalf("setup = %s", r.Setup)
	}
	if err := os.WriteFile(state, []byte(`{"port":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if r = call(t, frame(t, hdr, nil), "mirror-config"); string(r.Setup) != "null" {
		t.Fatalf("setup of an invalid state = %s, want null", r.Setup)
	}

	// A user-owned uv.toml stays; pip.conf is still the agent's.
	userUV := "[[index]]\nname = \"mine\"\nurl = \"https://example.invalid/simple/\"\n"
	if err := os.WriteFile(uv, []byte(userUV), 0o644); err != nil {
		t.Fatal(err)
	}
	r = call(t, frame(t, hdr, nil), "mirror-config")
	if got := filesOf(r); got != "pip.conf=unchanged uv.toml=user_owned" {
		t.Fatalf("files = %s", got)
	}

	// Remove: the agent's pip.conf goes, the user's uv.toml stays.
	r = call(t, frame(t, map[string]any{"remove": true}, nil), "mirror-config", "--root", "/srv/ai")
	wantOK(t, r)
	if got := filesOf(r); got != "pip.conf=removed uv.toml=user_owned" {
		t.Fatalf("files = %s", got)
	}
	if _, err := os.Lstat(pip); !os.IsNotExist(err) {
		t.Fatalf("pip.conf still there: %v", err)
	}
	if b, err := os.ReadFile(uv); err != nil || string(b) != userUV {
		t.Fatalf("user uv.toml changed: %q (%v)", b, err)
	}

	// Malformed requests.
	for _, h := range []map[string]any{
		{},
		{"pip_conf": hdr["pip_conf"]},
		{"remove": true, "pip_conf": hdr["pip_conf"], "uv_toml": hdr["uv_toml"]},
		{"pip_conf": "[global]\n", "uv_toml": hdr["uv_toml"]}, // no marker: would hand the file to the user
		{"pip_conf": hdr["pip_conf"], "uv_toml": clientcfg.Marker},
	} {
		wantCode(t, call(t, frame(t, h, nil), "mirror-config"), CodeBadArgs)
	}
	wantCode(t, call(t, frame(t, map[string]any{"bogus": 1}, nil), "mirror-config"), CodeProtocol)
	wantCode(t, call(t, nil, "mirror-config"), CodeProtocol)
	wantCode(t, call(t, frame(t, hdr, nil), "mirror-config", "--job", "j"), CodeBadArgs)
}

// TestHelperMirrorConfigPartialFailure: one file failing does not hide the
// other's outcome; the failure answer names the failed file and still
// carries the states and the setup.
func TestHelperMirrorConfigPartialFailure(t *testing.T) {
	home, state := mirrorHome(t)
	if err := os.WriteFile(state, []byte(`{"port":7480}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// uv.toml's directory cannot be created: a file is in the way.
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "uv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	profile := clientcfg.Profile{Host: "127.0.0.1", Port: 7480, PyPI: []clientcfg.PySource{{Name: "pypi", Primary: true}}}
	hdr := map[string]any{"pip_conf": string(clientcfg.PipConf(profile)), "uv_toml": string(clientcfg.UVToml(profile))}
	r := call(t, frame(t, hdr, nil), "mirror-config")
	wantCode(t, r, install.CodeIOFailed)
	if got := filesOf(r); got != "pip.conf=written" {
		t.Fatalf("files = %s, want pip.conf=written", got)
	}
	if strings.Join(r.Failed, ",") != "uv.toml" {
		t.Fatalf("failed = %v, want [uv.toml]", r.Failed)
	}
	if string(r.Setup) != `{"port":7480}` {
		t.Fatalf("setup = %s", r.Setup)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".config", "pip", "pip.conf")); err != nil || !bytes.Equal(b, clientcfg.PipConf(profile)) {
		t.Fatalf("pip.conf = %q (%v)", b, err)
	}
	if strings.Contains(r.Message, home) {
		t.Fatalf("the message carries a path: %q", r.Message)
	}
}

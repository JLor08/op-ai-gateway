// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"os/user"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Error codes of a scripted install (a binary package whose op-package.json
// names an install script).
const (
	// CodeScriptsNotAllowed: install_allow_scripts is off (or scripts never
	// run here, as natively on Windows).
	CodeScriptsNotAllowed = "install.scripts_not_allowed"
	// CodePlatformMismatch: the descriptor's platform is not this host's.
	CodePlatformMismatch = "install.platform_mismatch"
	// CodeScriptFailed: the script could not start, exited non-zero, or left
	// a tree that cannot be snapshotted (a special file).
	CodeScriptFailed = "install.script_failed"
	// CodeScriptTimeout: the script ran longer than install_script_timeout.
	CodeScriptTimeout = "install.script_timeout"
	// CodeScriptInterrupted: the agent stopped while the script ran (a
	// crash); the next start removed the tree. The job is not run again.
	CodeScriptInterrupted = "install.script_interrupted"
	// CodeEntrypointMissing: an entry point is not an executable regular file
	// of the tree the script left.
	CodeEntrypointMissing = "install.entrypoint_missing"
	// CodeSnapshotTooLarge: the tree holds more than MaxSnapshotEntries
	// entries.
	CodeSnapshotTooLarge = "install.snapshot_too_large"
	// CodeScriptRootRefused: the agent runs as uid 0 and never runs a script
	// as root.
	CodeScriptRootRefused = "install.script_root_refused"
)

// DefaultScriptTimeout bounds a script when Options.ScriptTimeout is unset
// (the install_script_timeout default).
const DefaultScriptTimeout = 2 * time.Hour

// scriptPATH is the PATH every install script gets.
const scriptPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// ScriptRun is one install script run: `sh <Script>` with cwd Dir and
// exactly the environment Env, its stdout and stderr into Log, killed (with
// its whole process group) after Timeout or when the context ends.
//
// Started, when set, is called with the script's process group id right
// after the shell started and before anything reaps it (so the shell's
// /proc entry is still there, at worst as a zombie). An error from it stops
// the group as a cancel does (SIGTERM, SIGKILL after ScriptKillGrace), and
// RunScript returns that error. The install helper records the group there
// (its cancel command) and refuses a run whose cancel came first.
type ScriptRun struct {
	Dir, Script string
	Env         []string
	Timeout     time.Duration
	Log         *TailBuffer
	Started     func(pgid int) error
}

// ScriptKillGrace is how long a script's process group has between SIGTERM
// and SIGKILL, natively and through the install helper's cancel.
const ScriptKillGrace = 5 * time.Second

// ScriptExitError is the cause of a CodeScriptFailed whose shell ran and
// exited unsuccessfully: Code is its exit status, -1 when a signal ended it.
type ScriptExitError struct{ Code int }

func (e *ScriptExitError) Error() string { return "the script exited unsuccessfully" }

// ScriptEnv is the complete environment of an install script: a fixed PATH,
// the running user's HOME, LANG=C.UTF-8, TMPDIR (inherited or /tmp), the
// package facts, and the mirror entries (mirrorEntries of mirror, the
// agent's clientcfg.Env). OP_MIRROR_PIP_INDEX_URL and OP_MIRROR_CA_FILE are
// always set, empty when the mirror does not set them. Nothing else of the
// agent's environment reaches the script.
func ScriptEnv(dir, name, version, platform string, mirror []string) []string {
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil && u.HomeDir != "" {
			home = u.HomeDir
		} else {
			home = "/"
		}
	}
	tmp := os.Getenv("TMPDIR")
	if tmp == "" {
		tmp = "/tmp"
	}
	env := []string{
		"PATH=" + scriptPATH,
		"HOME=" + home,
		"LANG=C.UTF-8",
		"TMPDIR=" + tmp,
		"OP_INSTALL_DIR=" + dir,
		"OP_PACKAGE_NAME=" + name,
		"OP_PACKAGE_VERSION=" + version,
		"OP_PLATFORM=" + platform,
	}
	entries := mirrorEntries(mirror)
	env = append(env, entries...)
	for _, hook := range scriptMirrorHooks {
		if !slices.ContainsFunc(entries, func(kv string) bool { return strings.HasPrefix(kv, hook+"=") }) {
			env = append(env, hook+"=")
		}
	}
	return env
}

// scriptMirrorHooks are the mirror variables every install script gets, empty
// when no mirror sets them.
var scriptMirrorHooks = []string{"OP_MIRROR_PIP_INDEX_URL", "OP_MIRROR_CA_FILE"}

// mirrorEntries returns the entries of mirror (the agent's clientcfg.Env)
// whose name is one of clientcfg.EnvNames, in order, each name once (the
// first wins). Anything else is dropped silently: the list is the agent's
// own, so a foreign name is a bug, never a reason to fail an install.
func mirrorEntries(mirror []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, kv := range mirror {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || seen[k] || !slices.Contains(clientcfg.EnvNames, k) {
			continue
		}
		seen[k] = true
		out = append(out, kv)
	}
	return out
}

// NativePlatform is this host's package platform (pkgfmt.HostPlatform of
// the running binary), "" when the host is none of the known ones.
func NativePlatform() string { return pkgfmt.HostPlatform(runtime.GOOS, runtime.GOARCH) }

// scriptLogMax is the script log tail kept and reported, in bytes.
const scriptLogMax = 16 << 10

// TailBuffer keeps the last scriptLogMax bytes written to it. It is safe for
// concurrent use (the script's output is written while reports read it).
type TailBuffer struct {
	mu sync.Mutex
	b  []byte
}

// Write appends p, dropping the oldest bytes beyond scriptLogMax.
func (t *TailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= scriptLogMax {
		t.b = append(t.b[:0], p[len(p)-scriptLogMax:]...)
		return len(p), nil
	}
	t.b = append(t.b, p...)
	if over := len(t.b) - scriptLogMax; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

// String returns the tail as valid UTF-8 of at most scriptLogMax bytes: a
// rune cut by the window is dropped, every other invalid byte sequence is
// replaced with U+FFFD, and the result is shortened from the front (at a rune
// boundary) if replacements made it longer than the window.
func (t *TailBuffer) String() string {
	t.mu.Lock()
	b := append([]byte(nil), t.b...)
	t.mu.Unlock()
	// Up to three continuation bytes at the front belong to a rune whose
	// start fell out of the window.
	for i := 0; i < utf8.UTFMax-1 && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
		b = b[1:]
	}
	s := strings.ToValidUTF8(string(b), "�")
	for len(s) > scriptLogMax {
		_, n := utf8.DecodeRuneInString(s)
		s = s[n:]
	}
	return s
}

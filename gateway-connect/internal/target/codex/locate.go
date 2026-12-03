// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package codex finds the native Codex CLI shipped with the Codex desktop
// app (or installed standalone) and talks to it: `codex debug models` and
// the JSON-RPC `codex app-server --stdio`. Port of the reference's
// update_model_catalog.py; the tool never edits Codex's config.toml itself.
package codex

import (
	"context"
	"encoding/json"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"os/exec"
	"path"
	"sort"
	"strings"
	"time"
)

const storeTimeout = 10 * time.Second

// Locator finds the Codex CLI. All OS access is injectable so the Windows
// rules can be tested on any host; nil fields fall back to the real OS.
type Locator struct {
	Env target.Env
	// StoreLookup returns the install directories of this user's registered
	// Codex/ChatGPT Store packages (Windows only).
	StoreLookup func(ctx context.Context) ([]string, error)
	Stat        func(string) (os.FileInfo, error)
	// ReadDir lists the entry names of a directory.
	ReadDir func(string) ([]string, error)
	// LookPath resolves a program name via PATH.
	LookPath func(string) (string, error)
}

func (l Locator) stat(p string) (os.FileInfo, error) {
	if l.Stat != nil {
		return l.Stat(p)
	}
	return os.Stat(p)
}

func (l Locator) readDir(p string) ([]string, error) {
	if l.ReadDir != nil {
		return l.ReadDir(p)
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, nil
}

func (l Locator) lookPath(name string) (string, error) {
	if l.LookPath != nil {
		return l.LookPath(name)
	}
	return exec.LookPath(name)
}

func (l Locator) windows() bool { return l.Env.GOOS == "windows" }

// join builds a path for the target OS regardless of the host OS.
func (l Locator) join(parts ...string) string {
	if l.windows() {
		cleaned := make([]string, 0, len(parts))
		for i, p := range parts {
			p = strings.ReplaceAll(p, "/", `\`)
			if i > 0 {
				p = strings.Trim(p, `\`)
			} else {
				p = strings.TrimRight(p, `\`)
			}
			cleaned = append(cleaned, p)
		}
		return strings.Join(cleaned, `\`)
	}
	return path.Join(parts...)
}

func hasSuffixFold(s, suffix string) bool {
	return len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix)
}

// nativePath returns candidate when it is a native, executable CLI file.
func (l Locator) nativePath(candidate string) (string, bool) {
	if candidate == "" {
		return "", false
	}
	candidate = targetutil.ExpandUser(l.Env, candidate)
	if hasSuffixFold(candidate, ".cmd") || hasSuffixFold(candidate, ".bat") {
		return "", false
	}
	if l.windows() && !hasSuffixFold(candidate, ".exe") {
		return "", false
	}
	info, err := l.stat(candidate)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	if !l.windows() && info.Mode().Perm()&0o111 == 0 {
		return "", false
	}
	// Codex runs with its working directory in the staging home, so a
	// relative path must be made absolute on every OS.
	if l.windows() && windowsAbsolute(candidate) {
		return candidate, true
	}
	return targetutil.Absolute(l.Env, candidate), true
}

// windowsAbsolute reports a drive-letter (C:\, C:/) or UNC path. It is
// checked by hand so the Windows lookup can be exercised on any host.
func windowsAbsolute(p string) bool {
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return true
	}
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		('a' <= p[0] && p[0] <= 'z' || 'A' <= p[0] && p[0] <= 'Z')
}

// codexExe is the native Codex executable on Windows.
const codexExe = "codex.exe"

// Find returns the native Codex CLI. An explicit path (--codex) beats
// CODEX_CLI_PATH; an invalid explicit choice is an error and never falls
// back to another installation.
func (l Locator) Find(ctx context.Context, explicit string) (string, error) {
	if bin, configured, err := l.findConfigured(explicit); configured {
		return bin, err
	}
	if l.windows() {
		if found := l.firstWindowsNative(ctx); found != "" {
			return found, nil
		}
	}
	for _, c := range l.searchCandidates() {
		if bin, ok := l.nativePath(c); ok {
			return bin, nil
		}
	}
	return "", targetutil.Fail("Codex-Programmdatei nicht gefunden. Desktop-App installieren und einmal starten. " +
		"Bei einem eigenen Installationspfad --codex oder CODEX_CLI_PATH " +
		"auf die ausführbare Datei setzen (Windows: codex.exe, keine .cmd/.bat-Wrapper).")
}

// findConfigured checks the explicit path, else CODEX_CLI_PATH; configured
// is false when neither is set.
func (l Locator) findConfigured(explicit string) (bin string, configured bool, err error) {
	path, source := explicit, "--codex"
	if path == "" {
		path, source = targetutil.Getenv(l.Env, "CODEX_CLI_PATH"), "CODEX_CLI_PATH"
	}
	if path == "" {
		return "", false, nil
	}
	if bin, ok := l.nativePath(path); ok {
		return bin, true, nil
	}
	return "", true, targetutil.Fail(source + " muss auf eine ausführbare Codex-Datei zeigen " +
		"(Windows: native codex.exe; keine .cmd/.bat-Wrapper).")
}

// firstWindowsNative returns the first native Windows candidate, "" when
// none qualifies.
func (l Locator) firstWindowsNative(ctx context.Context) string {
	var found string
	l.windowsCandidates(ctx, func(c string) bool {
		bin, ok := l.nativePath(c)
		if ok {
			found = bin
		}
		return ok
	})
	return found
}

// searchCandidates are the app-bundled CLIs on macOS followed by the
// executables on PATH. On macOS the CLI bundled with the desktop apps comes
// first, as the Windows search prefers the app's bin folders: an outdated
// CLI on PATH must not hide the app's current one.
func (l Locator) searchCandidates() []string {
	names := []string{"codex"}
	if l.windows() {
		names = []string{codexExe, "codex"}
	}
	var candidates []string
	if l.Env.GOOS == "darwin" {
		for _, apps := range []string{"/Applications", l.join(l.Env.Home, "Applications")} {
			candidates = append(candidates,
				l.join(apps, "ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"),
				l.join(apps, "Codex.app/Contents/Resources/codex"))
		}
	}
	for _, n := range names {
		if p, err := l.lookPath(n); err == nil {
			candidates = append(candidates, p)
		}
	}
	return candidates
}

// windowsCandidates yields the native-core locations lazily in search order
// (the Store is only queried once every earlier candidate was rejected), never
// the desktop GUI executable or unfinished (dot-prefixed) extractions.
func (l Locator) windowsCandidates(ctx context.Context, yield func(string) bool) {
	local := targetutil.Getenv(l.Env, "LOCALAPPDATA")
	if yieldEach(l.cacheCandidates(local), yield) || yieldEach(l.installCandidates(local), yield) {
		return
	}
	yieldEach(l.storeCandidates(ctx), yield)
}

// yieldEach yields the candidates in order and reports whether one was
// accepted.
func yieldEach(candidates []string, yield func(string) bool) bool {
	for _, c := range candidates {
		if yield(c) {
			return true
		}
	}
	return false
}

// cacheCandidates are the versioned extractions in the Codex bin cache,
// newest first, then the cache's own codex.exe.
func (l Locator) cacheCandidates(local string) []string {
	if local == "" {
		return nil
	}
	cache := l.join(local, `OpenAI\Codex\bin`)
	type versioned struct {
		path string
		mod  time.Time
	}
	var versions []versioned
	names, _ := l.readDir(cache)
	for _, n := range names {
		if strings.HasPrefix(n, ".") {
			continue
		}
		p := l.join(cache, n, codexExe)
		if info, err := l.stat(p); err == nil { // an update may remove an old extraction
			versions = append(versions, versioned{p, info.ModTime()})
		}
	}
	sort.SliceStable(versions, func(i, j int) bool { return versions[i].mod.After(versions[j].mod) })
	out := make([]string, 0, len(versions)+1)
	for _, v := range versions {
		out = append(out, v.path)
	}
	return append(out, l.join(cache, codexExe))
}

// installCandidates are the executables of per-user and machine-wide
// installations.
func (l Locator) installCandidates(local string) []string {
	var roots []string
	if local != "" {
		for _, f := range []string{
			`Programs\Codex`, `Programs\OpenAI\Codex`, `Codex`,
			`Programs\ChatGPT`, `Programs\OpenAI\ChatGPT`,
		} {
			roots = append(roots, l.join(local, f))
		}
	}
	for _, key := range []string{"ProgramW6432", "ProgramFiles", "ProgramFiles(x86)"} {
		if v := targetutil.Getenv(l.Env, key); v != "" {
			for _, f := range []string{`Codex`, `OpenAI\Codex`, `ChatGPT`, `OpenAI\ChatGPT`} {
				roots = append(roots, l.join(v, f))
			}
		}
	}
	var out []string
	for _, root := range roots {
		for _, rel := range []string{
			`resources\codex.exe`, `resources\bin\codex.exe`,
			`app\resources\codex.exe`, `app\resources\bin\codex.exe`, `bin\codex.exe`,
		} {
			out = append(out, l.join(root, rel))
		}
	}
	return out
}

// storeCandidates are the executables of the registered Store packages.
func (l Locator) storeCandidates(ctx context.Context) []string {
	lookup := l.StoreLookup
	if lookup == nil {
		lookup = DefaultStoreLookup
	}
	sctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	locations, err := lookup(sctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, root := range locations {
		if !isWindowsAbs(root) {
			continue
		}
		for _, rel := range []string{
			`app\resources\codex.exe`, `app\resources\bin\codex.exe`,
			`resources\codex.exe`, `resources\bin\codex.exe`,
		} {
			out = append(out, l.join(root, rel))
		}
	}
	return out
}

// isWindowsAbs reports whether p is a drive-letter or UNC path.
func isWindowsAbs(p string) bool {
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
		return true
	}
	return strings.HasPrefix(p, `\\`)
}

const storeScript = "$ErrorActionPreference = 'Stop'; " +
	"[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false); " +
	"$locations = @(Get-AppxPackage | Where-Object { " +
	"$_.Name -like 'OpenAI.Codex*' -or $_.Name -like 'OpenAI.ChatGPT*' " +
	"} | Sort-Object Version -Descending | ForEach-Object { $_.InstallLocation }); " +
	"ConvertTo-Json -InputObject $locations -Compress"

// DefaultStoreLookup asks Windows PowerShell for this user's registered
// Codex/ChatGPT Store packages, including installs on other drives.
func DefaultStoreLookup(ctx context.Context) ([]string, error) {
	root := os.Getenv("SystemRoot")
	if root == "" {
		return nil, nil
	}
	ps := root + `\System32\WindowsPowerShell\v1.0\powershell.exe`
	if info, err := os.Stat(ps); err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", storeScript)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseStoreLocations(out), nil
}

// parseStoreLocations extracts absolute install directories from the
// PowerShell JSON array; anything else yields nothing.
func parseStoreLocations(out []byte) []string {
	text := strings.TrimPrefix(strings.TrimSpace(string(out)), "\ufeff")
	var items []any
	if json.Unmarshal([]byte(text), &items) != nil {
		return nil
	}
	var res []string
	for _, it := range items {
		if s, ok := it.(string); ok && isWindowsAbs(s) {
			res = append(res, s)
		}
	}
	return res
}

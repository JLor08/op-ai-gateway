// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"errors"
	"io/fs"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeFS is an in-memory filesystem keyed by exact path strings so Windows
// paths can be exercised on any host.
type fakeFS struct {
	files map[string]time.Time
	dirs  map[string][]string
	sep   string
}

type fakeInfo struct {
	name string
	mode fs.FileMode
	mod  time.Time
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return 1 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return f.mod }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

func newFakeFS(sep string) *fakeFS {
	return &fakeFS{files: map[string]time.Time{}, dirs: map[string][]string{}, sep: sep}
}

func (f *fakeFS) add(p string, mtime int64) {
	f.files[p] = time.Unix(mtime, 0)
	for {
		i := strings.LastIndex(p, f.sep)
		if i <= 0 {
			return
		}
		dir, name := p[:i], p[i+1:]
		if !slices.Contains(f.dirs[dir], name) {
			f.dirs[dir] = append(f.dirs[dir], name)
		}
		p = dir
	}
}

func (f *fakeFS) stat(p string) (os.FileInfo, error) {
	if m, ok := f.files[p]; ok {
		return fakeInfo{name: p, mode: 0o755, mod: m}, nil
	}
	if _, ok := f.dirs[p]; ok {
		return fakeInfo{name: p, mode: fs.ModeDir | 0o755}, nil
	}
	return nil, fs.ErrNotExist
}

func (f *fakeFS) readDir(p string) ([]string, error) {
	names, ok := f.dirs[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return names, nil
}

func envOf(goos string, vars map[string]string) target.Env {
	return target.Env{
		Home: map[string]string{"windows": `C:\Users\Jörg Ä`, "darwin": "/Users/jorg"}[goos],
		GOOS: goos,
		Getenv: func(k string) string {
			return vars[k]
		},
	}
}

func noPath(string) (string, error) { return "", errors.New("not found") }

func winLocator(ffs *fakeFS, vars map[string]string) Locator {
	return Locator{
		Env: envOf("windows", vars), Stat: ffs.stat, ReadDir: ffs.readDir, LookPath: noPath,
		StoreLookup: func(context.Context) ([]string, error) { return nil, nil },
	}
}

func TestWindowsPathDiscoveryUsesNativeExeBeforeCmdWrapper(t *testing.T) {
	ffs := newFakeFS(`\`)
	native := `D:\Codex Tools\codex.exe`
	ffs.add(native, 1)
	ffs.add(`D:\Codex Tools\codex.cmd`, 1)
	l := winLocator(ffs, nil)
	l.LookPath = func(n string) (string, error) {
		return map[string]string{"codex.exe": native, "codex": `D:\Codex Tools\codex.cmd`}[n], nil
	}
	got, err := l.Find(context.Background(), "")
	if err != nil || got != native {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestWindowsDesktopCacheIsFoundWithoutPathAndIgnoresStaging(t *testing.T) {
	local := `C:\Users\Jörg Ä\AppData\Local`
	ffs := newFakeFS(`\`)
	cache := local + `\OpenAI\Codex\bin`
	ffs.add(cache+`\oldhash\codex.exe`, 100)
	ffs.add(cache+`\newhash\codex.exe`, 200)
	ffs.add(cache+`\.staging-new\codex.exe`, 300)
	l := winLocator(ffs, map[string]string{"LOCALAPPDATA": local})
	got, err := l.Find(context.Background(), "")
	if err != nil || got != cache+`\newhash\codex.exe` {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestWindowsDesktopResourcesAndStandaloneBinAreFoundWithoutPath(t *testing.T) {
	local := `C:\Users\x y\AppData\Local`
	for _, layout := range []string{`\Programs\Codex\resources\codex.exe`, `\Programs\OpenAI\Codex\bin\codex.exe`} {
		ffs := newFakeFS(`\`)
		ffs.add(local+layout, 1)
		l := winLocator(ffs, map[string]string{"LOCALAPPDATA": local})
		got, err := l.Find(context.Background(), "")
		if err != nil || got != local+layout {
			t.Fatalf("%s: got %q, %v", layout, got, err)
		}
	}
}

func TestWindowsProgramFilesVariantsAreSearched(t *testing.T) {
	ffs := newFakeFS(`\`)
	want := `C:\Program Files (x86)\OpenAI\Codex\app\resources\bin\codex.exe`
	ffs.add(want, 1)
	l := winLocator(ffs, map[string]string{"ProgramFiles(x86)": `C:\Program Files (x86)`})
	got, err := l.Find(context.Background(), "")
	if err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestWindowsWithoutLocalAppDataDoesNotPanic(t *testing.T) {
	l := winLocator(newFakeFS(`\`), nil)
	if _, err := l.Find(context.Background(), ""); err == nil {
		t.Fatal("expected not-found error")
	}
}

func TestWindowsStorePackageLocationIsQueriedAndGUIExecutableIsNotSelected(t *testing.T) {
	ffs := newFakeFS(`\`)
	pkg := `E:\Other drive\OpenAI.Codex_1.0_x64__test`
	ffs.add(pkg+`\app\resources\codex.exe`, 1)
	ffs.add(pkg+`\app\Codex.exe`, 1)
	l := winLocator(ffs, nil)
	called := false
	l.StoreLookup = func(ctx context.Context) ([]string, error) {
		called = true
		if _, ok := ctx.Deadline(); !ok {
			t.Error("store lookup must run under a deadline")
		}
		return []string{pkg}, nil
	}
	got, err := l.Find(context.Background(), "")
	if err != nil || got != pkg+`\app\resources\codex.exe` || !called {
		t.Fatalf("got %q, %v, called=%v", got, err, called)
	}
}

func TestFailedStoreLookupFallsBackToPath(t *testing.T) {
	ffs := newFakeFS(`\`)
	native := `F:\bin\codex.exe`
	ffs.add(native, 1)
	l := winLocator(ffs, nil)
	l.StoreLookup = func(context.Context) ([]string, error) { return nil, errors.New("unavailable") }
	l.LookPath = func(n string) (string, error) {
		if n == "codex.exe" {
			return native, nil
		}
		return "", errors.New("no")
	}
	got, err := l.Find(context.Background(), "")
	if err != nil || got != native {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestWindowsInvalidStoreResultsDoNotPreventPathFallback(t *testing.T) {
	ffs := newFakeFS(`\`)
	native := `F:\bin\codex.exe`
	ffs.add(native, 1)
	l := winLocator(ffs, nil)
	l.StoreLookup = func(context.Context) ([]string, error) {
		return []string{"relative/path", "", `\\?\none`}, nil
	}
	l.LookPath = func(n string) (string, error) {
		if n == "codex.exe" {
			return native, nil
		}
		return "", errors.New("no")
	}
	if got, err := l.Find(context.Background(), ""); err != nil || got != native {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestParseStoreLocations(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"not JSON", nil},
		{"{}", nil},
		{`[null, 42, "relative/path"]`, nil},
		{"\ufeff" + `["C:\\Pkg\\One","rel"]`, []string{`C:\Pkg\One`}},
	} {
		if got := parseStoreLocations([]byte(tc.in)); strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%q: got %v want %v", tc.in, got, tc.want)
		}
	}
}

func TestWindowsCmdAndBatOverridesAreRejected(t *testing.T) {
	ffs := newFakeFS(`\`)
	for _, ext := range []string{".cmd", ".BAT"} {
		p := `C:\tools\codex` + ext
		ffs.add(p, 1)
		if _, err := winLocator(ffs, nil).Find(context.Background(), p); err == nil {
			t.Errorf("%s accepted", ext)
		}
	}
}

func TestMacOSPrefersAppBundlesOverPath(t *testing.T) {
	ffs := newFakeFS("/")
	onPath := "/opt/homebrew/bin/codex"
	ffs.add(onPath, 1)
	lookPath := func(name string) (string, error) {
		if name == "codex" {
			return onPath, nil
		}
		return "", errors.New("not found")
	}
	l := Locator{Env: envOf("darwin", nil), Stat: ffs.stat, LookPath: lookPath}
	if got, err := l.Find(context.Background(), ""); err != nil || got != onPath {
		t.Fatalf("PATH only: got %q, %v", got, err)
	}
	user := "/Users/jorg/Applications/Codex.app/Contents/Resources/codex"
	ffs.add(user, 1)
	if got, err := l.Find(context.Background(), ""); err != nil || got != user {
		t.Fatalf("user app bundle must beat PATH, got %q, %v", got, err)
	}
	system := "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"
	ffs.add(system, 1)
	if got, err := l.Find(context.Background(), ""); err != nil || got != system {
		t.Fatalf("system Applications must win, got %q, %v", got, err)
	}
	// Explicit choices still beat every bundle.
	l.Env = envOf("darwin", map[string]string{"CODEX_CLI_PATH": onPath})
	if got, err := l.Find(context.Background(), ""); err != nil || got != onPath {
		t.Fatalf("CODEX_CLI_PATH: got %q, %v", got, err)
	}
	if got, err := l.Find(context.Background(), user); err != nil || got != user {
		t.Fatalf("--codex: got %q, %v", got, err)
	}
}

func realExecutable(t *testing.T, rel string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExplicitNativeCLITakesPrecedenceOverEnvironment(t *testing.T) {
	bin := realExecutable(t, "Benutzer Ä/codex")
	l := Locator{Env: envOf("linux", map[string]string{"CODEX_CLI_PATH": "/missing/environment/codex"}), LookPath: noPath}
	got, err := l.Find(context.Background(), bin)
	if err != nil || got != bin {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestEnvironmentCLIIsUsedWhenNoExplicit(t *testing.T) {
	bin := realExecutable(t, "e/codex")
	l := Locator{Env: envOf("linux", map[string]string{"CODEX_CLI_PATH": bin}), LookPath: noPath}
	if got, err := l.Find(context.Background(), ""); err != nil || got != bin {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestInvalidEnvironmentCLIDoesNotSilentlySelectAnotherInstallation(t *testing.T) {
	other := realExecutable(t, "other/codex")
	l := Locator{
		Env:      envOf("linux", map[string]string{"CODEX_CLI_PATH": "/missing/configured/codex"}),
		LookPath: func(string) (string, error) { return other, nil },
	}
	_, err := l.Find(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "CODEX_CLI_PATH") {
		t.Fatalf("got %v", err)
	}
}

func TestNonExecutableExplicitIsRejected(t *testing.T) {
	p := realExecutable(t, "x/codex")
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	l := Locator{Env: envOf("linux", nil), LookPath: noPath}
	if _, err := l.Find(context.Background(), p); err == nil || !strings.Contains(err.Error(), "--codex") {
		t.Fatalf("got %v", err)
	}
}

func TestStoreIsNotQueriedWhenEarlierCandidateHits(t *testing.T) {
	local := `C:\Users\x\AppData\Local`
	ffs := newFakeFS(`\`)
	want := local + `\OpenAI\Codex\bin\h\codex.exe`
	ffs.add(want, 1)
	l := winLocator(ffs, map[string]string{"LOCALAPPDATA": local})
	l.StoreLookup = func(context.Context) ([]string, error) {
		t.Error("store queried despite cache hit")
		return nil, nil
	}
	if got, err := l.Find(context.Background(), ""); err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestStoreIsQueriedOnlyAfterEarlierCandidatesMiss(t *testing.T) {
	ffs := newFakeFS(`\`)
	pkg := `E:\Pkg`
	ffs.add(pkg+`\app\resources\codex.exe`, 1)
	l := winLocator(ffs, map[string]string{"LOCALAPPDATA": `C:\L`})
	calls := 0
	l.StoreLookup = func(context.Context) ([]string, error) { calls++; return []string{pkg}, nil }
	if got, err := l.Find(context.Background(), ""); err != nil || got != pkg+`\app\resources\codex.exe` || calls != 1 {
		t.Fatalf("got %q, %v, calls=%d", got, err, calls)
	}
}

func TestRelativeExplicitCLIBecomesAbsoluteOnEveryOS(t *testing.T) {
	// Codex runs with its working directory in the staging home, where a
	// relative binary path would name another file.
	dir := t.TempDir()
	t.Chdir(dir)
	bin := filepath.Join(dir, "rel", "codex")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	l := Locator{Env: envOf("linux", nil), LookPath: noPath}
	if got, err := l.Find(context.Background(), filepath.Join("rel", "codex")); err != nil || !filepath.IsAbs(got) {
		t.Fatalf("linux: got %q, %v", got, err)
	}

	ffs := newFakeFS(`\`)
	ffs.add(`tools\codex.exe`, 1)
	ffs.add(`C:\tools\codex.exe`, 1)
	for _, source := range []string{"--codex", "CODEX_CLI_PATH"} {
		explicit, vars := `tools\codex.exe`, map[string]string(nil)
		if source == "CODEX_CLI_PATH" {
			explicit, vars = "", map[string]string{"CODEX_CLI_PATH": `tools\codex.exe`}
		}
		got, err := winLocator(ffs, vars).Find(context.Background(), explicit)
		if err != nil || got == `tools\codex.exe` || !filepath.IsAbs(got) {
			t.Fatalf("windows %s: got %q, %v", source, got, err)
		}
	}
	// An absolute Windows path is kept as is.
	if got, err := winLocator(ffs, nil).Find(context.Background(), `C:\tools\codex.exe`); err != nil || got != `C:\tools\codex.exe` {
		t.Fatalf("windows absolute: got %q, %v", got, err)
	}
}

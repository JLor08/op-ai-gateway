// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package cliversion

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as the fake CLI: with FAKECLI_OUTPUT set the test binary
// prints it for `--version` (FAKECLI_SLEEP delays first) and exits with
// FAKECLI_EXIT (default 0).
func TestMain(m *testing.M) {
	if out, ok := os.LookupEnv("FAKECLI_OUTPUT"); ok {
		if d, err := time.ParseDuration(os.Getenv("FAKECLI_SLEEP")); err == nil {
			time.Sleep(d)
		}
		if len(os.Args) == 2 && os.Args[1] == "--version" {
			fmt.Print(out)
			code, _ := strconv.Atoi(os.Getenv("FAKECLI_EXIT"))
			os.Exit(code)
		}
		os.Exit(7)
	}
	os.Exit(m.Run())
}

func TestParseTakesTheFirstVersion(t *testing.T) {
	for in, want := range map[string]string{
		"2.1.242 (Claude Code)\n":                "2.1.242",
		"codex-cli 0.137.0\n":                    "0.137.0",
		"codex-cli 0.171.0-alpha.13.2":           "0.171.0",
		"v10.20.30 build 1.2.3":                  "10.20.30",
		"\ufeff  2.0.0\r\n":                      "2.0.0",
		"Claude Code version 2.1.311, node 22.1": "2.1.311",
	} {
		v, ok := Parse(in)
		if !ok || v.String() != want {
			t.Errorf("Parse(%q) = %v, %v; want %s", in, v, ok, want)
		}
	}
	for _, in := range []string{"", "codex-cli", "1.2", "version x.y.z", "99999999999999999999.1.1"} {
		if v, ok := Parse(in); ok {
			t.Errorf("Parse(%q) = %v, want no version", in, v)
		}
	}
}

func TestVersionLess(t *testing.T) {
	min := Version{2, 1, 242}
	for _, s := range []string{"2.1.241", "2.0.999", "1.99.999", "2.1.0"} {
		if v, _ := Parse(s); !v.Less(min) {
			t.Errorf("%s not older than %s", s, min)
		}
	}
	for _, s := range []string{"2.1.242", "2.1.243", "2.2.0", "3.0.0", "2.10.1"} {
		if v, _ := Parse(s); v.Less(min) {
			t.Errorf("%s older than %s", s, min)
		}
	}
}

// fakeCLI copies the test binary to dir/name(.exe) so it runs as the fake.
func fakeCLI(t *testing.T, dir, name string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadRunsVersionAndParses(t *testing.T) {
	bin := fakeCLI(t, t.TempDir(), "tool")
	t.Setenv("FAKECLI_OUTPUT", "2.1.200 (Claude Code)\n")
	v, ok := Read(context.Background(), bin, nil, "")
	if !ok || v.String() != "2.1.200" {
		t.Fatalf("Read = %v, %v", v, ok)
	}
	// The child gets exactly env and runs in dir.
	dir := t.TempDir()
	if v, ok := Read(context.Background(), bin, []string{"FAKECLI_OUTPUT=3.4.5"}, dir); !ok || v.String() != "3.4.5" {
		t.Fatalf("Read with env = %v, %v", v, ok)
	}
	if v, ok := Read(context.Background(), bin, []string{"OTHER=1"}, dir); ok {
		t.Fatalf("env not replaced: %v", v)
	}
	t.Setenv("FAKECLI_OUTPUT", "no version here")
	if v, ok := Read(context.Background(), bin, nil, ""); ok {
		t.Fatalf("unparsable output gave %v", v)
	}
	if v, ok := Read(context.Background(), filepath.Join(t.TempDir(), "missing"), nil, ""); ok {
		t.Fatalf("missing binary gave %v", v)
	}
}

func TestReadGivesUpAfterTheTimeout(t *testing.T) {
	bin := fakeCLI(t, t.TempDir(), "tool")
	old := timeout
	timeout = 200 * time.Millisecond
	t.Cleanup(func() { timeout = old })
	t.Setenv("FAKECLI_OUTPUT", "1.2.3")
	t.Setenv("FAKECLI_SLEEP", "10s")
	start := time.Now()
	if v, ok := Read(context.Background(), bin, nil, ""); ok {
		t.Fatalf("hung CLI gave %v", v)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Read took %v", d)
	}
}

func TestReadIgnoresAFailingCLI(t *testing.T) {
	bin := fakeCLI(t, t.TempDir(), "tool")
	t.Setenv("FAKECLI_OUTPUT", "1.2.3")
	t.Setenv("FAKECLI_EXIT", "3")
	if v, ok := Read(context.Background(), bin, nil, ""); ok {
		t.Fatalf("failing CLI gave %v", v)
	}
}

func TestFindSearchesTheEnvPath(t *testing.T) {
	empty, withCLI, notExec := t.TempDir(), t.TempDir(), t.TempDir()
	want := fakeCLI(t, withCLI, "claude")
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(notExec, "claude"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := strings.Join([]string{"", "relative-dir", empty, notExec, withCLI}, string(os.PathListSeparator))
	env := target.Env{GOOS: runtime.GOOS, Getenv: func(k string) string {
		if k == "PATH" {
			return path
		}
		return ""
	}}
	got, ok := Find(env, "claude")
	if !ok || got != want {
		t.Fatalf("Find = %q, %v; want %q", got, ok, want)
	}
	env.Getenv = func(string) string { return "" }
	if got, ok := Find(env, "claude"); ok {
		t.Fatalf("empty PATH found %q", got)
	}
	if got, ok := Find(target.Env{GOOS: runtime.GOOS}, "claude"); ok {
		t.Fatalf("no Getenv found %q", got)
	}
}

func TestFindOnWindowsTakesOnlyTheNativeExe(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"claude", "claude.cmd", "claude.ps1"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := target.Env{GOOS: "windows", Getenv: func(k string) string {
		if k == "PATH" {
			return dir
		}
		return ""
	}}
	if got, ok := Find(env, "claude"); ok {
		t.Fatalf("wrapper found: %q", got)
	}
	exe := filepath.Join(dir, "claude.exe")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := Find(env, "claude"); !ok || got != exe {
		t.Fatalf("Find = %q, %v; want %q", got, ok, exe)
	}
}

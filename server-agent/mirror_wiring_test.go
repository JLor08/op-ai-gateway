// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"net"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/storage"
	"op-ai-server-agent/internal/trust"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMainDispatchesMirrorSetup: mirror-setup returns before config.Load, so
// it runs without a gateway, token or config file. A usage error (--apt
// without its value) is refused before any host check, which keeps the test
// off the real /etc.
func TestMainDispatchesMirrorSetup(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code, ok := runSubcommand([]string{"mirror-setup", "--apt"}, strings.NewReader(""), &stdout, &stderr)
	if !ok || code != 2 {
		t.Fatalf("runSubcommand = %d, %v; want the mirror-setup exit code 2", code, ok)
	}
	// --apt is this version's own flag: refused for its missing value, not
	// as a flag of a later phase.
	if got := stderr.String(); !strings.HasPrefix(got, "mirror-setup: ") || !strings.Contains(got, "apt") || strings.Contains(got, "not supported") {
		t.Fatalf("stderr = %q", got)
	}
	if _, ok := runSubcommand([]string{"-interval", "10s"}, nil, io.Discard, io.Discard); ok {
		t.Fatal("an agent flag was taken for a subcommand")
	}
	if _, ok := runSubcommand(nil, nil, io.Discard, io.Discard); ok {
		t.Fatal("no arguments were taken for a subcommand")
	}
}

// wslRun plays wsl.exe for the adapter tests: the distro runs and every
// helper call gets answer.
func wslRun(answer string, answerErr error) install.WSLRunner {
	return func(_ context.Context, _ string, args, _ []string, _ io.Reader, _ int64) ([]byte, error) {
		if slices.Contains(args, "--running") {
			return []byte("Ubuntu-24.04\r\n"), nil
		}
		return []byte(answer), answerErr
	}
}

func testWSLTarget(run install.WSLRunner) *install.WSLTarget {
	return &install.WSLTarget{
		Distro: "Ubuntu-24.04", Root: "/home/ai/op", Helper: "/home/ai/bin/agent",
		Exe: `C:\wsl.exe`, User: "ai", Run: run,
	}
}

// TestWSLMirrorHelperPartialFailure: a copy.io_failed mirror-config answer
// reaches the mirror client as the files that succeeded and the setup, next
// to the error (forward.HelperCaller's contract).
func TestWSLMirrorHelperPartialFailure(t *testing.T) {
	answer := `{"code":"copy.io_failed","failed":["uv.toml"],"files":[{"name":"pip.conf","state":"written"}],` +
		`"message":"an I/O error","ok":false,"setup":{"version":1,"port":7480,"system_tools":true}}`
	h := wslMirrorHelpers(map[string]*install.WSLTarget{"Ubuntu-24.04": testWSLTarget(wslRun(answer, errors.New("exit status 1")))})[0]
	if h.Distro() != "Ubuntu-24.04" || h.HelperPath() != "/home/ai/bin/agent" {
		t.Fatalf("Distro, HelperPath = %q, %q", h.Distro(), h.HelperPath())
	}
	if !h.Running(context.Background()) {
		t.Fatal("Running = false for a listed distro")
	}
	files, setup, err := h.MirrorConfig(context.Background(), map[string]string{"pip_conf": clientcfg.Marker + "\n"})
	var ie *install.Error
	if !errors.As(err, &ie) || ie.Code != install.CodeIOFailed {
		t.Fatalf("err = %v, want copy.io_failed", err)
	}
	if want := []clientcfg.FileStatus{{Name: "pip.conf", State: clientcfg.StateWritten}}; !slices.Equal(files, want) {
		t.Fatalf("files = %+v, want %+v", files, want)
	}
	if string(setup) != `{"version":1,"port":7480,"system_tools":true}` {
		t.Fatalf("setup = %s", setup)
	}

	// No answer at all: only the error.
	h = wslMirrorHelper{t: testWSLTarget(wslRun("", errors.New("wsl.exe failed")))}
	files, setup, err = h.MirrorConfig(context.Background(), map[string]bool{"remove": true})
	if err == nil || files != nil || setup != nil {
		t.Fatalf("no answer: files %v, setup %s, err %v; want only an error", files, setup, err)
	}
}

func TestWSLMirrorHelperFeatures(t *testing.T) {
	h := wslMirrorHelper{t: testWSLTarget(wslRun(`{"features":["mirror_env","mirror_config"],"ok":true,"platform":"linux-x86_64","protocol":1}`, nil))}
	got, err := h.Features(context.Background())
	if err != nil || !slices.Equal(got, []string{"mirror_env", "mirror_config"}) {
		t.Fatalf("Features = %q, %v", got, err)
	}
}

func TestWSLMirrorHelpersOrderAndEmpty(t *testing.T) {
	if got := wslMirrorHelpers(nil); got != nil {
		t.Fatalf("no targets: %v, want nil", got)
	}
	targets := map[string]*install.WSLTarget{
		"Ubuntu": {Distro: "Ubuntu"}, "Debian": {Distro: "Debian"}, "Alpine": {Distro: "Alpine"},
	}
	var names []string
	for _, h := range wslMirrorHelpers(targets) {
		names = append(names, h.Distro())
	}
	if !slices.Equal(names, []string{"Alpine", "Debian", "Ubuntu"}) {
		t.Fatalf("order = %q", names)
	}
}

func TestMirrorEnvHookWithoutClientIsNil(t *testing.T) {
	if mirrorEnvHook(nil) != nil {
		t.Fatal("mirrorEnvHook(nil) is a non-nil func; the consumers would call a nil client")
	}
}

func TestMirrorCapsPartsFollowTheRoles(t *testing.T) {
	var m mirrorCaps
	if m.MirrorCaps() != nil || m.MirrorClientCaps() != nil {
		t.Fatal("a hook without roles reports capabilities")
	}
}

// TestMirrorCapsListeningIsTheStorageListeners: the serving capabilities
// carry the types from newMirrorService and the storage listener's state,
// which the service itself cannot see.
func TestMirrorCapsListeningIsTheStorageListeners(t *testing.T) {
	roots, err := trust.New(trust.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := newMirrorService(config.Config{MirrorDir: t.TempDir()}, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	srv, err := storage.New(storage.Options{BinariesDir: t.TempDir(), ListenHost: "127.0.0.1", ListenPort: port, MaxConcurrent: 1, Mirror: svc.Handler()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	m := mirrorCaps{serve: svc, storage: srv}
	c := m.MirrorCaps()
	if c == nil || c.Listening || len(c.Types) != 5 || c.Types[0].Type != "apt" || c.Types[1].Type != "files" || c.Types[2].Type != "huggingface" || c.Types[3].Type != "oci" || c.Types[4].Type != "pypi" {
		t.Fatalf("before Start: %+v, want the apt, files, huggingface, oci and pypi types and not listening", c)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Skipf("storage listener did not bind: %v", err)
	}
	if c := m.MirrorCaps(); !c.Listening {
		t.Fatalf("after Start: %+v, want listening", c)
	}
}

// TestNewMirrorClientNativeConfigByOS: Linux writes the native user config
// and reads the setup state; Windows does neither (pip and uv read %APPDATA%
// there, and mirror-setup is Linux-only), so it has no native rows.
func TestNewMirrorClientNativeConfigByOS(t *testing.T) {
	roots, err := trust.New(trust.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	cfg := config.Config{MirrorClient: true, MirrorClientPort: 7480}

	win := newMirrorClient(cfg, "windows", roots, nil).Caps()
	if len(win.Config) != 0 || len(win.Setup) != 0 {
		t.Fatalf("windows: config %+v, setup %+v; want no native rows", win.Config, win.Setup)
	}
	lin := newMirrorClient(cfg, "linux", roots, nil).Caps()
	if len(lin.Config) != 1 || len(lin.Setup) != 1 || lin.Setup[0].Target != "native" {
		t.Fatalf("linux: config %+v, setup %+v; want the native rows", lin.Config, lin.Setup)
	}
	if lin.Port != 7480 {
		t.Fatalf("port = %d", lin.Port)
	}
}

// TestMirrorWiringInMain pins main.go's mirror wires, read from its AST like
// the other wiring tests: both MirrorEnv hooks get mirrorEnvHook(mirrorClient),
// the storage server gets the mirror handler, the mirror service's Close is
// deferred before (so runs after) the storage server's, and the client starts.
func TestMirrorWiringInMain(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	src := func(n ast.Node) string {
		var b strings.Builder
		_ = printer.Fprint(&b, fset, n)
		return b.String()
	}
	var envHooks, mirrorOpt []string
	var deferSvc, deferStorage token.Pos
	started, cleaned := false, false
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok {
				switch id.Name {
				case "MirrorEnv":
					envHooks = append(envHooks, src(n.Value))
				case "Mirror":
					mirrorOpt = append(mirrorOpt, src(n.Value))
				}
			}
		case *ast.DeferStmt:
			switch src(n.Call) {
			case "mirrorSvc.Close()":
				deferSvc = n.Pos()
			case "storageSrv.Close()":
				deferStorage = n.Pos()
			}
		case *ast.CallExpr:
			switch src(n) {
			case "mirrorClient.Start(ctx)":
				started = true
			case "startMirrorClientCleanup(ctx, goruntime.GOOS, wslTargets)":
				cleaned = true
			}
		}
		return true
	})
	if !slices.Equal(envHooks, []string{"mirrorEnvHook(mirrorClient)", "mirrorEnvHook(mirrorClient)"}) {
		t.Fatalf("MirrorEnv wires = %q, want mirrorEnvHook(mirrorClient) for the runtime and the installer", envHooks)
	}
	if !slices.Equal(mirrorOpt, []string{"mirrorHandler"}) {
		t.Fatalf("storage Mirror option = %q, want mirrorHandler", mirrorOpt)
	}
	if !deferSvc.IsValid() || !deferStorage.IsValid() || deferSvc > deferStorage {
		t.Fatalf("defer mirrorSvc.Close() at %v, storageSrv.Close() at %v: the mirror's must be deferred first", deferSvc, deferStorage)
	}
	if !started {
		t.Fatal("main.go never starts the mirror client")
	}
	if !cleaned {
		t.Fatal("main.go never cleans up after a disabled mirror client")
	}
}

// TestMirrorClientCleanupRemovesNativeFiles: with mirror_client off, a Linux
// agent removes the native files an earlier client wrote; Windows has none
// to remove (the client never writes them there).
func TestMirrorClientCleanupRemovesNativeFiles(t *testing.T) {
	setup := func() string {
		home := t.TempDir()
		t.Setenv("HOME", home)
		pip := filepath.Join(home, ".config", "pip", "pip.conf")
		if _, err := clientcfg.WriteManaged(pip, []byte(clientcfg.Marker+"\n[global]\n")); err != nil {
			t.Fatal(err)
		}
		return pip
	}
	gone := func(path string) bool {
		_, err := os.Stat(path)
		return errors.Is(err, os.ErrNotExist)
	}

	pip := setup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startMirrorClientCleanup(ctx, "linux", nil)
	deadline := time.Now().Add(5 * time.Second)
	for !gone(pip) {
		if time.Now().After(deadline) {
			t.Fatal("linux: the agent's pip.conf was not removed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	pip = setup()
	startMirrorClientCleanup(ctx, "windows", nil)
	time.Sleep(200 * time.Millisecond)
	if gone(pip) {
		t.Fatal("windows: a native file was removed")
	}
}

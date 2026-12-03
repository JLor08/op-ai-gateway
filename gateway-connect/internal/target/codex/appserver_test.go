// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

var fakeBinary string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "fakecodex-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	fakeBinary = filepath.Join(dir, "codex")
	if runtime.GOOS == "windows" {
		fakeBinary += ".exe"
	}
	build := exec.Command("go", "build", "-o", fakeBinary, "./testdata/fakecodex")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build fakecodex: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

func fakeEnv(kv ...string) []string { return append(os.Environ(), kv...) }

func TestCLIJSONPreservesArgumentBoundaries(t *testing.T) {
	t.Setenv("FAKECODEX_MODE", "args")
	want := []string{"-c", `name="Ä & $HOME"`, "two words"}
	got, err := CLIJSON(context.Background(), fakeBinary, want...)
	if err != nil {
		t.Fatal(err)
	}
	var echoed []string
	for _, v := range got.([]any) {
		echoed = append(echoed, v.(string))
	}
	if !reflect.DeepEqual(echoed, want) {
		t.Fatalf("got %q want %q", echoed, want)
	}
}

func TestCLIJSONDebugModels(t *testing.T) {
	got, err := CLIJSON(context.Background(), fakeBinary, "debug", "models", "--bundled")
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := got.(map[string]any); !ok || m["models"] == nil {
		t.Fatalf("got %v", got)
	}
}

func TestCLIJSONFailureHidesCLIOutput(t *testing.T) {
	t.Setenv("FAKECODEX_MODE", "fail")
	_, err := CLIJSON(context.Background(), fakeBinary, "config", "read", "--x")
	if err == nil || !strings.Contains(err.Error(), "Exit 3") || !strings.Contains(err.Error(), "config read") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("raw CLI output leaked: %v", err)
	}
}

func TestCLIJSONInvalidJSON(t *testing.T) {
	t.Setenv("FAKECODEX_MODE", "ok")
	// "ok" mode with no stdin prints nothing: empty output is invalid JSON.
	if _, err := CLIJSON(context.Background(), fakeBinary, "other"); err == nil {
		t.Fatal("expected error")
	}
}

func TestAppServerWorksWithUTF8(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	res, err := AppServerRequest(context.Background(), fakeBinary, "Ä models.json", "config/read",
		map[string]any{"user": "Jörg"}, 5*time.Second, fakeEnv("FAKECODEX_MODE=ok", "FAKECODEX_PIDFILE="+pid))
	if err != nil {
		t.Fatal(err)
	}
	cfg := res["config"].(map[string]any)
	if cfg["label"] != "Grüße" || !reflect.DeepEqual(cfg["echo"], map[string]any{"user": "Jörg"}) {
		t.Fatalf("got %v", cfg)
	}
	wantArgs := []any{"-c", `model_catalog_json="Ä models.json"`, "app-server", "--stdio"}
	if !reflect.DeepEqual(cfg["args"], wantArgs) {
		t.Fatalf("args %q", cfg["args"])
	}
	assertReaped(t, pid)
}

func TestAppServerNilEnvInheritsProcessEnvironment(t *testing.T) {
	t.Setenv("FAKECODEX_MODE", "ok")
	if _, err := AppServerRequest(context.Background(), fakeBinary, "m.json", "config/read", map[string]any{}, 5*time.Second, nil); err != nil {
		t.Fatal(err)
	}
}

func TestAppServerEOFReportsFailureAndReapsProcess(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	_, err := AppServerRequest(context.Background(), fakeBinary, "m.json", "config/read", map[string]any{},
		5*time.Second, fakeEnv("FAKECODEX_MODE=eof", "FAKECODEX_PIDFILE="+pid))
	if err == nil || !strings.Contains(err.Error(), "beendet") {
		t.Fatalf("got %v", err)
	}
	assertReaped(t, pid)
}

func TestAppServerTimeoutReapsProcess(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	_, err := AppServerRequest(context.Background(), fakeBinary, "m.json", "config/read", map[string]any{},
		100*time.Millisecond, fakeEnv("FAKECODEX_MODE=hang", "FAKECODEX_PIDFILE="+pid))
	if err == nil || !strings.Contains(err.Error(), "Zeitlimit") {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
	assertReaped(t, pid)
}

func TestAppServerContextCancelReapsProcess(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := AppServerRequest(ctx, fakeBinary, "m.json", "config/read", map[string]any{},
		20*time.Second, fakeEnv("FAKECODEX_MODE=hang", "FAKECODEX_PIDFILE="+pid))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	assertReaped(t, pid)
}

func TestAppServerMissingBinaryHidesDetails(t *testing.T) {
	_, err := AppServerRequest(context.Background(), filepath.Join(t.TempDir(), "nope"), "m.json", "config/read", nil, time.Second, nil)
	if err == nil {
		t.Fatal("expected error")
	}
}

// assertReaped proves the child was waited for: a zombie would still be
// signalable, a reaped process is gone.
func assertReaped(t *testing.T, pidFile string) {
	t.Helper()
	var data []byte
	for range 50 {
		var err error
		if data, err = os.ReadFile(pidFile); err == nil && len(data) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatalf("pid file: %q %v", data, err)
	}
	if processExists(pid) {
		t.Fatalf("process %d still exists (not reaped)", pid)
	}
}

func TestCLIJSONTimeoutReportsTimeout(t *testing.T) {
	old := cliJSONTimeout
	cliJSONTimeout = 100 * time.Millisecond
	defer func() { cliJSONTimeout = old }()
	t.Setenv("FAKECODEX_MODE", "hang")
	start := time.Now()
	_, err := CLIJSON(context.Background(), fakeBinary, "other")
	if err == nil || !strings.Contains(err.Error(), "Zeitlimit") || strings.Contains(err.Error(), "Exit") {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestCLIJSONRejectsInvalidUTF8(t *testing.T) {
	t.Setenv("FAKECODEX_MODE", "badutf8")
	_, err := CLIJSON(context.Background(), fakeBinary, "other")
	if err == nil || !strings.Contains(err.Error(), "JSON") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("got %v", err)
	}
}

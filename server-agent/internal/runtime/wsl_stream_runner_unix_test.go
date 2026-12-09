// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The streaming runner is exercised with /bin/sh standing in for wsl.exe: the
// runner execs whatever exe it is given, so a shell script plays the helper's
// side of stdin and stdout.

func shArgs(script string) []string { return []string{"-c", script} }

// TestStreamRunnerStreamsStdin: the stdin bytes reach the process unchanged
// and its stdout comes back whole.
func TestStreamRunnerStreamsStdin(t *testing.T) {
	payload := append([]byte{0, 0, 0, 2}, []byte("{}\x00\xffpayload")...)
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("cat"), nil, bytes.NewReader(payload), 0)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !bytes.Equal(out, payload) {
		t.Fatalf("stdout = %q, want %q", out, payload)
	}
}

// TestStreamRunnerStdoutCap: stdout over the call's bound is an error and no
// partial answer is returned; the default bound is 1 MiB, a larger one is
// honoured.
func TestStreamRunnerStdoutCap(t *testing.T) {
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("head -c 4096 /dev/zero"), nil, nil, 1000)
	if !errors.Is(err, ErrWSLStdoutTooLarge) || out != nil {
		t.Fatalf("over the bound: out %d bytes, err %v; want nil and ErrWSLStdoutTooLarge", len(out), err)
	}
	out, err = ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("head -c 1048577 /dev/zero"), nil, nil, 0)
	if !errors.Is(err, ErrWSLStdoutTooLarge) || out != nil {
		t.Fatalf("over the default 1 MiB: out %d bytes, err %v", len(out), err)
	}
	out, err = ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("head -c 1048577 /dev/zero"), nil, nil, 2<<20)
	if err != nil || len(out) != 1048577 {
		t.Fatalf("within a raised bound: out %d bytes, err %v", len(out), err)
	}
}

// TestStreamRunnerKeepsStdinOpenWithoutPayload: without a payload the
// process's stdin stays open until it exits or the call is cancelled -- an
// EOF there is how the install helper's run-script learns of a cancel.
func TestStreamRunnerKeepsStdinOpenWithoutPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ExecWSLStreamRunner(ctx, "/bin/sh", shArgs("cat >/dev/null; echo eof"), nil, nil, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline (cat must not see EOF before the cancel)", err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatalf("returned after %v, before the cancel", time.Since(start))
	}
}

// TestStreamRunnerCancelClosesStdinFirst: a cancel closes stdin before
// anything is killed, so a helper that answers EOF (by killing its script
// group) gets to run its cleanup; the call still reports the cancel.
func TestStreamRunnerCancelClosesStdinFirst(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "eof")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	out, err := ExecWSLStreamRunner(ctx, "/bin/sh", shArgs("cat >/dev/null; echo cleaned >"+marker+"; echo '{\"ok\":false}'"), nil, nil, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if b, rerr := os.ReadFile(marker); rerr != nil || strings.TrimSpace(string(b)) != "cleaned" {
		t.Fatalf("the process did not see EOF and clean up before the kill: %q, %v", b, rerr)
	}
	if !bytes.Contains(out, []byte(`"ok":false`)) {
		t.Fatalf("stdout after a cancel = %q, want the process's own answer", out)
	}
}

// TestStreamRunnerKillsAfterGrace: a process that ignores the closed stdin is
// killed once the grace period has run out.
func TestStreamRunnerKillsAfterGrace(t *testing.T) {
	old := wslStreamCancelGrace
	wslStreamCancelGrace = 200 * time.Millisecond
	t.Cleanup(func() { wslStreamCancelGrace = old })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ExecWSLStreamRunner(ctx, "/bin/sh", shArgs("exec sleep 30"), nil, nil, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("returned after %v: the process was not killed after the grace", d)
	}
}

// TestStreamRunnerExitError: a non-zero exit returns stdout (the helper's
// failure answer travels there) and an error that carries the exit status.
func TestStreamRunnerExitError(t *testing.T) {
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs(`echo '{"ok":false,"code":"x"}'; echo oops >&2; exit 3`), nil, nil, 0)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("err = %v, want exit status 3", err)
	}
	if !strings.Contains(err.Error(), "oops") {
		t.Fatalf("err = %v, want the stderr text", err)
	}
	if !bytes.Contains(out, []byte(`"code":"x"`)) {
		t.Fatalf("stdout = %q", out)
	}
}

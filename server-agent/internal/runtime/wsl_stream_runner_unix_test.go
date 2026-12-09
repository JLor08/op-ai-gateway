// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// failingReader yields n bytes, then fails.
type failingReader struct {
	n   int
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, f.err
	}
	k := min(len(p), f.n)
	for i := range p[:k] {
		p[i] = 'x'
	}
	f.n -= k
	return k, nil
}

// TestStreamRunnerStdinReadError: a payload reader that fails mid-stream is
// the call's error (ErrWSLStdinRead wrapping it), even though the process saw
// a clean EOF and answered.
func TestStreamRunnerStdinReadError(t *testing.T) {
	boom := errors.New("disk read failed")
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs(`wc -c >/dev/null; echo '{"ok":true}'`), nil, &failingReader{n: 200 << 10, err: boom}, 0)
	if !errors.Is(err, ErrWSLStdinRead) || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want ErrWSLStdinRead wrapping the reader's error", err)
	}
	if !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("stdout = %q", out)
	}
}

// TestStreamRunnerProcessStopsReading: a process that exits without reading
// its stdin is no stdin error: the write error is not the reader's.
func TestStreamRunnerProcessStopsReading(t *testing.T) {
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs(`echo '{"ok":false,"code":"helper.protocol"}'; exit 1`), nil, &failingReader{n: 64 << 20, err: io.EOF}, 0)
	if errors.Is(err, ErrWSLStdinRead) || !bytes.Contains(out, []byte("helper.protocol")) {
		t.Fatalf("out %q, err %v; want the process's answer and its exit error", out, err)
	}
}

// blockingReader blocks in Read until release is closed, then reports EOF.
type blockingReader struct {
	release chan struct{}
	reads   atomic.Int32
}

func (b *blockingReader) Read([]byte) (int, error) {
	b.reads.Add(1)
	<-b.release
	return 0, io.EOF
}

// TestStreamRunnerJoinsStdinCopy: the call returns only once its stdin copy
// finished; a reader still blocked past the join bound is ErrWSLStdinStuck.
func TestStreamRunnerJoinsStdinCopy(t *testing.T) {
	old := wslStreamStdinJoin
	wslStreamStdinJoin = 200 * time.Millisecond
	t.Cleanup(func() { wslStreamStdinJoin = old })
	r := &blockingReader{release: make(chan struct{})}
	defer close(r.release)
	_, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("true"), nil, r, 0)
	if !errors.Is(err, ErrWSLStdinStuck) {
		t.Fatalf("err = %v, want ErrWSLStdinStuck", err)
	}

	released := &blockingReader{release: make(chan struct{})}
	time.AfterFunc(100*time.Millisecond, func() { close(released.release) })
	if _, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("true"), nil, released, 0); err != nil {
		t.Fatalf("err = %v, want the call to wait for the reader", err)
	}
	if n := released.reads.Load(); n != 1 {
		t.Fatalf("reads after return = %d, want exactly the one the call waited for", n)
	}
}

// TestStreamRunnerLargeDuplex: a payload far beyond the pipe buffer streams
// while the process writes an answer of the same size, without a deadlock.
func TestStreamRunnerLargeDuplex(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 4<<20/16)
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("cat"), nil, bytes.NewReader(payload), 8<<20)
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("err %v, %d of %d bytes back", err, len(out), len(payload))
	}
}

// TestStreamRunnerStderrBounded: a flood on stderr neither grows memory past
// the stderr bound nor makes the error text longer than its clip.
func TestStreamRunnerStderrBounded(t *testing.T) {
	_, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs("head -c 1048576 /dev/zero | tr '\\0' e >&2; exit 2"), nil, nil, 0)
	if err == nil || len(err.Error()) > wslHelperDetailMax+64 {
		t.Fatalf("err (%d bytes) = %.80q..., want an exit error with a clipped detail", len(fmt.Sprint(err)), fmt.Sprint(err))
	}
	b := &boundedBuffer{max: wslStreamStderrMax, drop: true}
	for range 100 {
		if n, err := b.Write(make([]byte, 1000)); n != 1000 || err != nil {
			t.Fatalf("a dropping write = %d, %v", n, err)
		}
	}
	if len(b.Bytes()) != wslStreamStderrMax {
		t.Fatalf("stderr kept %d bytes, want %d", len(b.Bytes()), wslStreamStderrMax)
	}
}

// TestStreamRunnerStuckReaderFailsLater: a reader that blocks past the join
// and then fails is ErrWSLStdinStuck (recognisable through StdinStuck), and
// its late failure races nothing the call returned (-race).
func TestStreamRunnerStuckReaderFailsLater(t *testing.T) {
	old := wslStreamStdinJoin
	wslStreamStdinJoin = 100 * time.Millisecond
	t.Cleanup(func() { wslStreamStdinJoin = old })
	release := make(chan struct{})
	r := &failAfterRelease{release: release}
	out, err := ExecWSLStreamRunner(context.Background(), "/bin/sh", shArgs(`echo '{"ok":true}'`), nil, r, 0)
	var stuck interface{ StdinStuck() bool }
	if !errors.Is(err, ErrWSLStdinStuck) || !errors.As(err, &stuck) || !stuck.StdinStuck() {
		t.Fatalf("err = %v, want ErrWSLStdinStuck", err)
	}
	close(release)
	if !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("stdout = %q", out)
	}
	time.Sleep(50 * time.Millisecond) // let the late failure land while the test still runs
}

// failAfterRelease blocks until release, then fails.
type failAfterRelease struct{ release chan struct{} }

func (f *failAfterRelease) Read([]byte) (int, error) {
	<-f.release
	return 0, errors.New("late failure")
}

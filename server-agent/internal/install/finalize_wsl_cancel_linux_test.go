// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package install

import (
	"bytes"
	"context"
	"io"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWSLCancelWithoutStdinEOF: wsl.exe neither relays the stdin EOF nor
// signals the Linux process when it is killed. The wrap plays that: the real
// helper's run-script gets a stdin that never ends and keeps running after
// the call returned. The helper's cancel command still stops the script
// before the tree is removed, so nothing recreates files at the final path.
func TestWSLCancelWithoutStdinEOF(t *testing.T) {
	requireNonRoot(t)
	if testHelperMain == nil {
		t.Skip("the install helper is not linked into this test binary")
	}
	w := newWSLEnv(t, nil)
	out := t.TempDir()
	helperDone := make(chan struct{})
	never, hold := io.Pipe()
	t.Cleanup(func() { _ = hold.Close() })
	w.stub.wrapCmd("run-script", func(ctx context.Context, args []string, _ func() ([]byte, error)) ([]byte, error) {
		go func() {
			defer close(helperDone)
			var buf bytes.Buffer
			testHelperMain(args, never, &buf, io.Discard)
		}()
		<-ctx.Done()
		return nil, ctx.Err()
	})
	marker := filepath.Join(out, "started")
	script := "echo started > " + marker + "\nwhile :; do mkdir -p venv; sleep 0.05; done\n"
	w.in.Apply(docOf(toWSL(scriptedCopy(t, w.src, w.srv, "job-n", helperPlatform(t), script))))
	waitPhase(t, w.in, "job-n", transfer.PhaseScripting)
	waitFor(t, "script started", func() bool { return exists(marker) })
	w.in.Apply(docOf())
	waitFor(t, "tree removed and record dropped", func() bool { return !exists(w.final()) && !w.led.Pending("job-n") })
	select {
	case <-helperDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the helper's run-script still runs after the cancel")
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Lstat(w.final()); err == nil {
		t.Fatal("the stopped script recreated the final path")
	}
	if cmds := w.stub.commands(); !before(cmds, "cancel", "remove") {
		t.Fatalf("helper commands = %v", cmds)
	}
}

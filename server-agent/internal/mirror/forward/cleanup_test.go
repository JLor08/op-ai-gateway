// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestCleanupRemovesOnlyOwnedFiles: with mirror_client off, the files an
// earlier client wrote (marker first) go, natively and in each running
// distro whose helper can remove them; a user's file stays, a stopped
// distro is addressed once it runs, and the pass ends when every distro
// was handled.
func TestCleanupRemovesOnlyOwnedFiles(t *testing.T) {
	home := t.TempDir()
	pip := filepath.Join(home, ".config", "pip", "pip.conf")
	uv := filepath.Join(home, ".config", "uv", "uv.toml")
	if _, err := clientcfg.WriteManaged(pip, clientcfg.PipConf(testProfile(7480))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uv, []byte("[[index]]\nurl = \"https://mine.example/simple\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	running := &fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles()}
	stopped := &fakeHelper{distro: "Later", features: bothFeatures}
	old := &fakeHelper{distro: "Old", running: true, features: []string{"mirror_env"}}
	failing := &fakeHelper{distro: "Flaky", running: true, features: bothFeatures, err: errors.New("helper failed")}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cleanup(ctx, home, []HelperCaller{running, stopped, old, failing}, tick)
	}()
	waitFor(t, func() bool { _, c := running.calls(); return len(c) == 1 })
	if _, err := os.Stat(pip); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the agent's pip.conf stayed: %v", err)
	}
	if b, err := os.ReadFile(uv); err != nil || len(b) == 0 {
		t.Fatalf("the user's uv.toml was touched: %v", err)
	}
	if _, c := running.calls(); !c[0].Remove || c[0].PipConf != "" {
		t.Fatalf("running distro got %+v, want remove", c)
	}
	if n, c := stopped.calls(); n != 0 || len(c) != 0 {
		t.Fatal("a stopped distro was addressed")
	}
	if _, c := old.calls(); len(c) != 0 {
		t.Fatal("a helper without mirror_config got mirror-config")
	}
	// The next pass: the stopped distro now runs, the failed one is retried.
	stopped.mu.Lock()
	stopped.running = true
	stopped.mu.Unlock()
	failing.mu.Lock()
	failing.err = nil
	failing.mu.Unlock()
	tick <- time.Time{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not end after every distro was handled")
	}
	for _, h := range []*fakeHelper{stopped, failing} {
		if _, c := h.calls(); len(c) == 0 || !c[len(c)-1].Remove {
			t.Fatalf("%s: got %+v, want remove", h.distro, c)
		}
	}
	if _, c := running.calls(); len(c) != 1 {
		t.Fatalf("a handled distro was addressed again: %d calls", len(c))
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"context"
	"testing"
	"time"
)

// TestManagerBinariesInUse: the binaries of instances that are not stopped or
// failed, read on the event loop. A stopped spec and a not_permitted one run
// nothing; a running one does until its process is gone.
func TestManagerBinariesInUse(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	stopped := baseSpec("U", "u")
	stopped.Binary = "/opt/other/llama-server"
	denied := baseSpec("T", "t")
	denied.Binary = "/opt/denied/llama-server"
	running := baseSpec("S", "m")
	m.Apply(Config{Specs: []Spec{running, stopped, denied}})
	if got := m.BinariesInUse(); len(got) != 0 {
		t.Fatalf("BinariesInUse() before any start = %v, want none", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := m.EnsureRunning(ctx, "t"); err == nil {
		t.Fatal("a binary outside the allowlist started")
	}
	_, release := ensureModel(t, m, "m")
	defer release()
	if st := statusFor(m, "T"); st == nil || st.State != StateNotPermitted {
		t.Fatalf("T = %+v, want not_permitted", st)
	}
	if got := m.BinariesInUse(); len(got) != 1 || got[0] != stubchildPath {
		t.Fatalf("BinariesInUse() = %v, want [%s] (running only; stopped and not_permitted run nothing)", got, stubchildPath)
	}

	release()
	m.Apply(Config{Specs: []Spec{stopped}})
	waitUntil(t, 10*time.Second, "the running instance's process ended", func() bool { return len(m.BinariesInUse()) == 0 })
}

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

// TestManagerBinariesInUseCountsDrainingAndBackoff: a draining instance still
// runs its binary, and one waiting out a crash backoff will exec it again;
// both count.
func TestManagerBinariesInUseCountsDrainingAndBackoff(t *testing.T) {
	skipOnWindows(t)
	t.Run("draining", func(t *testing.T) {
		shrinkTimings(t)
		setKillGrace(t, 3*time.Second)
		m := newTestManager(t, allowlistPolicy())
		spec := baseSpec("D", "d")
		spec.Args = stubArgsStubborn(0) // ignores SIGTERM: stays draining
		spec.IdleTimeoutSeconds = 1
		m.Apply(Config{Specs: []Spec{spec}})
		_, release := ensureModel(t, m, "d")
		release()
		waitUntil(t, 4*time.Second, "D draining with its process alive", func() bool {
			st := statusFor(m, "D")
			return st != nil && st.State == StateDraining && st.PID != 0
		})
		if got := m.BinariesInUse(); len(got) != 1 || got[0] != stubchildPath {
			t.Fatalf("BinariesInUse() while draining = %v, want [%s]", got, stubchildPath)
		}
	})
	t.Run("backoff", func(t *testing.T) {
		shrinkTimings(t)
		setBackoffWindow(t, 3*time.Second)
		m := newTestManager(t, allowlistPolicy())
		spec := baseSpec("B", "b")
		spec.Pinned = true
		m.Apply(Config{Specs: []Spec{spec}})
		waitUntil(t, 5*time.Second, "B running", func() bool {
			st := statusFor(m, "B")
			return st != nil && st.State == StateRunning
		})
		killInstance(t, m, "B", 0)
		waitUntil(t, 5*time.Second, "B in backoff without a process", func() bool {
			st := statusFor(m, "B")
			return st != nil && st.State == StateBackoff && st.PID == 0
		})
		if got := m.BinariesInUse(); len(got) != 1 || got[0] != stubchildPath {
			t.Fatalf("BinariesInUse() in backoff = %v, want [%s]", got, stubchildPath)
		}
	})
}

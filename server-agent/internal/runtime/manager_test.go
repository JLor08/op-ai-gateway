// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stubchildPath is built once per test binary run (TestMain) and shared by
// every test below -- there is no re-exec-helper pattern in this repository
// (verified: no TestHelperProcess/GO_WANT_HELPER anywhere, and no other test
// builds/spawns a compiled binary), so this package adds its own tiny
// real-process stand-in under testdata/ instead (testdata is excluded from
// the module build and from internal/archtest's package graph by the go
// tool itself).
var stubchildPath string

// fakewslPath is testdata/fakewsl, built beside stubchild: the wsl.exe the WSL
// lifecycle tests launch through (see its package doc).
var fakewslPath string

func TestMain(m *testing.M) {
	os.Exit(buildStubchildAndRun(m))
}

func buildStubchildAndRun(m *testing.M) int {
	if runtime.GOOS == "windows" {
		// Process-management tests self-skip on Windows (see skipOnWindows
		// below); no need to build the helper at all.
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "runtime-stubchild-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "manager_test: mkdtemp:", err)
		return 1
	}
	defer os.RemoveAll(dir)

	for _, helper := range []struct {
		name string
		dst  *string
	}{{"stubchild", &stubchildPath}, {"fakewsl", &fakewslPath}} {
		bin := filepath.Join(dir, helper.name)
		cmd := exec.Command("go", "build", "-o", bin, "./testdata/"+helper.name)
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "manager_test: build %s: %v\n%s", helper.name, err, out)
			return 1
		}
		*helper.dst = bin
	}
	return m.Run()
}

// skipOnWindows guards every test in this file that spawns a real process:
// process-group signaling (SIGTERM/SIGKILL to a negative PID) is unix-only
// (see proc_unix.go/proc_windows.go), and this repository's CI only runs
// ubuntu-latest, so there is no coverage loss in skipping here -- the same
// posture internal/certinstall's platform-specific files take (a
// //go:build split for the production code; this is the test-side
// counterpart for a suite that only makes sense on the platform where the
// production behavior it exercises is fully implemented).
func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("process-management tests are unix-only (see proc_windows.go); CI does not run this suite on Windows")
	}
}

// waitUntil polls cond every 5ms until it reports true or timeout elapses,
// failing the test on timeout. Never a fixed time.Sleep: a deterministic
// deadline-bounded poll instead of a synchronization guess.
func waitUntil(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for: %s", timeout, msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// shrinkTimings sets every package-level timing var to a small,
// deterministic-for-tests value and returns a restore func. The house
// pattern (client.backoffBase / certinstall.hookTimeout): save the
// original, mutate, restore via defer -- and since these vars are read by
// the owner goroutine, the restore must run strictly AFTER that Manager's
// Close() has fully joined every goroutine it spawned (defer order: defer
// restore BEFORE defer m.Close() in caller code, so Close runs first).
func shrinkTimings(t *testing.T) {
	t.Helper()
	origDrain, origKill := drainGrace, killGrace
	origBackoffBase, origBackoffCap := backoffBase, backoffCap
	origStable := stableRunThreshold
	origHealthPoll := healthPollInterval
	origIdleTick := idleTickInterval

	drainGrace = 200 * time.Millisecond
	killGrace = 200 * time.Millisecond
	backoffBase = 60 * time.Millisecond
	backoffCap = 500 * time.Millisecond
	stableRunThreshold = 150 * time.Millisecond
	healthPollInterval = 20 * time.Millisecond
	idleTickInterval = 30 * time.Millisecond

	t.Cleanup(func() {
		drainGrace, killGrace = origDrain, origKill
		backoffBase, backoffCap = origBackoffBase, origBackoffCap
		stableRunThreshold = origStable
		healthPollInterval = origHealthPoll
		idleTickInterval = origIdleTick
	})
}

// stubArgs builds the standard argv for the stub child binary. invocationLog
// may be "" to skip writing one.
func stubArgs(healthDelay, crashAfter time.Duration, exitCode int, invocationLog string) []string {
	args := []string{
		"-port", "${PORT}",
		"-health-delay", healthDelay.String(),
	}
	if crashAfter > 0 {
		args = append(args, "-crash-after", crashAfter.String(), "-exit-code", fmt.Sprintf("%d", exitCode))
	}
	if invocationLog != "" {
		args = append(args, "-invocation-log", invocationLog)
	}
	return args
}

// baseSpec returns a minimal, valid launch spec for the stub child.
func baseSpec(id, upstreamModel string) Spec {
	return Spec{
		ID:                          id,
		Model:                       id,
		UpstreamModel:               upstreamModel,
		Binary:                      stubchildPath,
		Args:                        stubArgs(0, 0, 0, ""),
		Env:                         map[string]string{},
		HealthPath:                  "/health",
		HealthTimeoutSeconds:        2,
		StartupTimeoutSeconds:       5,
		IdleTimeoutSeconds:          0,
		AdmissionWaitTimeoutSeconds: 5,
		GPUs:                        []SpecGPU{},
	}
}

func allowlistPolicy() LocalPolicy {
	return LocalPolicy{AllowedBinaries: []string{stubchildPath}}
}

func newTestManager(t *testing.T, policy LocalPolicy) *Manager {
	t.Helper()
	m := NewManager(ManagerOptions{Policy: policy, Getenv: func(string) string { return "" }})
	t.Cleanup(m.Close)
	return m
}

func httpEcho(t *testing.T, endpoint, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(endpoint+"/v1/echo", "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s/v1/echo: %v", endpoint, err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got)
}

func httpGetOK(endpoint, path string) bool {
	resp, err := http.Get(endpoint + path)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func statusFor(m *Manager, specID string) *Status {
	for _, s := range m.Status() {
		s := s
		if s.SpecID == specID {
			return &s
		}
	}
	return nil
}

func countInvocations(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read invocation log: %v", err)
	}
	lines := bytes.Count(data, []byte("\n"))
	return lines
}

// ---------------------------------------------------------------------------

func TestManagerStartsAndServes(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer release()

	if endpoint == "" {
		t.Fatal("EnsureRunning returned an empty endpoint")
	}
	code, body := httpEcho(t, endpoint, "hello")
	if code != http.StatusOK || body != "hello" {
		t.Errorf("echo = (%d, %q), want (200, %q)", code, body, "hello")
	}

	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateRunning {
		t.Fatalf("Status()[spec-a].State = %+v, want running", st)
	}
	if st.Model != "model-a" {
		t.Errorf("Status()[spec-a].Model = %q, want %q", st.Model, "model-a")
	}

	loaded := m.LoadedModels()
	found := false
	for _, name := range loaded {
		if name == "model-a" {
			found = true
		}
	}
	if !found {
		t.Errorf("LoadedModels() = %v, want it to contain %q", loaded, "model-a")
	}
}

func TestManagerRespectsAllowlist(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, LocalPolicy{AllowedBinaries: []string{"/not/the/stub"}})

	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted", err)
	}

	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted {
		t.Fatalf("Status()[spec-a].State = %+v, want not_permitted", st)
	}
}

// TestManagerZeroGPUBudgetIsUnconstrained is the whole-path counterpart to
// TestAdmitZeroBudgetIsUnconstrained: it drives a `budget_mb: 0` row through
// the real Config -> buildSnapshot -> Admit chain rather than a hand-built
// PolicySnapshot, so the map-construction step (which copies every row
// verbatim, zeros included) is covered too. A spec on a GPU whose budget row
// is 0 must actually START; the paired sub-test keeps a real ceiling
// refusing, so "admit everything" cannot pass this.
func TestManagerZeroGPUBudgetIsUnconstrained(t *testing.T) {
	t.Run("zero budget starts the spec", func(t *testing.T) {
		skipOnWindows(t)
		shrinkTimings(t)
		m := newTestManager(t, allowlistPolicy())

		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 8000}}
		m.Apply(Config{
			GPUBudgets: []GPUBudget{{Index: 0, BudgetMB: 0}},
			Specs:      []Spec{spec},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, release, err := m.EnsureRunning(ctx, "model-a")
		if err != nil {
			t.Fatalf("EnsureRunning with a 0 MB budget row = %v, want nil: a 0 budget means unconstrained, exactly like an absent row", err)
		}
		defer release()

		st := statusFor(m, "spec-a")
		if st == nil || st.State != StateRunning {
			t.Fatalf("Status()[spec-a].State = %+v, want running", st)
		}
	})

	t.Run("positive budget below demand still refuses", func(t *testing.T) {
		skipOnWindows(t)
		shrinkTimings(t)
		m := newTestManager(t, allowlistPolicy())

		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 8000}}
		m.Apply(Config{
			GPUBudgets: []GPUBudget{{Index: 0, BudgetMB: 4000}},
			Specs:      []Spec{spec},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _, err := m.EnsureRunning(ctx, "model-a")
		if !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted", err)
		}

		st := statusFor(m, "spec-a")
		if st == nil || st.State != StateNotPermitted {
			t.Fatalf("Status()[spec-a].State = %+v, want not_permitted", st)
		}
	})
}

func TestManagerStartTimeout(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(10*time.Second, 0, 0, "") // health never becomes ready in time
	spec.StartupTimeoutSeconds = 1

	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if !errors.Is(err, ErrStartTimeout) {
		t.Fatalf("EnsureRunning error = %v, want ErrStartTimeout", err)
	}

	// Fix round 1 / I2: a failed start now enters backoff exactly like a
	// crash (rate-limits a non-pinned spec's retries and gives a pinned
	// one a retry at all), so start_failed is transient -- by the time
	// Status() is polled it has almost always already advanced to backoff
	// in the same synchronous transition, the same way a crash's
	// momentary "crashed" is never observable either.
	st := statusFor(m, "spec-a")
	if st == nil || (st.State != StateStartFailed && st.State != StateBackoff) {
		t.Fatalf("Status()[spec-a].State = %+v, want start_failed or backoff", st)
	}
	if st.LastError == nil {
		t.Fatal("Status()[spec-a].LastError is nil, want it set")
	}
}

func TestManagerEvictsIdleForIncompatible(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	specB := baseSpec("spec-b", "model-b")
	// No coresident pair -> A and B are matrix-incompatible.
	m.Apply(Config{Specs: []Spec{specA, specB}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, releaseA, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning(model-a): %v", err)
	}
	releaseA() // idle now: InFlight 0, evictable

	endpointB, releaseB, err := m.EnsureRunning(ctx, "model-b")
	if err != nil {
		t.Fatalf("EnsureRunning(model-b): %v", err)
	}
	defer releaseB()
	if endpointB == "" {
		t.Fatal("expected a non-empty endpoint for model-b")
	}

	waitUntil(t, 3*time.Second, "spec-a stopped after eviction", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStopped
	})
	st := statusFor(m, "spec-b")
	if st == nil || st.State != StateRunning {
		t.Fatalf("Status()[spec-b].State = %+v, want running", st)
	}
}

func TestManagerNeverEvictsPinned(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	specA.Pinned = true
	specB := baseSpec("spec-b", "model-b")
	specB.AdmissionWaitTimeoutSeconds = 1

	m.Apply(Config{Specs: []Spec{specA, specB}})

	waitUntil(t, 3*time.Second, "pinned spec-a running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err := m.EnsureRunning(ctx, "model-b")
	elapsed := time.Since(start)
	if !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning(model-b) error = %v, want ErrAdmissionBlocked", err)
	}
	if elapsed < 900*time.Millisecond {
		t.Errorf("EnsureRunning(model-b) returned after %s, want it to have actually waited out the ~1s admission_wait_timeout", elapsed)
	}

	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateRunning {
		t.Fatalf("pinned spec-a must never be evicted, got state %+v", st)
	}
}

// TestManagerQueueWakesOnCompletion proves B waits for A's release and is
// woken by it, WITHOUT the M6-flagged time.Sleep(50ms) "peek and see
// nothing" heuristic: instead it compares monotonic timestamps. B's
// EnsureRunning call can only complete via the owner processing A's
// release -> wakeAllPendingWaiters -> admitAndStart(B) -> succeedPending,
// so if B ever resolved BEFORE release was even called (e.g. a bug that
// evicts a "busy" process), its recorded completion time would be provably
// earlier than the moment release was invoked. No polling, no sleep, no
// flaky race window.
func TestManagerQueueWakesOnCompletion(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	specB := baseSpec("spec-b", "model-b")
	m.Apply(Config{Specs: []Spec{specA, specB}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, releaseA, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning(model-a): %v", err)
	}
	// Do NOT release yet: A is busy (InFlight=1), so B cannot evict it.

	type result struct {
		endpoint string
		release  func()
		err      error
		at       time.Time
	}
	resultCh := make(chan result, 1)
	go func() {
		ep, rel, err := m.EnsureRunning(ctx, "model-b")
		resultCh <- result{ep, rel, err, time.Now()}
	}()

	releasedAt := time.Now()
	releaseA()

	select {
	case r := <-resultCh:
		if r.at.Before(releasedAt) {
			t.Fatalf("EnsureRunning(model-b) completed at %v, before model-a's release was even called at %v -- it must have waited for the release, not evicted a busy process", r.at, releasedAt)
		}
		if r.err != nil {
			t.Fatalf("EnsureRunning(model-b) after release = %v", r.err)
		}
		if r.endpoint == "" {
			t.Fatal("EnsureRunning(model-b) returned an empty endpoint")
		}
		r.release()
	case <-time.After(5 * time.Second):
		t.Fatal("EnsureRunning(model-b) did not wake up after model-a was released")
	}
}

func TestManagerDrainWaitsForInFlight(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	// Do not release: simulate an in-flight request being served.

	// force_stopped triggers a drain even though InFlight > 0.
	forced := spec
	forced.AdminState = "force_stopped"
	m.Apply(Config{Specs: []Spec{forced}})

	waitUntil(t, 2*time.Second, "spec-a Draining", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateDraining
	})

	if !httpGetOK(endpoint, "/health") {
		t.Fatal("process was killed while a request was still in flight -- drain must wait for InFlight to reach zero")
	}

	release()

	waitUntil(t, 3*time.Second, "process actually terminated after release", func() bool {
		return !httpGetOK(endpoint, "/health")
	})
}

func TestManagerCrashBackoffAndLastError(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 100*time.Millisecond, 3, "")
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	release()

	waitUntil(t, 3*time.Second, "spec-a reaches backoff after the scripted crash", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateBackoff
	})

	st := statusFor(m, "spec-a")
	if st.LastError == nil {
		t.Fatal("LastError is nil after a crash, want it set")
	}
	if st.LastError.ExitCode != 3 {
		t.Errorf("LastError.ExitCode = %d, want 3", st.LastError.ExitCode)
	}
	if st.LastError.StderrTail == "" || !strings.Contains(st.LastError.StderrTail, "scripted crash") {
		t.Errorf("LastError.StderrTail = %q, want it to contain the crash line", st.LastError.StderrTail)
	}

	// A request arriving during backoff waits for the retry rather than
	// bypassing it: this call must block roughly until backoffBase elapses.
	start := time.Now()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	endpoint, release2, err := m.EnsureRunning(ctx2, "model-a")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("EnsureRunning during/after backoff: %v", err)
	}
	defer release2()
	if elapsed < backoffBase/2 {
		t.Errorf("EnsureRunning resolved after only %s, want it to have waited out the backoff (base=%s)", elapsed, backoffBase)
	}
	if endpoint == "" {
		t.Fatal("expected a non-empty endpoint after the backoff retry succeeded")
	}

	stAfter := statusFor(m, "spec-a")
	if stAfter.State != StateRunning {
		t.Fatalf("Status()[spec-a].State = %v, want running after the successful restart", stAfter.State)
	}
	if stAfter.LastError != nil {
		t.Errorf("LastError = %+v, want nil: it must be cleared by the next SUCCESSFUL start", stAfter.LastError)
	}
}

func TestManagerIdleTimeoutUnloads(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.IdleTimeoutSeconds = 1

	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	release()

	waitUntil(t, 4*time.Second, "spec-a idle-unloaded to stopped", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStopped
	})
}

func TestManagerForceStoppedBlocksEnsure(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	invocationLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, invocationLog)
	spec.AdminState = "force_stopped"

	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning error = %v, want ErrAdmissionBlocked", err)
	}

	if n := countInvocations(t, invocationLog); n != 0 {
		t.Errorf("invocation count = %d, want 0: force_stopped must never start a process", n)
	}
}

func TestManagerPinnedStartsOnApply(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	invocationLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, invocationLog)
	spec.Pinned = true

	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 3*time.Second, "pinned spec-a running without any EnsureRunning call", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	if n := countInvocations(t, invocationLog); n != 1 {
		t.Errorf("invocation count = %d, want exactly 1", n)
	}
}

// TestManagerConcurrentEnsureSingleStart is the load-bearing proof that the
// serialized owner works: many concurrent EnsureRunning calls for one cold
// spec must start EXACTLY ONE process. Counted from the CHILD side (the
// stub's own invocation log, appended to once per real exec), never from
// the manager's own bookkeeping -- the manager's view is exactly what this
// test exists to validate, so it cannot also be the source of truth.
func TestManagerConcurrentEnsureSingleStart(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	invocationLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, invocationLog)
	m.Apply(Config{Specs: []Spec{spec}})

	const n = 10
	var wg sync.WaitGroup
	errs := make([]error, n)
	endpoints := make([]string, n)
	releases := make([]func(), n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ep, rel, err := m.EnsureRunning(ctx, "model-a")
			endpoints[i], releases[i], errs[i] = ep, rel, err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: EnsureRunning error = %v", i, err)
		}
	}
	for i, rel := range releases {
		if rel != nil {
			rel()
		} else {
			_ = endpoints[i]
		}
	}

	if got := countInvocations(t, invocationLog); got != 1 {
		t.Fatalf("child-side invocation count = %d, want exactly 1 (single-start property violated)", got)
	}
}

func TestManagerTransitionsCoalesce(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})

	// Drain any signal from Apply/registration before the real assertion.
	select {
	case <-m.Transitions():
	default:
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer release()
	// This single EnsureRunning call alone drives at least two transitions
	// (Stopped->Starting, Starting->Running); buffered(1) must coalesce them.

	select {
	case <-m.Transitions():
	default:
		t.Fatal("expected a pending transition signal after at least two state changes")
	}
	select {
	case <-m.Transitions():
		t.Fatal("Transitions() must be buffered(1): a second receive right after the first must find nothing pending")
	default:
	}
}

// ---------------------------------------------------------------------------
// Fix round 1: C1, C2, C3, I1, I2, I3, I4 below are each written to FAIL
// against the pre-fix code -- confirmed by running them before applying the
// corresponding manager.go change.
// I5's two tests are new COVERAGE for already-correct behavior (not bugs),
// so they pass immediately, before and after this round's other changes.
// ---------------------------------------------------------------------------

// TestManagerEnsureRunningReturnsOnContextCancelWhileQueued is C1: a queued
// EnsureRunning call whose context is cancelled must return promptly, not
// hang forever. Before the fix, handleCancelEnsure removed the waiter from
// st.pending WITHOUT ever sending to its reply channel, so the caller never
// unblocked (only Manager.Close, at test cleanup, would have ended it).
func TestManagerEnsureRunningReturnsOnContextCancelWhileQueued(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	specA.Pinned = true
	specB := baseSpec("spec-b", "model-b")
	specB.AdmissionWaitTimeoutSeconds = 0 // wait until ctx is done -- only cancellation can end this wait
	m.Apply(Config{Specs: []Spec{specA, specB}})

	waitUntil(t, 3*time.Second, "pinned spec-a running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := m.EnsureRunning(ctx, "model-b")
		errCh <- err
	}()

	// Let model-b actually reach st.pending (past the first select in
	// EnsureRunning) before cancelling -- otherwise cancelling might only
	// exercise the already-correct "cancelled before the send" path instead
	// of the queued-waiter path this test targets.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("EnsureRunning returned a nil error after its context was cancelled while queued")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EnsureRunning did not return within 2s of its context being cancelled while queued -- BUG C1: handleCancelEnsure removes the waiter without ever resolving its reply channel")
	}
}

// TestManagerCancelWhileStartingStillComesUp: a caller that leaves while its
// spec is Starting drops only its own waiter. The start already under way runs
// to Running with nothing in flight and counts as a use -- coming up stamps
// LastUsed, so the idle timeout is measured from then instead of draining the
// child at once -- and the idle policy then unloads it as after any request.
func TestManagerCancelWhileStartingStillComesUp(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(time.Second, 0, 0, "")
	spec.IdleTimeoutSeconds = 2
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		release func()
		err     error
	}
	resultCh := make(chan result, 1)
	go func() {
		_, release, err := m.EnsureRunning(ctx, "model-a")
		resultCh <- result{release: release, err: err}
	}()
	waitUntil(t, 2*time.Second, "spec-a starting", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStarting
	})
	cancel()
	select {
	case r := <-resultCh:
		if !errors.Is(r.err, context.Canceled) {
			t.Fatalf("EnsureRunning after a cancel while Starting = %v, want context.Canceled", r.err)
		}
		if r.release != nil {
			t.Fatal("EnsureRunning returned a release func with its error; a dropped waiter has nothing to release")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EnsureRunning did not return within 2s of its context being cancelled while Starting")
	}

	waitUntil(t, 5*time.Second, "spec-a running although its only caller left", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})
	if st := statusFor(m, "spec-a"); st.InFlight != 0 {
		t.Errorf("InFlight = %d, want 0: nobody is waiting on this start any more", st.InFlight)
	}
	// An absence has no event to wait for. A LastUsed left unset would put
	// the 2s idle timeout in the past, and the next idle scan (every 30ms
	// here) would drain the child long before this window ends.
	time.Sleep(300 * time.Millisecond)
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
		t.Fatalf("spec-a status = %+v 300ms after coming up, want still running: coming up counts as a use", st)
	}
	waitUntil(t, 5*time.Second, "spec-a idle-unloaded once its idle timeout elapsed", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStopped
	})
}

// TestManagerEnsureRunningResolvesWhenSpecRemovedByApply is C2: a waiter
// queued on a spec that Apply then removes must be resolved, not dropped.
// Before the fix, applyConfig's delete(o.specs, id) (and onProcExited's,
// for a removed spec that was still draining) discarded st.pending
// entirely, and handleWaiterTimeout returned silently once st was nil --
// so even a configured AdmissionWaitTimeoutSeconds could not rescue the
// caller.
func TestManagerEnsureRunningResolvesWhenSpecRemovedByApply(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	specA.Pinned = true
	specB := baseSpec("spec-b", "model-b")
	specB.AdmissionWaitTimeoutSeconds = 1
	m.Apply(Config{Specs: []Spec{specA, specB}})

	waitUntil(t, 3*time.Second, "pinned spec-a running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	errCh := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_, _, err := m.EnsureRunning(ctx, "model-b")
		errCh <- err
	}()

	time.Sleep(100 * time.Millisecond) // let model-b actually queue before removing its spec
	m.Apply(Config{Specs: []Spec{specA}})

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrModelNotManaged) {
			t.Errorf("EnsureRunning(model-b) after its spec was removed = %v, want ErrModelNotManaged", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("EnsureRunning(model-b) did not resolve within 3s of its spec being removed by Apply -- BUG C2: a waiter on a removed spec is dropped without being resolved, and even its own admission_wait_timeout cannot rescue it because handleWaiterTimeout returns silently once the spec is gone")
	}
}

// TestManagerInFlightResetAfterCrash is C3: InFlight must return to zero
// once the process that was serving a request is gone, even if release()
// is never called (exactly what happens in production when the connection
// dies along with the crash). Before the fix, onProcExited never touched
// st.inFlight, so a spec that crashed once under load became permanently
// un-evictable: Admit's isEvictable requires InFlight==0, so the stuck
// counter made this spec block every incompatible model as though it were
// pinned, and it could never idle-unload either.
func TestManagerInFlightResetAfterCrash(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 100*time.Millisecond, 3, "")
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	// Deliberately never call release(): the request was in flight when the
	// child crashed.

	waitUntil(t, 3*time.Second, "spec-a reaches backoff after the scripted crash", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateBackoff
	})

	st := statusFor(m, "spec-a")
	if st.InFlight != 0 {
		t.Fatalf("InFlight = %d after a crash with no release() call, want 0 -- BUG C3: onProcExited never resets InFlight, so this spec becomes permanently un-evictable/never idle-unloadable, as if pinned", st.InFlight)
	}
}

// TestBackoffDelayForEscalatesAndCaps is a fast, deterministic unit check
// on the pure backoff-math helper (no processes spawned) -- a cheap
// complement to TestManagerCrashBackoffEscalates below, which proves the
// Manager actually uses this escalation rather than resetting failures too
// early.
func TestBackoffDelayForEscalatesAndCaps(t *testing.T) {
	origBase, origCap := backoffBase, backoffCap
	backoffBase, backoffCap = 100*time.Millisecond, 1*time.Second
	defer func() { backoffBase, backoffCap = origBase, origCap }()

	d1 := backoffDelayFor(1)
	d2 := backoffDelayFor(2)
	d3 := backoffDelayFor(3)
	if d1 != 100*time.Millisecond {
		t.Errorf("backoffDelayFor(1) = %s, want 100ms", d1)
	}
	if d2 <= d1 {
		t.Errorf("backoffDelayFor(2) = %s, want > backoffDelayFor(1) = %s", d2, d1)
	}
	if d3 <= d2 {
		t.Errorf("backoffDelayFor(3) = %s, want > backoffDelayFor(2) = %s", d3, d2)
	}
	if d10 := backoffDelayFor(10); d10 != 1*time.Second {
		t.Errorf("backoffDelayFor(10) = %s, want capped at 1s", d10)
	}
}

// TestManagerCrashBackoffEscalates is I1: repeated crashes must produce
// escalating backoff delays, not the same base delay every time. Before
// the fix, handleStartResult's success branch reset st.failures to 0 on
// EVERY successful (re)start, so backoffDelayFor(1) -- the base delay --
// was recomputed after every single crash, and handleStableRun's
// stable-run reset (which already implements the behavior the brief asked
// for) was unreachable dead code.
func TestManagerCrashBackoffEscalates(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t) // this suite's backoffBase=60ms, backoffCap=500ms

	m := newTestManager(t, allowlistPolicy())

	invocationLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true // so each backoff-fire automatically retries (wantUp requires pending>0 || Pinned || force_running)
	spec.Args = stubArgs(0, 20*time.Millisecond, 1, invocationLog)
	m.Apply(Config{Specs: []Spec{spec}})

	const window = 2 * time.Second
	time.Sleep(window)

	got := countInvocations(t, invocationLog)
	// Constant (buggy) backoff: ~20ms crash + ~60ms base delay per cycle =>
	// roughly 20-25 restarts in 2s. True escalation (60,120,240,480,500,500
	// ms, capped) => roughly 5 restarts in the same window. 15 cleanly
	// separates the two without being timing-fragile.
	const maxWithEscalation = 15
	if got > maxWithEscalation {
		t.Fatalf("invocation count = %d within %s, want <= %d -- BUG I1: st.failures is reset to 0 on every successful start, so every crash computes the same base backoff delay instead of escalating", got, window, maxWithEscalation)
	}
}

// TestManagerStartFailedRetriesWhenPinned is I2(a): a pinned spec whose
// start never becomes healthy must still be retried automatically, not go
// permanently dead after one failure. Before the fix, StateStartFailed had
// no backoff scheduled at all, so a pinned spec sat in start_failed forever
// until an unrelated config edit.
func TestManagerStartFailedRetriesWhenPinned(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	spec.Args = stubArgs(10*time.Second, 0, 0, "") // health never arrives
	spec.StartupTimeoutSeconds = 1
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 3*time.Second, "first start failure observed", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.LastError != nil && st.LastError.Failures >= 1
	})

	waitUntil(t, 6*time.Second, "a SECOND start failure observed after backoff", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.LastError != nil && st.LastError.Failures >= 2
	})
}

// TestManagerStartFailedIsRateLimitedForNonPinned is I2(b): a non-pinned
// spec whose start always fails must not re-exec once per incoming
// request with no rate limit. Before the fix, every EnsureRunning call
// against a start_failed spec triggered a brand new exec attempt.
func TestManagerStartFailedIsRateLimitedForNonPinned(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origBase, origCap := backoffBase, backoffCap
	// Long enough that a second rapid request must queue, not re-exec.
	// backoffCap must be raised too -- shrinkTimings leaves it at 500ms,
	// which would otherwise silently clamp this back down.
	backoffBase = 5 * time.Second
	backoffCap = 10 * time.Second
	defer func() { backoffBase, backoffCap = origBase, origCap }()

	m := newTestManager(t, allowlistPolicy())

	invocationLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(10*time.Second, 0, 0, invocationLog) // health never arrives -> always start_timeout
	spec.StartupTimeoutSeconds = 1
	// Deliberately larger than StartupTimeoutSeconds so this test's first
	// assertion isolates I2(b) even before I3 (the admission-wait timer
	// wrongly running through startup) is fixed -- otherwise the two timers
	// could race at ~1s and the first call could return ErrAdmissionBlocked
	// instead of ErrStartTimeout for an unrelated reason.
	spec.AdmissionWaitTimeoutSeconds = 3
	m.Apply(Config{Specs: []Spec{spec}})

	ctx1, cancel1 := context.WithTimeout(context.Background(), 4*time.Second)
	_, _, err1 := m.EnsureRunning(ctx1, "model-a")
	cancel1()
	if !errors.Is(err1, ErrStartTimeout) {
		t.Fatalf("first EnsureRunning error = %v, want ErrStartTimeout", err1)
	}
	if got := countInvocations(t, invocationLog); got != 1 {
		t.Fatalf("invocation count after the first failed attempt = %d, want 1", got)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	_, _, err2 := m.EnsureRunning(ctx2, "model-a")
	cancel2()
	if !errors.Is(err2, ErrAdmissionBlocked) {
		t.Fatalf("second EnsureRunning error (issued during the still-active 5s backoff) = %v, want ErrAdmissionBlocked (queued, not re-executed)", err2)
	}
	if got := countInvocations(t, invocationLog); got != 1 {
		t.Fatalf("invocation count after a second request during an active backoff = %d, want still 1 -- BUG I2(b): a non-pinned start_failed spec re-execs once per request with no rate limit", got)
	}
}

// TestManagerAdmissionWaitDoesNotFireDuringStartup is I3: the brief
// specifies EnsureRunning may block for admission-wait PLUS startup, but
// before the fix the admission-wait timer was never cancelled once the
// target actually started -- so the first request to any cold model
// slower than its own admission_wait_timeout_seconds got a misleading
// ErrAdmissionBlocked instead of the endpoint it should have received a
// few seconds later.
func TestManagerAdmissionWaitDoesNotFireDuringStartup(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(2*time.Second, 0, 0, "") // healthy at ~2s
	spec.StartupTimeoutSeconds = 5
	spec.AdmissionWaitTimeoutSeconds = 1 // shorter than the time-to-healthy
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	endpoint, release, err := m.EnsureRunning(ctx, "model-a")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("EnsureRunning = %v after %s -- BUG I3: the admission-wait timer is never cancelled once the target enters Starting, so it wrongly fires mid-startup instead of letting the caller wait for health", err, elapsed)
	}
	defer release()
	if endpoint == "" {
		t.Fatal("expected a non-empty endpoint")
	}
	if elapsed < 1900*time.Millisecond {
		t.Errorf("EnsureRunning returned after only %s, want it to have actually waited for the ~2s health delay", elapsed)
	}
}

// TestManagerCrashDuringDrainIsClassifiedAsCrashNotStartFailure is I4: a
// child that exits on its own (not because the owner signalled it) while
// Draining must still be classified as a crash, since it had already
// passed its health check and was genuinely serving. Before the fix,
// onProcExited keyed the classification off the CURRENT state
// (st.state == StateRunning), which is false while Draining, so this
// exact scenario was misreported as start_failed with "process exited
// before becoming healthy" for a process that had been healthy all along.
func TestManagerCrashDuringDrainIsClassifiedAsCrashNotStartFailure(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 100*time.Millisecond, 7, "")
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	// Do not release: InFlight stays 1, so the drain below cannot terminate
	// the process immediately -- it must sit in StateDraining, waiting for
	// InFlight to reach zero, when the scripted crash fires on its own.

	forced := spec
	forced.AdminState = "force_stopped"
	m.Apply(Config{Specs: []Spec{forced}})

	waitUntil(t, 2*time.Second, "spec-a is Draining", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateDraining
	})

	waitUntil(t, 3*time.Second, "the crash is eventually reported", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.LastError != nil
	})

	st := statusFor(m, "spec-a")
	if st.State != StateCrashed && st.State != StateBackoff {
		t.Fatalf("State = %v, want crashed (or backoff, immediately after) -- BUG I4: a child that exits on its own while Draining is misclassified as start_failed because onProcExited keys off the CURRENT state instead of whether the process had ever passed a health check", st.State)
	}
	if st.LastError == nil || st.LastError.ExitCode != 7 {
		t.Fatalf("LastError = %+v, want ExitCode=7", st.LastError)
	}
	if !strings.Contains(st.LastError.Message, "unexpectedly") {
		t.Errorf("LastError.Message = %q, want it to say the process crashed unexpectedly, not that it failed to become healthy", st.LastError.Message)
	}
}

// TestManagerRejectsReservedEnvKeyPathOrHome is I5 (first of two): a
// manager-level test that a spec Env key of PATH or HOME -- one of the two
// refusals that each cost a review round to establish in ExpandPlaceholders
// -- actually surfaces as ErrNotPermitted/StateNotPermitted THROUGH the
// Manager, not just at the policy_local unit level.
func TestManagerRejectsReservedEnvKeyPathOrHome(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Env = map[string]string{"PATH": "/evil"}
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted (spec env key PATH is agent-owned)", err)
	}
	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted {
		t.Fatalf("Status()[spec-a].State = %+v, want not_permitted", st)
	}
}

// TestManagerRejectsAgentOwnEnvNamespaceReference is I5 (second of two):
// ${AGENT_ENV:OP_AGENT_*} must never reach a spec through the Manager --
// the exact exfiltration path a prior review round closed in
// ExpandPlaceholders.
func TestManagerRejectsAgentOwnEnvNamespaceReference(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Env = map[string]string{"TOKEN": "${AGENT_ENV:OP_AGENT_TOKEN}"}
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted (${AGENT_ENV:OP_AGENT_*} must never reach a spec)", err)
	}
	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted {
		t.Fatalf("Status()[spec-a].State = %+v, want not_permitted", st)
	}
}

// TestManagerNotPermittedRetriesOnNextRequestNotOnApply is the I6 decision
// recorded as a test: a spec that was StateNotPermitted because of a
// missing ${AGENT_ENV:...} variable must succeed on the very next
// EnsureRunning call once the operator sets that variable on the agent
// host -- WITHOUT requiring an unrelated Apply/ETag change to clear the
// stuck state. See docs/architecture/cross-cutting/agent-runtime-manager.md
// §6 (final paragraph) for the full reasoning.
// TestManagerNotPermittedRetriesOnNextRequestNotOnApply is I6's property,
// updated for fix round 2 (R2-1) to account for notPermittedRetryInterval:
// a request INSIDE the interval must still get the cached verdict (the
// rate limit's whole point), but a request AFTER the interval elapses
// must re-evaluate fully and succeed once the underlying problem is
// fixed -- with no Apply/config change. This must not regress: R2-1 added
// a bound, not a return to I6's original stickiness.
func TestManagerNotPermittedRetriesOnNextRequestNotOnApply(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origInterval := notPermittedRetryInterval
	notPermittedRetryInterval = 200 * time.Millisecond
	defer func() { notPermittedRetryInterval = origInterval }()

	var tokenSet atomic.Bool
	getenv := func(name string) string {
		if name == "HF_TOKEN" && tokenSet.Load() {
			return "shh"
		}
		return ""
	}
	m := NewManager(ManagerOptions{Policy: allowlistPolicy(), Getenv: getenv})
	t.Cleanup(m.Close)

	spec := baseSpec("spec-a", "model-a")
	spec.Env = map[string]string{"HF_TOKEN": "${AGENT_ENV:HF_TOKEN}"}
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := m.EnsureRunning(ctx, "model-a")
	if !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("first EnsureRunning error = %v, want ErrNotPermitted (HF_TOKEN not yet set)", err)
	}

	// The operator fixes it on the AGENT HOST -- no gateway config change,
	// no Apply call, no ETag change. A request made immediately (still
	// inside the interval) must still get the CACHED verdict: that is the
	// rate limit's whole point, not a regression back to stickiness.
	tokenSet.Store(true)
	ctxImmediate, cancelImmediate := context.WithTimeout(context.Background(), 2*time.Second)
	_, _, errImmediate := m.EnsureRunning(ctxImmediate, "model-a")
	cancelImmediate()
	if !errors.Is(errImmediate, ErrNotPermitted) {
		t.Fatalf("EnsureRunning immediately after the fix (still inside notPermittedRetryInterval) = %v, want the cached ErrNotPermitted -- a request inside the interval must not re-evaluate yet", errImmediate)
	}

	time.Sleep(notPermittedRetryInterval + 100*time.Millisecond)

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	endpoint, release, err := m.EnsureRunning(ctx2, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning after the operator fixed the missing env var and the retry interval elapsed = %v, want success -- I6 must not regress: recovery needs no Apply/config change", err)
	}
	defer release()
	if endpoint == "" {
		t.Fatal("expected a non-empty endpoint")
	}
}

// TestManagerNotPermittedRateLimitsReEvaluation is R2-1: N rapid requests
// against a NotPermitted spec must perform only ONE full evaluation, not
// one per request. Counted from the FAKE's side (the injected Getenv
// closure's own call count), not from manager bookkeeping -- a missing
// (non-agent-owned) ${AGENT_ENV:NAME} is used as the failure cause because
// it is the one ExpandPlaceholders rejection that still calls getenv
// before erroring (the PATH/HOME and ${AGENT_ENV:OP_AGENT_*} causes
// deliberately never call getenv at all, by design -- see
// policy_local.go), giving a real external side effect to count.
func TestManagerNotPermittedRateLimitsReEvaluation(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origInterval := notPermittedRetryInterval
	notPermittedRetryInterval = 2 * time.Second
	defer func() { notPermittedRetryInterval = origInterval }()

	var getenvCalls atomic.Int64
	getenv := func(name string) string {
		if name == "MISSING_TOKEN" {
			getenvCalls.Add(1)
		}
		return ""
	}
	m := NewManager(ManagerOptions{Policy: allowlistPolicy(), Getenv: getenv})
	t.Cleanup(m.Close)

	spec := baseSpec("spec-a", "model-a")
	spec.Env = map[string]string{"HF_TOKEN": "${AGENT_ENV:MISSING_TOKEN}"}
	m.Apply(Config{Specs: []Spec{spec}})

	const n = 5
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, err := m.EnsureRunning(ctx, "model-a")
		cancel()
		if !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("attempt %d: EnsureRunning error = %v, want ErrNotPermitted", i, err)
		}
	}

	if got := getenvCalls.Load(); got != 1 {
		t.Fatalf("getenv(MISSING_TOKEN) called %d times across %d rapid requests within the retry interval, want exactly 1 -- BUG: NotPermitted must be rate-limited, not re-evaluated (ExpandPlaceholders re-run) on every request", got, n)
	}
}

// TestManagerPendingVRAMUnknownRateLimitsReEvaluation is R2-1's other
// half: N rapid requests against a PendingVRAMUnknown spec must invoke
// the installed measurer only ONCE, not once per request -- otherwise,
// once a later task wires a real nvidia-smi-backed measurer, a client
// retrying against a VRAM-blocked spec would drive an external process
// call at request rate on the single serialized owner goroutine.
func TestManagerPendingVRAMUnknownRateLimitsReEvaluation(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origInterval := notPermittedRetryInterval
	notPermittedRetryInterval = 2 * time.Second
	defer func() { notPermittedRetryInterval = origInterval }()
	// There are now TWO callers of the measurer: this test's subject, the
	// ADMISSION path (buildSnapshot), and the owner's housekeeping beat, which
	// measures the live processes independently of any request. shrinkTimings
	// puts that beat at 30ms, and the pinned spec below declares a GPU, so a
	// tick landing anywhere in the request loop would add an invocation this
	// test would read as a rate-limit failure -- a real flake, just a rare
	// one. Push the beat out past the whole test instead of loosening the
	// assertion, which is the part with the value in it. Restored by
	// shrinkTimings' own cleanup, and read once when the Manager below builds
	// its ticker, so it must be set BEFORE newTestManager.
	idleTickInterval = 10 * time.Second

	m := newTestManager(t, allowlistPolicy())

	var measurerCalls atomic.Int64
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		measurerCalls.Add(1)
		return nil
	})

	pinned := baseSpec("spec-pinned", "model-pinned")
	pinned.Pinned = true
	pinned.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}

	unknown := baseSpec("spec-unknown", "model-unknown")
	unknown.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}} // unknown demand, touches the pinned spec's GPU

	m.Apply(Config{Specs: []Spec{pinned, unknown}})

	waitUntil(t, 3*time.Second, "pinned spec-pinned running", func() bool {
		st := statusFor(m, "spec-pinned")
		return st != nil && st.State == StateRunning
	})
	measurerCalls.Store(0) // the pinned spec's own start also builds a snapshot; isolate the count to what follows

	const n = 5
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, err := m.EnsureRunning(ctx, "model-unknown")
		cancel()
		if !errors.Is(err, ErrAdmissionBlocked) {
			t.Fatalf("attempt %d: EnsureRunning error = %v, want ErrAdmissionBlocked", i, err)
		}
	}

	if got := measurerCalls.Load(); got != 1 {
		t.Fatalf("measurer invoked %d times across %d rapid requests within the retry interval, want exactly 1 -- BUG: PendingVRAMUnknown must be rate-limited, not re-evaluated (and re-measured) on every request", got, n)
	}
}

// TestManagerPendingVRAMUnknownReportsWhichSpecIsUnknown carries rule 5's
// terminal Message the rest of the way to the operator.
//
// Rule 4's block is the candidate's own missing estimate, so the state alone
// points at the field to fix. Rule 5's is not: the spec that goes into
// pending_vram_unknown is the one with a perfectly good estimate, while the
// unfilled one belongs to the PINNED spec beside it. admitAndStart used to
// drop Decision.Message on this branch (only the not_permitted branch read
// it), so the portal showed a spec waiting for VRAM with nothing anywhere
// naming what to fix -- and on an AMD, Apple or GPU-less host, where no
// measurer will ever resolve it, filling that estimate in is the ONLY way
// out (§5.3).
func TestManagerPendingVRAMUnknownReportsWhichSpecIsUnknown(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	// Pinned, running, and its own demand unknown: the occupant rule 5 fires
	// on. Pinned is what makes the block terminal rather than a Wait.
	unknown := baseSpec("spec-unknown", "model-unknown")
	unknown.Pinned = true
	unknown.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}

	// A real estimate, and the pair is OPEN, so nothing but rule 5 can
	// refuse it -- in particular not the co-residency matrix, whose closed
	// cell reports itself instead (see policy.go).
	known := baseSpec("spec-known", "model-known")
	known.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}

	m.Apply(Config{
		Specs:      []Spec{unknown, known},
		Coresident: [][2]string{{"spec-unknown", "spec-known"}},
	})

	waitUntil(t, 5*time.Second, "pinned spec-unknown running", func() bool {
		st := statusFor(m, "spec-unknown")
		return st != nil && st.State == StateRunning
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := m.EnsureRunning(ctx, "model-known"); !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning error = %v, want ErrAdmissionBlocked", err)
	}

	st := statusFor(m, "spec-known")
	if st == nil || st.State != StatePendingVRAMUnknown {
		t.Fatalf("Status()[spec-known] = %+v, want state %q", st, StatePendingVRAMUnknown)
	}
	if st.LastError == nil {
		t.Fatal("Status()[spec-known].LastError is nil -- BUG: the terminal reason names the OTHER spec, and dropping the message leaves the operator with nothing to act on")
	}
	if !strings.Contains(st.LastError.Message, "spec-unknown") {
		t.Errorf("LastError.Message = %q, want it to name spec-unknown as the spec whose demand is unknown", st.LastError.Message)
	}

	// The candidate's own state must not be blamed on the candidate: rule 4's
	// terminal still sends no message, so a spec blocked by its OWN unknown
	// demand keeps whatever LastError it already had.
	st2 := statusFor(m, "spec-unknown")
	if st2 == nil || st2.State != StateRunning {
		t.Fatalf("Status()[spec-unknown] = %+v, want it still running and untouched", st2)
	}
}

// TestManagerPrecedenceWaitRecordsWhyItIsWaiting carries the ADR-032 Wait's
// diagnostic the rest of the way to the operator, and the snapshot it builds
// is the one that has no way out on its own.
//
// `Wait` is the manager's silent branch: it leaves the spec queued and sets no
// state, no reason and no `last_error`, which is right for the waits that
// resolve themselves -- a busy neighbour finishes, a queued victim drains.
// The precedence Wait need not resolve at all. `scanIdle` skips
// `IdleTimeoutSeconds <= 0` and `0` means *never unload*, so an idle,
// unpinned, never-again-requested occupant of KNOWN demand keeps its card
// indefinitely, while the unknown-demand candidate -- forbidden to evict it --
// requeues to its admission timeout on every single request. Before this, that
// spec never started and nothing anywhere said why.
func TestManagerPrecedenceWaitRecordsWhyItIsWaiting(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	// The occupant: a real estimate, NOT pinned (a pinned one would be step
	// 2's terminal instead), and an idle timeout of 0 -- so once it is idle
	// nothing will ever unload it.
	known := baseSpec("spec-known", "model-known")
	known.GPUs = []SpecGPU{{Index: 0, VRAMMB: 5000}}
	known.IdleTimeoutSeconds = 0

	// The candidate: its own demand is the missing number, so it may start
	// only alone on gpu 0 and may not evict the spec that has one.
	unknown := baseSpec("spec-unknown", "model-unknown")
	unknown.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}
	unknown.AdmissionWaitTimeoutSeconds = 1

	// The pair is OPEN, and a generous budget: rule 1 and rule 3 must have
	// nothing to say, or they would produce the same Wait for another reason.
	m.Apply(Config{
		Specs:      []Spec{known, unknown},
		Coresident: [][2]string{{"spec-known", "spec-unknown"}},
		GPUBudgets: []GPUBudget{{Index: 0, BudgetMB: 20000}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, release, err := m.EnsureRunning(ctx, "model-known")
	cancel()
	if err != nil {
		t.Fatalf("EnsureRunning(model-known) error = %v, want the occupant to start", err)
	}
	release() // idle from here on, and with idle_timeout 0 it stays up
	waitUntil(t, 5*time.Second, "spec-known running", func() bool {
		st := statusFor(m, "spec-known")
		return st != nil && st.State == StateRunning
	})

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if _, _, err := m.EnsureRunning(ctx2, "model-unknown"); !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning(model-unknown) error = %v, want ErrAdmissionBlocked from the admission wait", err)
	}

	st := statusFor(m, "spec-unknown")
	if st == nil {
		t.Fatal("Status() has no row for spec-unknown")
	}
	if st.LastError == nil {
		t.Fatal("Status()[spec-unknown].LastError is nil -- BUG: the precedence Wait leaves the spec queued with no state change, no reason and no message, so a spec that can never start says nothing anywhere about why")
	}
	if !strings.Contains(st.LastError.Message, "spec-known") || !strings.Contains(st.LastError.Message, "gpu 0") {
		t.Errorf("LastError.Message = %q, want it to name spec-known and the contested gpu 0", st.LastError.Message)
	}

	// The occupant is the correctly configured one and must be left entirely
	// alone: still running (nothing was evicted for this) and not blamed.
	stk := statusFor(m, "spec-known")
	if stk == nil || stk.State != StateRunning {
		t.Fatalf("Status()[spec-known] = %+v, want it still running -- known demand is never evicted for unknown", stk)
	}
	if stk.LastError != nil {
		t.Errorf("Status()[spec-known].LastError = %+v, want nil: the spec whose estimate is filled in is not the one with a problem", stk.LastError)
	}
}

// TestManagerOrdinaryWaitStillRecordsNothing is the other half of that scope,
// and the reason the message is attached in `Admit` rather than to every Wait
// the manager sees. A spec waiting behind a BUSY neighbour is normal operation
// on a contested host; writing an error for it would put a warning icon on the
// portal's status row every time two models compete, which is exactly how a
// diagnostic stops being read.
func TestManagerOrdinaryWaitStillRecordsNothing(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	busy := baseSpec("spec-busy", "model-busy")
	candidate := baseSpec("spec-cand", "model-cand")
	candidate.AdmissionWaitTimeoutSeconds = 1
	// No Coresident entry: the pair is closed, so rule 1 blocks -- and the
	// blocker is busy, so it cannot be evicted either. Neither spec declares a
	// GPU, so no unknown-VRAM rule is in play at all.
	m.Apply(Config{Specs: []Spec{busy, candidate}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, release, err := m.EnsureRunning(ctx, "model-busy")
	cancel()
	if err != nil {
		t.Fatalf("EnsureRunning(model-busy) error = %v", err)
	}
	defer release() // NOT released yet: in-flight is what makes it unevictable

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if _, _, err := m.EnsureRunning(ctx2, "model-cand"); !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning(model-cand) error = %v, want ErrAdmissionBlocked from the admission wait", err)
	}

	if st := statusFor(m, "spec-cand"); st == nil || st.LastError != nil {
		t.Errorf("Status()[spec-cand].LastError = %+v, want nil -- an ordinary Wait must not write an error", st.LastError)
	}
}

// TestManagerApplyDoesNotResetBackoffOnUnrelatedSpecChange is M1: an
// Apply that changes spec B must not let spec A's crash backoff skip its
// current wait. Before the fix, applyConfig's terminal-state reset ran for
// every spec whenever the overall Config's ETag changed, regardless of
// whether THAT spec's own fields were touched.
func TestManagerApplyDoesNotResetBackoffOnUnrelatedSpecChange(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origBase, origCap := backoffBase, backoffCap
	// Long enough that an early Stopped would be observable as a bug;
	// backoffCap must be raised too, or shrinkTimings' 500ms cap would
	// silently clamp this back down.
	backoffBase = 3 * time.Second
	backoffCap = 10 * time.Second
	defer func() { backoffBase, backoffCap = origBase, origCap }()

	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	specA.Args = stubArgs(0, 50*time.Millisecond, 1, "")
	specB := baseSpec("spec-b", "model-b")
	m.Apply(Config{Specs: []Spec{specA, specB}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning(model-a): %v", err)
	}
	release()

	waitUntil(t, 2*time.Second, "spec-a reaches backoff", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateBackoff
	})

	// Touch only spec-b (spec-a's own fields are byte-identical).
	specBChanged := specB
	specBChanged.IdleTimeoutSeconds = 42
	m.Apply(Config{Specs: []Spec{specA, specBChanged}})

	st := statusFor(m, "spec-a")
	if st.State != StateBackoff {
		t.Fatalf("spec-a State = %v after an Apply that only touched spec-b, want it to still be backoff -- BUG M1: any config Apply resets every spec's backoff, letting a crash-looping spec skip its wait after an unrelated edit", st.State)
	}
}

// ---------------------------------------------------------------------------
// B6: Task 14's deferred concurrency residue, re-derived. Each test below
// fails against the pre-fix manager.
//
// stubArgsStubborn is stubArgs plus -ignore-sigterm: the child keeps serving
// /health after being signalled, so a test can actually look at manager state
// during the window between "this generation was told to die" and "this
// generation is gone". A cooperative child closes that window in
// microseconds, which is precisely why these three defects were only ever
// reasoned about rather than reproduced.
// ---------------------------------------------------------------------------

func stubArgsStubborn(healthDelay time.Duration) []string {
	return append(stubArgs(healthDelay, 0, 0, ""), "-ignore-sigterm")
}

// setKillGrace overrides killGrace AFTER shrinkTimings (whose t.Cleanup
// restores the original) and BEFORE the Manager is created, per
// shrinkTimings' documented ordering rule. Used to widen the
// SIGTERM->SIGKILL window so a stubborn child stays observably alive.
func setKillGrace(t *testing.T, d time.Duration) {
	t.Helper()
	orig := killGrace
	killGrace = d
	t.Cleanup(func() { killGrace = orig })
}

// waitUntilChildIsServing blocks until specID's child answers its health
// endpoint with ANY HTTP status (503 included: the stub answers 503 until its
// -health-delay elapses). Reaching that point proves the child got as far as
// http.ListenAndServe, which in stubchild's main() is strictly AFTER
// signal.Ignore(SIGTERM).
//
// This is load-bearing, not defensive. Without it these tests were vacuous:
// a spec is observably StateStarting within microseconds of cmd.Start(), long
// before the freshly exec'd child has finished Go runtime init and installed
// its SIGTERM disposition -- so a drain triggered "as soon as it is Starting"
// killed the child outright with SIGTERM's DEFAULT action, pollHealth
// returned on proc.exited without ever posting a result, and the very race
// the test names could not occur. It passed against the unfixed manager.
func waitUntilChildIsServing(t *testing.T, m *Manager, specID string) {
	t.Helper()
	waitUntil(t, 5*time.Second, "spec "+specID+"'s child is listening (so it has installed its SIGTERM disposition)", func() bool {
		st := statusFor(m, specID)
		if st == nil || st.Port == 0 {
			return false
		}
		resp, err := http.Get(endpointFor(st.Port) + "/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return true
	})
}

// TestManagerLateHealthResultDoesNotResurrectADrainingSpec is B6's third
// item, the PRE-EXISTING one: handleStartResult's setState was unconditional,
// so a health probe that lands after beginDrain already moved the spec to
// StateDraining overwrites that deliberate transition.
//
// The ok=true branch is the damaging one, and it is worse than a transient
// wrong status:
//
//   - StateRunning puts the spec back into LoadedModels(), which the router
//     serves as /running and the agent reports as the AUTHORITATIVE
//     loaded_models telemetry field (design spec §7: "the flat loaded_models
//     list carries only truly loaded models"). The gateway then routes fresh
//     requests to a process it has just been told to shut down.
//   - succeedPending hands queued waiters that same dying process's endpoint.
//   - and it does not end when the process does: onProcExited's intentional
//     branch only advances Draining->Stopped, so a spec left in StateRunning
//     stays StateRunning with proc == nil after the exit. Nothing self-heals
//     it -- scanIdle skips proc == nil, and handleEnsure starts a fresh
//     generation without correcting the state -- so /running and
//     loaded_models keep advertising a model that is not loaded until the
//     next request for it happens to arrive.
//
// force_stopped (not removal) is the vehicle: a removed spec gets deleted on
// exit, which would mask the persistent half of the bug.
func TestManagerLateHealthResultDoesNotResurrectADrainingSpec(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	setKillGrace(t, 2*time.Second) // wide enough that the child is still serving when health goes green
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true // starts on Apply, no request needed
	spec.Args = stubArgsStubborn(400 * time.Millisecond)
	spec.StartupTimeoutSeconds = 5
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 3*time.Second, "spec-a is Starting", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStarting
	})
	waitUntilChildIsServing(t, m, "spec-a")

	forced := spec
	forced.AdminState = "force_stopped"
	m.Apply(Config{Specs: []Spec{forced}})

	waitUntil(t, 2*time.Second, "spec-a is Draining", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateDraining
	})

	// The child ignores SIGTERM and answers /health at ~400ms, so the late
	// cmdStartResult{ok:true} arrives here, well inside the drain window.
	// Poll across it: the spec must never be advertised as loaded, and must
	// never report StateRunning.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, name := range m.LoadedModels() {
			if name == "model-a" {
				t.Fatalf("LoadedModels() advertised model-a while its spec was force_stopped and draining -- BUG: handleStartResult's unconditional setState(StateRunning) overwrites beginDrain's StateDraining, so the gateway routes to a process the agent is shutting down")
			}
		}
		if st := statusFor(m, "spec-a"); st != nil && st.State == StateRunning {
			t.Fatalf("Status()[spec-a].State = running while force_stopped and draining -- BUG: a late health result resurrects a deliberately drained generation")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// And after SIGKILL actually ends it: a force_stopped spec must rest in a
	// stopped-shaped state with no process, never in StateRunning.
	waitUntil(t, 4*time.Second, "spec-a's process is gone", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.PID == 0
	})
	st := statusFor(m, "spec-a")
	if st.State == StateRunning {
		t.Fatalf("Status()[spec-a] = %+v after the process exited -- BUG: the spec is stuck in StateRunning with no process, so /running and the authoritative loaded_models telemetry keep advertising a model that is not loaded", st)
	}
	for _, name := range m.LoadedModels() {
		if name == "model-a" {
			t.Fatalf("LoadedModels() still advertises model-a after its process exited (state = %v)", st.State)
		}
	}
}

// TestManagerNeverReportsBackoffWhileItsProcessIsStillAlive is B6's first
// item: handleStartResult's start-timeout path called enterBackoff while
// st.proc was still non-nil (terminateNow only SIGTERMs and schedules the
// SIGKILL escalation; the exit is reported later).
//
// Two consequences, neither cosmetic now that the portal has a live status
// table:
//
//   - the reported state contradicts the reported PID: "backoff" (design spec
//     §7: crash-loop WAIT) or, once the backoff elapses, "stopped", for a spec
//     whose process is still running and still holding its VRAM;
//   - the retry is silently dropped. handleBackoffFire clears the timer, sets
//     StateStopped and calls admitAndStart, which returns immediately on
//     st.proc != nil. Whenever the backoff delay is shorter than the child's
//     time-to-die (the first two failures, at backoffBase and 2*backoffBase,
//     against any child that does not die instantly on SIGTERM), the
//     escalating backoff is defeated: the actual restart happens whenever the
//     process finally exits instead.
//
// The invariant asserted: StateBackoff and StateStopped both mean "nothing of
// this spec is running", so neither may ever be reported together with a live
// PID.
func TestManagerNeverReportsBackoffWhileItsProcessIsStillAlive(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	setKillGrace(t, 1500*time.Millisecond) // the observation window
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	// Deliberately NOT pinned: a pinned spec is restarted after its backoff
	// with a fresh pid, so "the timed-out generation is gone" would never be
	// observable as PID == 0 and this test could not tell the window it is
	// about from a restart.
	spec.Args = stubArgsStubborn(30 * time.Second) // health never arrives -> start timeout
	spec.StartupTimeoutSeconds = 1
	spec.AdmissionWaitTimeoutSeconds = 0 // wait on ctx only; the start timeout is what must resolve this
	m.Apply(Config{Specs: []Spec{spec}})

	// One request triggers the start and then reports the start timeout.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, release, _ := m.EnsureRunning(ctx, "model-a")
		if release != nil {
			release()
		}
	}()
	waitUntilChildIsServing(t, m, "spec-a")

	var violations []string
	sawFailure, sawProcGone := false, false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := statusFor(m, "spec-a")
		if st != nil {
			if st.LastError != nil {
				sawFailure = true
			}
			if st.PID != 0 && (st.State == StateBackoff || st.State == StateStopped) {
				violations = append(violations, fmt.Sprintf("state=%s pid=%d", st.State, st.PID))
			}
			if sawFailure && st.PID == 0 {
				sawProcGone = true
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !sawFailure {
		t.Fatal("never observed the start timeout being recorded; the test did not reach the window it is about")
	}
	if !sawProcGone {
		t.Fatal("the timed-out generation never went away; the test did not complete the window it is about")
	}
	if len(violations) > 0 {
		t.Fatalf("observed %d snapshot(s) reporting a resting state together with a LIVE pid (first: %s) -- BUG: handleStartResult's start-timeout path enters backoff while st.proc is still non-nil, so the portal shows %q for a process that is still running and the backoff retry is dropped by admitAndStart's st.proc != nil guard", len(violations), violations[0], violations[0])
	}
}

// TestManagerAdmissionWaitDoesNotFireForARequestQueuedDuringStartup is B6's
// second item, re-derived. It was recorded as a "nanosecond-scale Stop()
// race" in I3's timer cancellation -- cancelTimer losing to a timer callback
// that then fails the waiter with ErrAdmissionBlocked despite the process
// having started. That race is real but astronomically narrow.
//
// Re-deriving it exposed a MUCH wider instance of the identical defect, with
// no race at all: I3 cancels the admission-wait timers of the waiters that
// exist AT startProcess TIME. Every request that arrives AFTER the spec
// entered StateStarting gets a fresh admission-wait timer from handleEnsure
// (state is Starting, not Running, so it queues), and nothing ever cancels
// that one. So the SECOND and later concurrent requests for a cold model
// whose load outlasts admission_wait_timeout_seconds get exactly the
// misleading ErrAdmissionBlocked that I3 exists to prevent -- deterministic,
// on ordinary traffic, not a nanosecond window.
//
// The design-spec meaning is the same in both cases: admission_wait_timeout
// bounds "how long a request may queue when blocked by busy/pinned
// processes" (§4.1). Once THIS spec's own process exists, the request is not
// blocked by anything -- it is waiting on startup, which
// startup_timeout_seconds already bounds.
func TestManagerAdmissionWaitDoesNotFireForARequestQueuedDuringStartup(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(2*time.Second, 0, 0, "") // healthy at ~2s
	spec.StartupTimeoutSeconds = 5
	spec.AdmissionWaitTimeoutSeconds = 1 // shorter than the time-to-healthy
	m.Apply(Config{Specs: []Spec{spec}})

	// Request A triggers the start; I3 cancels ITS timer.
	firstDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_, release, err := m.EnsureRunning(ctx, "model-a")
		if release != nil {
			release()
		}
		firstDone <- err
	}()

	waitUntil(t, 3*time.Second, "spec-a is Starting", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStarting
	})

	// Request B arrives with the process ALREADY starting: handleEnsure gives
	// it a brand new admission-wait timer that startProcess has long since
	// stopped being able to cancel.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	start := time.Now()
	endpoint, release, err := m.EnsureRunning(ctx, "model-a")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("second EnsureRunning (issued while spec-a was already Starting) = %v after %s -- BUG: the admission-wait timer of a request queued DURING startup is never cancelled, so it fires ErrAdmissionBlocked for a model that was about to become healthy. I3 only covers the waiters that existed when startProcess ran.", err, elapsed)
	}
	release()
	if endpoint == "" {
		t.Fatal("second EnsureRunning returned an empty endpoint")
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("first EnsureRunning = %v, want nil", err)
	}
}

// TestManagerCloseDoesNotWaitOutACrashBackoff is NOT one of B6's three
// items; it surfaced while re-deriving them and is the same shape.
//
// enterBackoff schedules its retry timer through Manager.scheduleAfter, which
// registers it in m.wg -- and Close() ends with m.wg.Wait(). handleClose
// cancels the backoff timers that exist when it runs, but nothing stops a NEW
// one from being scheduled afterwards, so a backoff entered during shutdown
// makes Close block for the whole backoff delay (up to backoffCap, 60s by
// default) with nothing left to retry.
//
// Reached deterministically: a Running spec with a request still in flight
// drains on Close via the drainGrace path, which does NOT set intentionalStop
// (only terminateNow does, and that has not run yet). The scripted crash
// then lands as a NON-intentional exit -> StateCrashed -> enterBackoff, after
// closing is already true.
func TestManagerCloseDoesNotWaitOutACrashBackoff(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origDrain, origBase, origCap := drainGrace, backoffBase, backoffCap
	drainGrace = 3 * time.Second  // long enough that the scripted crash lands first
	backoffBase = 4 * time.Second // an observable hang if Close waits it out
	backoffCap = 8 * time.Second
	t.Cleanup(func() { drainGrace, backoffBase, backoffCap = origDrain, origBase, origCap })

	m := NewManager(ManagerOptions{Policy: allowlistPolicy(), Getenv: func(string) string { return "" }})
	closed := false
	defer func() {
		if !closed {
			m.Close()
		}
	}()

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 700*time.Millisecond, 9, "") // healthy at once, crashes at ~700ms
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := m.EnsureRunning(ctx, "model-a"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	// Deliberately NOT released: InFlight stays 1, so Close's beginDrain waits
	// out drainGrace instead of terminating immediately -- and therefore never
	// marks intentionalStop before the scripted crash arrives.

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		m.Close()
		done <- time.Since(start)
	}()

	select {
	case took := <-done:
		closed = true
		if took > 3*time.Second {
			t.Fatalf("Close() took %s -- BUG: a crash-backoff entered while closing schedules a timer through m.wg, and Close's wg.Wait() then blocks for the whole backoff delay (backoffCap is 60s by default) with nothing left to retry", took)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close() has blocked for over 3s -- BUG: a crash-backoff entered while closing schedules a retry timer through m.wg, and Close's wg.Wait() waits it out")
	}
}

// ---------------------------------------------------------------------------
// Two regressions of the B6 fix below: in both cases the fix reached past the
// window its rationale actually covered.
// ---------------------------------------------------------------------------

// TestManagerAdmissionWaitStillBoundsARequestQueuedWhileDraining: an earlier
// handleWaiterTimeout B6 guard was st.proc != nil, but
// the rule it expresses -- "the request is no longer waiting for a SLOT, it is
// waiting on a startup that has its own bound" -- only holds while the state
// is StateStarting. StateDraining ALSO has st.proc != nil, and there no bound
// applies at all:
//
//   - the admission-wait timer is discarded here, and scheduleAfter is
//     one-shot: nothing re-arms it, so that request never gets an
//     admission-wait answer again;
//   - startup_timeout_seconds cannot substitute, because handleStartResult
//     returns early for a draining generation (its own B6 fix #1) and
//     pollHealth returns silently on <-proc.exited for a killed one -- so
//     failPending(ErrStartTimeout) can never fire in this window either.
//
// The request therefore hangs to its caller's HTTP context instead of getting
// a bounded 503, which is exactly what admission_wait_timeout_seconds is for
// (design spec §4.1: it bounds "how long a request may queue when blocked by
// busy/pinned processes" -- a dying process is the busiest kind).
//
// Vehicle: an idle-unload drain of a child that ignores SIGTERM, so the
// SIGTERM->SIGKILL window (killGrace) is a real, controllable observation
// window rather than the microseconds a cooperative child leaves. Eviction
// produces the identical state via a second spec; the idle path needs only
// one, so nothing about the second spec's admission can be mistaken for the
// bound under test.
func TestManagerAdmissionWaitStillBoundsARequestQueuedWhileDraining(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	setKillGrace(t, 3*time.Second) // the drain window this test observes
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgsStubborn(0) // healthy at once, then ignores SIGTERM
	spec.IdleTimeoutSeconds = 1     // the drain vehicle
	spec.AdmissionWaitTimeoutSeconds = 1
	m.Apply(Config{Specs: []Spec{spec}})

	// This request both starts the child and proves it is serving: the manager
	// only reports success once a health probe returned 2xx, which the child's
	// own HTTP server answers strictly AFTER stubchild's main() has installed
	// its SIGTERM disposition. So the drain below cannot degenerate into
	// "SIGTERM's default action killed it instantly", which is what would make
	// this test vacuous (see waitUntilChildIsServing's doc comment).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("first EnsureRunning: %v", err)
	}
	release() // idle from here: scanIdle drains it one second later

	waitUntil(t, 4*time.Second, "spec-a is Draining with its child still alive", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateDraining && st.PID != 0
	})

	// The request under test. handleEnsure sees StateDraining (not the
	// StateRunning fast path), so it queues with a FRESH admission-wait timer
	// -- the one whose expiry must still be honoured.
	reqCtx, reqCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer reqCancel()
	start := time.Now()
	_, lateRelease, err := m.EnsureRunning(reqCtx, "model-a")
	elapsed := time.Since(start)
	if lateRelease != nil {
		lateRelease()
	}
	if !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning issued while spec-a was Draining = %v after %s, want ErrAdmissionBlocked at ~1s (admission_wait_timeout_seconds) -- BUG: handleWaiterTimeout's st.proc != nil guard also covers StateDraining, where NEITHER bound applies (handleStartResult returns early for a draining generation, so failPending(ErrStartTimeout) can never fire), so the request runs to its HTTP context instead of getting a bounded 503", err, elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("EnsureRunning returned ErrAdmissionBlocked after %s, want ~1s (the configured admission_wait_timeout_seconds) -- the bound fired for some other reason than its own timer", elapsed)
	}
}

// setBackoffWindow overrides backoffBase/backoffCap AFTER shrinkTimings (whose
// t.Cleanup restores the originals) and BEFORE the Manager is created, per
// shrinkTimings' documented ordering rule -- the setKillGrace pattern, for the
// two vars a test needs to WIDEN rather than shrink: shrinkTimings' 60ms base
// is far too short to observe a backoff state at all.
func setBackoffWindow(t *testing.T, d time.Duration) {
	t.Helper()
	origBase, origCap := backoffBase, backoffCap
	backoffBase, backoffCap = d, d
	t.Cleanup(func() { backoffBase, backoffCap = origBase, origCap })
}

// TestManagerRestsAtStoppedAfterAForceStopWithADeferredBackoff is fix round
// 1's M3, and it belongs to
// TestManagerNeverReportsBackoffWhileItsProcessIsStillAlive's family: the same
// invariant (a resting status must not contradict what the manager actually
// did), in a different interleaving.
//
// B6's fix #2 deferred a backoff entered while the process was still alive to
// onProcExited -- correctly, so the delay bounds the interval between
// ATTEMPTS. But it put that deferred branch AHEAD of the Draining->Stopped
// normalization, so it also claims the exits that were not failures at all.
// After an operator force-stops a spec whose start had timed out, the portal's
// live status table shows "backoff" -- design spec §7's crash-loop WAIT --
// for up to backoffCap (60s with production defaults) on a spec the operator
// explicitly stopped, and the wait is a fiction on top of being a
// contradiction: when the timer fires, handleBackoffFire's admitAndStart
// refuses to start a force_stopped spec, so no retry was ever coming.
//
// Pinned only to start the spec without a request goroutine; unlike the
// sibling test above, a restart cannot confuse this one, because
// admitAndStart never starts a force_stopped spec.
func TestManagerRestsAtStoppedAfterAForceStopWithADeferredBackoff(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	setKillGrace(t, 2*time.Second)     // the window in which the force-stop lands
	setBackoffWindow(t, 3*time.Second) // long enough for a wrong "backoff" to be observable
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	spec.Args = stubArgsStubborn(30 * time.Second) // health never arrives -> start timeout
	spec.StartupTimeoutSeconds = 1
	spec.AdmissionWaitTimeoutSeconds = 0
	m.Apply(Config{Specs: []Spec{spec}})
	waitUntilChildIsServing(t, m, "spec-a")

	// The start timeout: recordFailure, terminateNow (the child ignores
	// SIGTERM, so it lives until killGrace elapses) and a backoff DEFERRED
	// because st.proc is still non-nil.
	waitUntil(t, 4*time.Second, "spec-a's start timeout is recorded", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.LastError != nil
	})

	// The operator stops it, while that deferred backoff is still pending.
	forced := spec
	forced.AdminState = "force_stopped"
	m.Apply(Config{Specs: []Spec{forced}})
	waitUntil(t, 2*time.Second, "spec-a is Draining after the force-stop", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateDraining
	})

	// SIGKILL ends it. Status() is answered on the owner goroutine, the same
	// goroutine that runs onProcExited, so the first snapshot with no PID
	// already carries the final post-exit state -- there is no intermediate
	// value to race with.
	waitUntil(t, 4*time.Second, "spec-a's process is gone", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.PID == 0
	})
	if st := statusFor(m, "spec-a"); st.State != StateStopped {
		t.Fatalf("Status()[spec-a].State = %v right after the force-stopped spec's process exited, want %v -- BUG: onProcExited's deferred-backoff branch precedes the Draining->Stopped normalization, so the portal reports a crash-loop wait for up to backoffCap on a spec the OPERATOR stopped, and no retry is coming (admitAndStart refuses a force_stopped spec)", st.State, StateStopped)
	}
}

// TestManagerDeletesARemovedSpecWhoseChildDiesUnintentionally is fix round 1's
// M7, and it is PRE-EXISTING (not a defect of this batch). onProcExited reads
// st.removed but only acts on it inside the wasIntentional branch, so a spec
// deleted from the config whose child then dies on its own -- rather than
// being signalled -- is never dropped from o.specs.
//
// Reached without any exotic timing, the same interleaving
// TestManagerCloseDoesNotWaitOutACrashBackoff uses: a removal while a request
// is in flight drains via the drainGrace path, which does NOT set
// intentionalStop (only terminateNow does, and it has not run yet), so a child
// that crashes in that window lands as a NON-intentional exit.
//
// The spec then keeps appearing in Status() and enters a crash-loop backoff --
// and if it was pinned, handleBackoffFire restarts a model process for a spec
// the operator deleted. It self-heals on the NEXT Apply (the removal loop
// deletes it once st.proc is nil), so the damage is bounded by the config poll
// interval; this test therefore issues no second Apply.
func TestManagerDeletesARemovedSpecWhoseChildDiesUnintentionally(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	origDrain := drainGrace
	drainGrace = 3 * time.Second // long enough that the scripted crash lands first
	t.Cleanup(func() { drainGrace = origDrain })
	m := newTestManager(t, allowlistPolicy())

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 500*time.Millisecond, 9, "") // healthy at once, crashes at ~500ms
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := m.EnsureRunning(ctx, "model-a"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	// Deliberately NOT released: InFlight stays 1, so the removal below drains
	// via drainGrace and never marks intentionalStop before the crash.

	m.Apply(Config{}) // spec-a is gone from the config
	waitUntil(t, 2*time.Second, "spec-a is Draining after its removal", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateDraining
	})

	waitUntil(t, 3*time.Second, "spec-a is gone from Status() after its child crashed mid-drain -- BUG: onProcExited only honours st.removed on the intentional branch, so a removed spec whose child dies on its own is never deleted; it keeps being reported and enters a crash-loop backoff (and a pinned one is restarted) until the next Apply happens to clean it up", func() bool {
		return statusFor(m, "spec-a") == nil
	})
}

// ---------------------------------------------------------------------------
// Fix round 2.
// ---------------------------------------------------------------------------

// TestManagerHealthyGenerationDrainedAfterItsOwnExitIsStillACrash is fix round
// 2's G1: the test the round-1 M6 fix was landed WITHOUT, on the argument that
// the interleaving it guards is unreachable. It is reachable, and this is the
// interleaving.
//
// The claim was that a discarded ok start result implies beginDrain terminated
// the generation at once and therefore set intentionalStop, so onProcExited
// never reads wasHealthy. terminateNow breaks it: its already-exited early
// return (M2, part 1 -- do not signal a PID the OS may have recycled) returns
// WITHOUT setting intentionalStop. So a generation whose child is already gone
// when the drain command finally runs lands on the NON-intentional branch,
// which classifies by proc.everHealthy.
//
// FIFO orders the command queue, not wall-clock events. m.cmds is unbuffered,
// so anything that stalls the owner parks every event behind it -- and
// buildSnapshot's measurer call sits INSIDE admitAndStart, ahead of the same
// call's Evict/beginDrain, so one command can stall, let the child become
// healthy AND die, and only then drain it. In production the stall is any slow
// measurer (nvidia-smi), a concurrent exec, or a long applyConfig; the child
// needs only to answer /health and then die, e.g. an OOM after load.
//
// Without the line the spec is reported as start_failed ("exited before
// becoming healthy") for a generation that demonstrably passed a health probe,
// and its queued request is failed with ErrStartFailed -- a 503 -- instead of
// surviving the backoff and succeeding on the restart. That is the exact
// inversion I4 exists to prevent
// (TestManagerCrashDuringDrainIsClassifiedAsCrashNotStartFailure is the same
// invariant reached through the drainGrace path instead).
//
// Vehicle: two matrix-incompatible specs, so admitting B evicts an idle A
// (Admit rule 1) from inside the very admitAndStart the measurer stalls.
func TestManagerHealthyGenerationDrainedAfterItsOwnExitIsStillACrash(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	// Wide enough that the post-exit classification is observable: with
	// shrinkTimings' 60ms base, the retry would clear st.lastError (the ok
	// branch of handleStartResult) before any assertion could read it.
	setBackoffWindow(t, 1500*time.Millisecond)
	m := newTestManager(t, allowlistPolicy())

	specA := baseSpec("spec-a", "model-a")
	// Healthy at ~250ms, exits on its own at ~700ms. The 450ms gap is what
	// orders the two parked events: the manager's own health poll runs on a
	// 20ms cadence (shrinkTimings), so its ok result is provably posted --
	// and parked -- well before the child dies and proc.exited closes.
	specA.Args = stubArgs(250*time.Millisecond, 700*time.Millisecond, 9, "")
	specB := baseSpec("spec-b", "model-b")
	// No coresident pair -> A and B are matrix-incompatible.
	m.Apply(Config{Specs: []Spec{specA, specB}})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Request model-a: starts the child and leaves the request QUEUED. spec-a
	// is Starting, not Running, so nothing increments InFlight -- which is
	// what keeps spec-a evictable when B's admission arrives.
	aResult := make(chan error, 1)
	go func() {
		_, _, err := m.EnsureRunning(ctx, "model-a")
		aResult <- err
	}()
	waitUntil(t, 3*time.Second, "spec-a's child is Starting", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStarting && st.Port != 0
	})
	endpointA := endpointFor(statusFor(m, "spec-a").Port)

	// Stall the owner inside admitAndStart. Installed only now: the measurer
	// is an atomic swap needing no owner round-trip, and buildSnapshot is
	// reached ONLY from admitAndStart -- whose st.proc != nil / wantUp early
	// returns precede it -- so the first call is B's admission below.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseOwner := func() { releaseOnce.Do(func() { close(release) }) }
	// Registered AFTER newTestManager's t.Cleanup(m.Close): cleanups run LIFO,
	// so a t.Fatal anywhere below still frees the owner before Close waits on
	// it. Without this, one failing assertion would hang the test binary.
	t.Cleanup(releaseOwner)
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		enteredOnce.Do(func() { close(entered) })
		<-release
		return nil
	})

	bResult := make(chan error, 1)
	go func() {
		_, releaseB, err := m.EnsureRunning(ctx, "model-b")
		if releaseB != nil {
			// Idle at once, so spec-a's own retry can evict B straight back.
			releaseB()
		}
		bResult <- err
	}()
	<-entered

	// The owner is now stalled mid-admission. Watch spec-a's child directly --
	// Status() is answered ON the owner goroutine and would block here.
	waitUntil(t, 3*time.Second, "spec-a's child is answering /health (its ok start result is parked)", func() bool {
		return httpGetOK(endpointA, "/health")
	})
	waitUntil(t, 3*time.Second, "spec-a's child has exited (proc.exited is closed, its exit report parked behind the ok result)", func() bool {
		return !httpGetOK(endpointA, "/health")
	})
	releaseOwner()

	// Now: Admit evicts spec-a -> beginDrain -> terminateNow returns early on
	// the closed proc.exited without setting intentionalStop -> the parked ok
	// result is discarded for a draining spec -> the parked exit is classified.
	waitUntil(t, 4*time.Second, "spec-a's exit is classified", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.LastError != nil
	})
	st := statusFor(m, "spec-a")
	if st.LastError.ExitCode != 9 {
		t.Fatalf("Status()[spec-a].LastError = %+v, want ExitCode=9 (the scripted crash) -- the observed exit is not the one this test set up", st.LastError)
	}
	if !strings.Contains(st.LastError.Message, "unexpectedly") {
		t.Fatalf("Status()[spec-a].LastError.Message = %q, want it to report a crash -- BUG G1/M6: the ok start result is discarded for a draining generation WITHOUT first recording proc.everHealthy, so a child that passed a health probe and then died is reported as never having become healthy", st.LastError.Message)
	}
	if st.State != StateCrashed && st.State != StateBackoff {
		t.Errorf("Status()[spec-a].State = %v, want crashed (or backoff, immediately after), not start_failed", st.State)
	}

	// Sanity, true in either tree: the eviction this interleaving is built on
	// actually completed and B was admitted once A's process was gone.
	select {
	case err := <-bResult:
		if err != nil {
			t.Fatalf("EnsureRunning(model-b) = %v, want it admitted once the eviction completed -- the drain this test relies on did not happen", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("EnsureRunning(model-b) never resolved -- the eviction this test relies on did not happen")
	}

	// The user-visible half: the queued request must survive the backoff and
	// be answered by the restart, not failed with a 503 by failPending on the
	// start_failed branch.
	select {
	case err := <-aResult:
		if errors.Is(err, ErrStartFailed) {
			t.Fatalf("EnsureRunning(model-a) = %v -- BUG G1/M6: the misclassification routes the queued request through failPending(ErrStartFailed), so a request whose model was healthy seconds ago gets a 503 instead of the restart", err)
		}
	case <-time.After(4 * time.Second):
		// Still queued is also correct: the point is that it was not failed.
	}
}

// TestManagerCloseDoesNotWaitOutTheBackoffOfADeletedSpec is fix round 2's G2,
// and it is PRE-EXISTING (not a defect of this batch). It is
// TestManagerCloseDoesNotWaitOutACrashBackoff's sibling, one door further
// along: a backoff timer must never outlive its spec, and there are two ways
// for a spec to stop existing.
//
// enterBackoff's closing guard covers the first (the agent is shutting down).
// The second is the operator deleting the spec: applyConfig's removal loop
// drops a spec with proc == nil straight out of o.specs, and handleClose only
// cancels the backoff timers of specs still IN o.specs. The orphaned timer is
// registered in m.wg, which Close() ends by waiting on -- so deleting a
// crash-looping spec in the portal and then stopping the agent makes shutdown
// hang for the rest of the backoff delay (up to backoffCap, 60s with
// production defaults) with nothing left to retry.
func TestManagerCloseDoesNotWaitOutTheBackoffOfADeletedSpec(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	setBackoffWindow(t, 4*time.Second) // an observable hang if Close waits it out

	// Not newTestManager: this test measures Close() itself, so it owns when
	// Close runs (and the defer below runs before shrinkTimings' restore).
	m := NewManager(ManagerOptions{Policy: allowlistPolicy(), Getenv: func(string) string { return "" }})
	closed := false
	defer func() {
		if !closed {
			m.Close()
		}
	}()

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 150*time.Millisecond, 9, "") // healthy at once, crashes at ~150ms
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	release() // InFlight back to zero, so the crash is the only event left

	waitUntil(t, 4*time.Second, "spec-a is waiting out its crash-backoff", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateBackoff
	})

	m.Apply(Config{}) // the operator deletes the crash-looping spec
	waitUntil(t, 2*time.Second, "spec-a is gone from Status()", func() bool {
		return statusFor(m, "spec-a") == nil
	})

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		m.Close()
		done <- time.Since(start)
	}()

	select {
	case took := <-done:
		closed = true
		if took > 2*time.Second {
			t.Fatalf("Close() took %s -- BUG: applyConfig's removal loop deletes a spec without cancelling its backoff timer, and handleClose can no longer reach that timer, so Close's wg.Wait() waits out the whole remaining delay (backoffCap, 60s by default) for a spec that no longer exists", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() has blocked for over 2s -- BUG: applyConfig's removal loop deletes a spec without cancelling its backoff timer, and handleClose only cancels the timers of specs still in o.specs, so Close's wg.Wait() waits out the whole remaining delay for a spec that no longer exists")
	}
}

// execCounter counts the manager's own "runtime: process starting" records,
// one per SUCCESSFUL fork+exec (startProcess logs it immediately after
// cmd.Start() returns, with the child's real pid).
//
// The stub child's own -invocation-log cannot be used for this measurement,
// and the reason is worth recording: under the C3 storm each child is
// SIGTERMed within microseconds of exec -- before the Go runtime finishes
// starting it, let alone reaches the log write -- so the log stays EMPTY
// while thousands of processes are being forked. A count that reads 0 during
// the exact failure it exists to detect is worse than no count at all. The
// manager's own log line is emitted on the parent side, after a fork that
// really happened, and cannot be lost that way.
type execCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func newExecCounter(t *testing.T) *execCounter {
	t.Helper()
	c := &execCounter{n: map[string]int{}}
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func (c *execCounter) Enabled(context.Context, slog.Level) bool { return true }

func (c *execCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "runtime: process starting" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "spec" {
			return true
		}
		c.mu.Lock()
		c.n[a.Value.String()]++
		c.mu.Unlock()
		return false
	})
	return nil
}

func (c *execCounter) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *execCounter) WithGroup(string) slog.Handler      { return c }

func (c *execCounter) count(specID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[specID]
}

// TestConcurrentAdmissionUnderPressureDoesNotForkExecStorm is C3's covering
// test, in the exact shape the defect needs and the branch's own e2e
// scenarios could not produce: two requests for DIFFERENT models, CONCURRENT
// (scenarios 5 and 6 issue theirs sequentially), under admission pressure.
//
// At 86a287b this loops with no delay anywhere in it -- A execs, B evicts A
// while A is still loading, A's own still-queued waiter re-execs it, that
// same wake reaches B, repeat -- measured at over a thousand execs per
// second with NEITHER request ever completing. The exec count comes from the
// stub child's own invocation log, so it counts real fork+execs, not the
// manager's bookkeeping.
//
// Both pressure shapes are covered because they reach the eviction through
// different Admit rules (rule 2's process limit and rule 3's VRAM
// arithmetic), and both were reproduced independently.
func TestConcurrentAdmissionUnderPressureDoesNotForkExecStorm(t *testing.T) {
	skipOnWindows(t)

	for _, tc := range []struct {
		name string
		cfg  func(specA, specB Spec) Config
	}{
		{
			name: "process limit",
			cfg: func(specA, specB Spec) Config {
				return Config{MaxProcesses: 1, Specs: []Spec{specA, specB}}
			},
		},
		{
			name: "gpu budget",
			cfg: func(specA, specB Spec) Config {
				specA.GPUs = []SpecGPU{{Index: 0, VRAMMB: 700}}
				specB.GPUs = []SpecGPU{{Index: 0, VRAMMB: 700}}
				return Config{
					GPUBudgets: []GPUBudget{{Index: 0, BudgetMB: 1000}},
					Specs:      []Spec{specA, specB},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shrinkTimings(t)
			execs := newExecCounter(t)

			specA := baseSpec("spec-a", "model-a")
			specB := baseSpec("spec-b", "model-b")
			// A load slow enough that the second request lands while the
			// first spec is still Starting -- the whole precondition of the
			// defect. Anything from a few hundred milliseconds up behaves
			// identically; a real model load is tens of seconds.
			specA.Args = stubArgs(300*time.Millisecond, 0, 0, "")
			specB.Args = stubArgs(300*time.Millisecond, 0, 0, "")
			specA.AdmissionWaitTimeoutSeconds = 10
			specB.AdmissionWaitTimeoutSeconds = 10

			m := newTestManager(t, allowlistPolicy())
			m.Apply(tc.cfg(specA, specB))

			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()

			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, model := range []string{"model-a", "model-b"} {
				wg.Add(1)
				go func(i int, model string) {
					defer wg.Done()
					endpoint, release, err := m.EnsureRunning(ctx, model)
					if err != nil {
						errs[i] = err
						return
					}
					// Release immediately: the point is that each request
					// gets served, not that it holds the slot.
					_ = endpoint
					release()
				}(i, model)
			}
			// The second request must land while the first spec is loading.
			// Both goroutines start together above; the manager serializes
			// them on its owner loop, so no extra synchronization is needed.
			wg.Wait()

			// The exec count is asserted FIRST, deliberately: under the
			// defect neither request is ever served, and a "not served"
			// failure would hide the number that actually names the bug.
			execsA, execsB := execs.count("spec-a"), execs.count("spec-b")
			// Two concurrent requests need two model loads. One retry per
			// spec is generous headroom for a genuine eviction-then-restart;
			// the defect produced four figures.
			const maxExecs = 4
			if execsA+execsB > maxExecs {
				t.Fatalf("fork-exec storm: spec-a exec'd %d time(s), spec-b %d time(s) (%d total, want <= %d) -- an evicted-while-loading spec is re-execing immediately",
					execsA, execsB, execsA+execsB, maxExecs)
			}
			for i, model := range []string{"model-a", "model-b"} {
				if errs[i] != nil {
					t.Fatalf("EnsureRunning(%s) = %v, want it to be served (spec-a exec'd %d time(s), spec-b %d)", model, errs[i], execsA, execsB)
				}
			}
			if execsA == 0 || execsB == 0 {
				t.Fatalf("spec-a exec'd %d time(s), spec-b %d -- both requests must actually be served", execsA, execsB)
			}
		})
	}
}

// TestManagerClearsMeasuredVRAMWhenTheProcessExits is F2. st.measuredVRAM
// describes ONE process; onProcExited used to leave it in place, so a spec the
// operator had force-stopped kept reporting the exited process's measurement
// in every Status(), the agent kept attaching `gpus` to every telemetry
// sample, and the gateway's write-back kept issuing the SAME unconditional
// UPDATE once per second per (spec, gpu) forever -- WAL growth on SQLite and
// dead-tuple churn on Postgres for a table with a dozen rows, on a server
// doing nothing at all.
//
// The vehicle populates the measurement THE WAY THE UNFIXED TREE CAN: a second
// spec's admission builds a snapshot whose pid list contains the first spec's
// live child. That keeps this test red for the F2 reason (a stale measurement
// survives the process) rather than for the F1 reason.
func TestManagerClearsMeasuredVRAMWhenTheProcessExits(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		out := make(map[int]map[GPUKey]int, len(pids))
		for _, p := range pids {
			out[p] = map[GPUKey]int{{Index: 0}: 7777}
		}
		return out
	})

	specA := baseSpec("spec-a", "model-a")
	specA.Pinned = true
	specA.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	specB := baseSpec("spec-b", "model-b")
	specB.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	// Co-resident, so admitting B neither evicts A nor waits on it: B's
	// admission is here only to build a snapshot that names A's live pid.
	cfg := Config{Specs: []Spec{specA, specB}, Coresident: [][2]string{{"spec-a", "spec-b"}}, ETag: "v1"}
	m.Apply(cfg)

	waitUntil(t, 5*time.Second, "spec-a is running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, releaseB, err := m.EnsureRunning(ctx, "model-b")
	if err != nil {
		t.Fatalf("EnsureRunning(model-b): %v", err)
	}
	releaseB()

	waitUntil(t, 5*time.Second, "spec-a carries a measurement", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && len(st.MeasuredVRAM) > 0
	})

	// Now stop spec-a. force_stopped rather than a crash so the stop is
	// unambiguous and nothing restarts it (applyConfig checks force_stopped
	// ahead of the pinned restart).
	stopped := specA
	stopped.AdminState = "force_stopped"
	m.Apply(Config{Specs: []Spec{stopped, specB}, Coresident: cfg.Coresident, ETag: "v2"})

	waitUntil(t, 5*time.Second, "spec-a's process is gone", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.PID == 0 && st.State != StateRunning && st.State != StateDraining
	})

	st := statusFor(m, "spec-a")
	if len(st.MeasuredVRAM) != 0 {
		t.Fatalf("Status()[spec-a].MeasuredVRAM = %v after the process exited (state %v, pid %d), want empty -- BUG F2: a dead process's measurement is still reported, so the agent keeps attaching gpus to every telemetry sample and the gateway rewrites the same value once per second forever", st.MeasuredVRAM, st.State, st.PID)
	}
}

// TestManagerMeasuresARunningSpecWithoutAFurtherAdmission is the headline F1
// case, and it is deliberately the SIMPLEST possible server: exactly one
// managed spec, started once, never asked for again.
//
// Before the fix the only caller of the installed measurer was buildSnapshot,
// reached only from admitAndStart, and its pid list is built from the specs
// that ALREADY have a live process -- so the one admission this server ever
// performs calls the measurer with a ZERO-LENGTH pid list (the spec being
// admitted has not been exec'd yet) and nothing calls it again. Every
// downstream consumer then reads an empty measurement forever:
// Status.MeasuredVRAM stays nil, the telemetry sample omits `gpus`, the
// gateway's write-back never runs, `vram_measured_mb` stays 0, and the
// measured-wins-over-estimate rule never fires -- which is exactly why an
// operator who leaves `vram_estimate_mb` at 0, as the documentation invites,
// stays in the unknown-demand class forever and can never become co-resident.
//
// The pid assertion is the crux: it is not enough that SOME measurement
// arrives, it must be a measurement OF THIS SPEC'S OWN CHILD.
func TestManagerMeasuresARunningSpecWithoutAFurtherAdmission(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	// Never blocks: this test is about whether the measurer is ASKED about a
	// live child at all, not about what that costs.
	var measuredPIDs sync.Map // pid -> struct{}
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		out := make(map[int]map[GPUKey]int, len(pids))
		for _, p := range pids {
			measuredPIDs.Store(p, struct{}{})
			out[p] = map[GPUKey]int{{Index: 0}: 4242}
		}
		return out
	})

	spec := baseSpec("spec-a", "model-a")
	// Pinned: Apply alone starts it, so this server performs exactly ONE
	// admission in its whole life and no request ever arrives afterwards.
	spec.Pinned = true
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "spec-a is running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	waitUntil(t, 5*time.Second, "spec-a reports a measurement -- BUG F1: the measurer is only ever consulted from admitAndStart, whose pid list cannot contain the spec being admitted, so a spec that is merely RUNNING is never measured and vram_measured_mb stays 0 forever", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && len(st.MeasuredVRAM) > 0
	})

	st := statusFor(m, "spec-a")
	if st.PID == 0 {
		t.Fatalf("Status()[spec-a].PID = 0 with state %v -- the test's own premise (a live child) does not hold", st.State)
	}
	if _, ok := measuredPIDs.Load(st.PID); !ok {
		t.Fatalf("the measurer was never asked about spec-a's own child pid %d -- BUG F1: the pid list handed to the measurer never contains a live managed process", st.PID)
	}
	if got := st.MeasuredVRAM[GPUKey{Index: 0}]; got != 4242 {
		t.Fatalf("Status()[spec-a].MeasuredVRAM[0] = %d, want 4242 (the measurer's own answer for this child)", got)
	}
}

// TestManagerStatusStaysResponsiveWhileAMeasurementIsInFlight pins the design
// constraint that makes F1 non-trivial: measurement is now RECURRING, and the
// measurer spawns a subprocess (nvidia-smi in production). The owner goroutine
// is the single serialized owner of all state -- it also answers Status() for
// the 1 s telemetry tick and every EnsureRunning, over an UNBUFFERED channel --
// so a recurring subprocess spawn on it would put a fixed, permanent cost in
// front of every one of them. Status() being non-blocking is a deliberate
// existing property, not an accident.
//
// The measurer here blocks forever until released, and only for a NON-EMPTY
// pid list. That split is what makes the test mean one thing: an empty list is
// admission's own buildSnapshot call, which runs on the owner by design and is
// not what this test is about (returning at once keeps the spec startable);
// a non-empty list can only be a measurement of a process that is ALREADY
// live, which is the dispatch under test.
//
// Against the unfixed tree it fails at the first select: no measurement of a
// live process is ever taken at all.
func TestManagerStatusStaysResponsiveWhileAMeasurementIsInFlight(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseMeasurer := func() { releaseOnce.Do(func() { close(release) }) }
	// Registered AFTER newTestManager's t.Cleanup(m.Close): cleanups run LIFO,
	// so a t.Fatal anywhere below frees the measurer before Close waits on the
	// goroutine running it. Without this one failing assertion hangs the binary.
	t.Cleanup(releaseMeasurer)
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		if len(pids) == 0 {
			return nil // admission's own call; see the doc above
		}
		enteredOnce.Do(func() { close(entered) })
		<-release
		return nil
	})

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	m.Apply(Config{Specs: []Spec{spec}})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the measurer was never called with a live pid -- BUG F1: nothing measures a spec that is merely running")
	}

	// The subprocess is out. The owner must still answer.
	done := make(chan []Status, 1)
	go func() { done <- m.Status() }()
	select {
	case got := <-done:
		if len(got) != 1 {
			t.Fatalf("Status() = %#v, want the one managed spec", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Status() did not return while a measurement was in flight -- BUG: the measurement is running ON the owner goroutine, so every telemetry tick and every EnsureRunning now queues behind a subprocess spawn")
	}

	releaseMeasurer()
}

// TestManagerWithNoMeasurerInstalledIsUnaffected is the non-regression that
// matters most: EVERY AMD, Apple and CPU-only deployment installs no measurer
// at all (collector.NewNvidiaComputeApps returns nil when nvidia-smi is off
// PATH, and SetMeasurer(nil) is also NewManager's own default). Recurring
// measurement must be entirely absent on those hosts -- not merely harmless.
//
// Deliberately green in BOTH trees: it is a guard, not a bug reproduction.
// It is not vacuous, because the two tests above prove the measurement beat
// does fire under exactly these shrunk timings when a measurer IS installed.
func TestManagerWithNoMeasurerInstalledIsUnaffected(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy()) // no SetMeasurer, ever

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "spec-a is running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	// Well past several measurement beats at shrinkTimings' 30ms cadence.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		st := statusFor(m, "spec-a")
		if st == nil {
			t.Fatal("Status() lost spec-a")
		}
		if st.MeasuredVRAM != nil {
			t.Fatalf("Status()[spec-a].MeasuredVRAM = %v with NO measurer installed, want nil -- the operator's estimate must be the only number on an AMD/Apple/CPU-only host", st.MeasuredVRAM)
		}
		if st.State != StateRunning {
			t.Fatalf("Status()[spec-a].State = %v, want it to stay running", st.State)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// And it still serves, which is the whole point of not regressing it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer release()
	if code, body := httpEcho(t, endpoint, "hello"); code != http.StatusOK || body != "hello" {
		t.Fatalf("echo = (%d, %q), want (200, %q)", code, body, "hello")
	}
}

// --- per-process RAM measurement ---------------------------------------------
//
// The RAM measurer is the host-RAM twin of the VRAM one: installed through its
// own SetRAMMeasurer, dispatched by the same off-owner measurement beat, applied
// through the same generation guard, and reported through Status. It has no GPU
// axis, so its answer is one number per pid and Status carries one scalar. The
// number flows to Status/telemetry and, floored at the spec's pushed demand,
// becomes the process's RunningProc.RAMMB that host-RAM admission sums; the
// same live figure, without the floor, is what the host-RAM budget adds back.

// TestRAMMeasurementReachesStatus is the headline case: a running spec's own
// child pid is handed to the RAM measurer by the recurring beat, and the answer
// lands in Status().MeasuredRAMMB. The VRAM measurer is installed alongside, on
// purpose: both answers ride the same cmdMeasured, and neither may disturb the
// other.
func TestRAMMeasurementReachesStatus(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	var ramPIDs sync.Map // pid -> struct{}
	m.SetRAMMeasurer(func(pids []int) map[int]int {
		out := make(map[int]int, len(pids))
		for _, p := range pids {
			ramPIDs.Store(p, struct{}{})
			out[p] = 1500
		}
		return out
	})
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		out := make(map[int]map[GPUKey]int, len(pids))
		for _, p := range pids {
			out[p] = map[GPUKey]int{{Index: 0}: 4242}
		}
		return out
	})

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true // Apply alone starts it; no request ever arrives
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "spec-a reports measured RAM", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.MeasuredRAMMB > 0
	})

	st := statusFor(m, "spec-a")
	if st.PID == 0 {
		t.Fatalf("Status()[spec-a].PID = 0 with state %v -- the test's own premise (a live child) does not hold", st.State)
	}
	if _, ok := ramPIDs.Load(st.PID); !ok {
		t.Fatalf("the RAM measurer was never asked about spec-a's own child pid %d", st.PID)
	}
	if st.MeasuredRAMMB != 1500 {
		t.Fatalf("Status()[spec-a].MeasuredRAMMB = %d, want 1500 (the measurer's own answer for this child)", st.MeasuredRAMMB)
	}
	if got := st.MeasuredVRAM[GPUKey{Index: 0}]; got != 4242 {
		t.Fatalf("Status()[spec-a].MeasuredVRAM[0] = %d, want 4242 -- the RAM answer must ride beside the VRAM one, not replace it", got)
	}
}

// TestApplyMeasurementRAMZeroGuardAndGeneration is the zero-guard (realRAM), the
// RAM twin of realMeasurement, and the generation guard that scopes a reading to
// the process it was taken for. A measured 0 means "unknown", never "this
// process needs no RAM": admitted as a measurement it would charge the spec
// nothing once admission reads it, and stored it would make Status() report a 0
// the portal cannot tell apart from "never measured". So a value <= 0 must leave
// st.measuredRAM exactly as it was -- which also keeps a previous real number
// from being erased by one unknown cycle.
//
// It drives applyMeasurement directly, like
// TestApplyMeasurementNeverStoresANonPositiveMeasurement for VRAM, and asserts on
// st.measuredRAM and the Status snapshot rather than on run state. An earlier
// shape of this test ran a real child and waited for several measurement beats
// before asserting the spec was Running; three beats can elapse while the stub
// child is still `starting` (the health poll races the 30 ms beat), so that
// assertion was flaky and proved nothing about the guard.
func TestApplyMeasurementRAMZeroGuardAndGeneration(t *testing.T) {
	const pid = 4242
	cases := []struct {
		name     string
		previous int
		ramByPID map[int]int
		want     int
	}{
		{name: "a measured zero does not become a measurement", previous: 0, ramByPID: map[int]int{pid: 0}, want: 0},
		{name: "a measured zero does not erase a previous real value", previous: 1500, ramByPID: map[int]int{pid: 0}, want: 1500},
		{name: "a negative value is not a measurement", previous: 0, ramByPID: map[int]int{pid: -5}, want: 0},
		{name: "a negative value does not erase a previous real value", previous: 1500, ramByPID: map[int]int{pid: -5}, want: 1500},
		{name: "a real measurement is stored", previous: 0, ramByPID: map[int]int{pid: 1500}, want: 1500},
		{name: "a newer real measurement replaces the previous one", previous: 1500, ramByPID: map[int]int{pid: 2000}, want: 2000},
		{name: "a pid the measurer did not answer keeps the previous value", previous: 1500, ramByPID: map[int]int{pid + 1: 9999}, want: 1500},
		{name: "no answer at all keeps the previous value", previous: 1500, ramByPID: nil, want: 1500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec("spec-a", "model-a")
			o, st := newSnapshotOwner(spec, pid, nil)
			st.measuredRAM = tc.previous

			o.applyMeasurement(cmdMeasured{
				targets:  []measureTarget{{specID: spec.ID, proc: st.proc, pid: pid}},
				ramByPID: tc.ramByPID,
			})

			if st.measuredRAM != tc.want {
				t.Errorf("st.measuredRAM = %d after measuring %v (previously %d), want %d -- a value <= 0 is not a measurement", st.measuredRAM, tc.ramByPID, tc.previous, tc.want)
			}
			if got := o.snapshotStatus()[0].MeasuredRAMMB; got != tc.want {
				t.Errorf("Status.MeasuredRAMMB = %d, want %d (the same value st.measuredRAM holds)", got, tc.want)
			}
		})
	}

	// The generation guard, for RAM. A measurement is in flight for as long as
	// the measurer takes, and in that window the spec can restart: pids are
	// recycled, so the pid alone cannot say whose reading it is. The target
	// names the PROCESS it was taken for; a reading taken for a generation that
	// is no longer current must not be written onto its successor -- even when
	// the new process has the very same pid.
	t.Run("a superseded generation is not written onto its successor", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		o, st := newSnapshotOwner(spec, pid, nil)
		old := st.proc
		st.proc = &runningProc{specID: spec.ID, pid: pid} // restarted: new generation, recycled pid

		o.applyMeasurement(cmdMeasured{
			targets:  []measureTarget{{specID: spec.ID, proc: old, pid: pid}},
			ramByPID: map[int]int{pid: 1500},
		})

		if st.measuredRAM != 0 {
			t.Fatalf("st.measuredRAM = %d after a measurement taken for the PREVIOUS process, want 0 -- one process's RAM attributed to another", st.measuredRAM)
		}

		// And the current generation is still measurable: the guard rejects the
		// stale reading, not the spec.
		o.applyMeasurement(cmdMeasured{
			targets:  []measureTarget{{specID: spec.ID, proc: st.proc, pid: pid}},
			ramByPID: map[int]int{pid: 1800},
		})
		if st.measuredRAM != 1800 {
			t.Fatalf("st.measuredRAM = %d after a measurement for the current process, want 1800", st.measuredRAM)
		}
	})

	t.Run("a measurement for a spec that no longer exists is dropped", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		o, st := newSnapshotOwner(spec, pid, nil)

		o.applyMeasurement(cmdMeasured{
			targets:  []measureTarget{{specID: "spec-gone", proc: st.proc, pid: pid}},
			ramByPID: map[int]int{pid: 1500},
		})

		if st.measuredRAM != 0 {
			t.Fatalf("st.measuredRAM = %d after a measurement for a different (removed) spec, want 0", st.measuredRAM)
		}
	})
}

// TestRAMMeasuredZeroDoesNotOverwriteARealValue is the other half of the
// zero-guard: a real measurement already on the spec must survive later beats
// in which the measurer says 0 (or says nothing). Overwriting it would turn a
// transient "unknown" into a reported 0 that the portal cannot tell apart from
// a measured one -- the same reason applyMeasurement leaves a VRAM value alone
// when a cycle returns zeros.
func TestRAMMeasuredZeroDoesNotOverwriteARealValue(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	var calls atomic.Int64
	m.SetRAMMeasurer(func(pids []int) map[int]int {
		n := calls.Add(1)
		out := make(map[int]int, len(pids))
		for _, p := range pids {
			if n == 1 {
				out[p] = 1500
			} else {
				out[p] = 0
			}
		}
		return out
	})

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "spec-a reports the first (real) measurement", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.MeasuredRAMMB == 1500
	})
	waitUntil(t, 5*time.Second, "the measurer has answered 0 on several later beats", func() bool {
		return calls.Load() >= 4
	})

	if st := statusFor(m, "spec-a"); st == nil || st.MeasuredRAMMB != 1500 {
		t.Fatalf("Status()[spec-a] = %+v after later beats answered 0, want MeasuredRAMMB to stay 1500", st)
	}
}

// TestRAMMeasuredClearedOnExit is the RAM twin of
// TestManagerClearsMeasuredVRAMWhenTheProcessExits: a measurement
// describes ONE process and stops being true the instant it exits. Left in
// place, a force-stopped spec would keep reporting a dead process's RAM in
// every Status() and, once the gateway persists it, rewrite it forever.
func TestRAMMeasuredClearedOnExit(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	m.SetRAMMeasurer(func(pids []int) map[int]int {
		out := make(map[int]int, len(pids))
		for _, p := range pids {
			out[p] = 1500
		}
		return out
	})

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	m.Apply(Config{Specs: []Spec{spec}, ETag: "v1"})

	waitUntil(t, 5*time.Second, "spec-a carries a measurement", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.MeasuredRAMMB > 0
	})

	// force_stopped rather than a crash so the stop is unambiguous and nothing
	// restarts it (applyConfig checks force_stopped ahead of the pinned restart).
	stopped := spec
	stopped.AdminState = "force_stopped"
	m.Apply(Config{Specs: []Spec{stopped}, ETag: "v2"})

	waitUntil(t, 5*time.Second, "spec-a's process is gone", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.PID == 0 && st.State != StateRunning && st.State != StateDraining
	})

	if st := statusFor(m, "spec-a"); st.MeasuredRAMMB != 0 {
		t.Fatalf("Status()[spec-a].MeasuredRAMMB = %d after the process exited (state %v, pid %d), want 0 -- a dead process's RAM is still reported", st.MeasuredRAMMB, st.State, st.PID)
	}
}

// TestRAMMeasuredForASpecWithoutGPUs pins the one place the RAM beat is
// deliberately NOT gated like the VRAM one. dispatchMeasurement skips the
// measurement entirely when no spec declares a GPU, because a VRAM number needs
// a GPU index to attach to and the measurer spawns a subprocess. RAM has no such
// axis and costs one in-process read, and a CPU-only spec is exactly the kind
// whose host-RAM footprint matters, so it must be measured -- and measuring it
// must not wake the VRAM measurer, which stays gated on a declared GPU.
func TestRAMMeasuredForASpecWithoutGPUs(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	m.SetRAMMeasurer(func(pids []int) map[int]int {
		out := make(map[int]int, len(pids))
		for _, p := range pids {
			out[p] = 900
		}
		return out
	})
	// admission's own buildSnapshot call has an empty pid list by design (the
	// spec being admitted has no process yet); only a NON-empty list can be the
	// recurring beat this test is about.
	var vramBeats atomic.Int64
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		if len(pids) > 0 {
			vramBeats.Add(1)
		}
		return nil
	})

	spec := baseSpec("spec-cpu", "model-cpu")
	spec.Pinned = true // no GPUs declared
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "the GPU-less spec reports measured RAM", func() bool {
		st := statusFor(m, "spec-cpu")
		return st != nil && st.MeasuredRAMMB == 900
	})
	// Past several more beats, so a VRAM beat that was merely slow to arrive
	// would still be caught.
	time.Sleep(200 * time.Millisecond)
	if n := vramBeats.Load(); n != 0 {
		t.Fatalf("the VRAM measurer was called %d time(s) with a live pid although no spec declares a GPU -- the RAM beat must not lift the VRAM measurer's own gate", n)
	}
}

// TestRAMMeasurerAloneMeasuresWithoutAVRAMMeasurer: dispatchMeasurement used to
// return at once when no VRAM measurer was installed. A host with no NVIDIA
// tooling (AMD, Apple, CPU-only) installs none but still has a RAM measurer, so
// the RAM beat must run on its own.
func TestRAMMeasurerAloneMeasuresWithoutAVRAMMeasurer(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy()) // no SetMeasurer, ever

	m.SetRAMMeasurer(func(pids []int) map[int]int {
		out := make(map[int]int, len(pids))
		for _, p := range pids {
			out[p] = 2048
		}
		return out
	})

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}} // a GPU spec, but no VRAM measurer
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "spec-a reports measured RAM with no VRAM measurer installed", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.MeasuredRAMMB == 2048
	})
	if st := statusFor(m, "spec-a"); st.MeasuredVRAM != nil {
		t.Fatalf("Status()[spec-a].MeasuredVRAM = %v with NO VRAM measurer installed, want nil", st.MeasuredVRAM)
	}
}

// TestManagerWithNoRAMMeasurerReportsNoRAM is the non-regression for every host
// whose collector.NewRAMMeasurer returns nil: SetRAMMeasurer(nil) is also
// NewManager's default, and nothing must be measured or reported.
func TestManagerWithNoRAMMeasurerReportsNoRAM(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())
	m.SetRAMMeasurer(func(pids []int) map[int]int { return map[int]int{} })
	m.SetRAMMeasurer(nil) // installing nil must go back to "no measurer"

	spec := baseSpec("spec-a", "model-a")
	spec.Pinned = true
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}}
	m.Apply(Config{Specs: []Spec{spec}})

	waitUntil(t, 5*time.Second, "spec-a is running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if st := statusFor(m, "spec-a"); st == nil || st.MeasuredRAMMB != 0 {
			t.Fatalf("Status()[spec-a] = %+v with no RAM measurer installed, want MeasuredRAMMB 0", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRealRAMIsAZeroGuard pins the helper itself: strictly positive MB is a
// measurement, anything else is "unknown" and comes back as 0.
func TestRealRAMIsAZeroGuard(t *testing.T) {
	for _, c := range []struct{ in, want int }{{1500, 1500}, {1, 1}, {0, 0}, {-1, 0}, {-1500, 0}} {
		if got := realRAM(c.in); got != c.want {
			t.Errorf("realRAM(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// --- set_visible_devices, through the real two-process path -----------------

// readEnvLog reads a stubchild -env-log file, polling until it appears (the
// child writes it during its own startup, so a read racing the exec would
// otherwise flake). Returns the raw record: "set:<value>" or "unset" -- see
// the stubchild flag's own comment for why those two are not collapsed.
func readEnvLog(t *testing.T, path string) string {
	t.Helper()
	var record string
	waitUntil(t, 5*time.Second, "child to write its env log at "+path, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		record = string(data)
		return record != ""
	})
	return record
}

// visibleDevicesStubArgs is stubArgs plus the -env-log/-env-name pair, so the
// child records what IT actually received rather than what the parent believes
// it passed.
func visibleDevicesStubArgs(envLog, envName string) []string {
	return append(stubArgs(0, 0, 0, ""), "-env-log", envLog, "-env-name", envName)
}

// TestManagerVisibleDevicesIsPerSpecIsolated is the user's explicit
// requirement, proved rather than assumed: every spec has its own device
// setting and the two do not interfere -- one model on three GPUs, another on
// two, running CONCURRENTLY, each child seeing only its own list.
//
// Isolation is structural (ExpandPlaceholders computes every value from the
// spec it was handed and returns a fresh []string that becomes exactly one
// exec.Cmd.Env), which is precisely why it is worth a test at this level: the
// claim is about the real Apply -> EnsureRunning -> startProcess -> exec path
// with two live processes, not about the pure function. It runs both specs at
// once and asserts on what each CHILD read out of its own environment.
func TestManagerVisibleDevicesIsPerSpecIsolated(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	dir := t.TempDir()
	logA := filepath.Join(dir, "env-a")
	logB := filepath.Join(dir, "env-b")

	specA := baseSpec("spec-a", "model-a")
	specA.Args = visibleDevicesStubArgs(logA, "CUDA_VISIBLE_DEVICES")
	specA.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1}, {Index: 1, VRAMMB: 1}, {Index: 2, VRAMMB: 1}}
	specA.SetVisibleDevices = true

	specB := baseSpec("spec-b", "model-b")
	specB.Args = visibleDevicesStubArgs(logB, "CUDA_VISIBLE_DEVICES")
	specB.GPUs = []SpecGPU{{Index: 5, VRAMMB: 1}, {Index: 6, VRAMMB: 1}}
	specB.SetVisibleDevices = true

	m := NewManager(ManagerOptions{
		Policy:    allowlistPolicy(),
		Getenv:    func(string) string { return "" },
		GPUVendor: GPUVendorNVIDIA,
	})
	t.Cleanup(m.Close)
	// Co-resident: both must be up AT THE SAME TIME, or "they do not
	// interfere" would be proved by nothing more than them never overlapping.
	m.Apply(Config{
		Specs:      []Spec{specA, specB},
		Coresident: [][2]string{{"spec-a", "spec-b"}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	endpointA, releaseA, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning(model-a): %v", err)
	}
	defer releaseA()
	endpointB, releaseB, err := m.EnsureRunning(ctx, "model-b")
	if err != nil {
		t.Fatalf("EnsureRunning(model-b): %v", err)
	}
	defer releaseB()

	// Both genuinely running, at the same moment, before anything is asserted.
	if stA, stB := statusFor(m, "spec-a"), statusFor(m, "spec-b"); stA == nil || stA.State != StateRunning || stB == nil || stB.State != StateRunning {
		t.Fatalf("want both specs running concurrently, got %+v and %+v", stA, stB)
	}
	if endpointA == endpointB {
		t.Fatalf("both specs reported the same endpoint %q; they are not two processes", endpointA)
	}

	if got, want := readEnvLog(t, logA), "set:0,1,2"; got != want {
		t.Errorf("spec-a's child read CUDA_VISIBLE_DEVICES as %q, want %q", got, want)
	}
	if got, want := readEnvLog(t, logB), "set:5,6"; got != want {
		t.Errorf("spec-b's child read CUDA_VISIBLE_DEVICES as %q, want %q", got, want)
	}
}

// TestManagerVisibleDevicesOffLeavesTheChildEnvironmentAlone is the paired
// negative, at the same level: with the option off, the child receives NO
// visibility variable at all -- not an empty one. "Absent" and "set to the
// empty string" are the two states this feature exists to keep apart, and the
// second would hide every card from the model.
func TestManagerVisibleDevicesOffLeavesTheChildEnvironmentAlone(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	envLog := filepath.Join(t.TempDir(), "env")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = visibleDevicesStubArgs(envLog, "CUDA_VISIBLE_DEVICES")
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1}, {Index: 1, VRAMMB: 1}}
	spec.SetVisibleDevices = false

	m := NewManager(ManagerOptions{
		Policy:    allowlistPolicy(),
		Getenv:    func(string) string { return "" },
		GPUVendor: GPUVendorNVIDIA, // a real GPU host: the option, not the hardware, is what makes this a no-op
	})
	t.Cleanup(m.Close)
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer release()

	if got := readEnvLog(t, envLog); got != "unset" {
		t.Errorf("child read CUDA_VISIBLE_DEVICES as %q, want it to be entirely absent (%q)", got, "unset")
	}
}

// TestManagerEmptyWorkDirRunsBesideTheBinary is R2 proved end to end, on the
// real Apply -> EnsureRunning -> startProcess -> exec path: a spec with an
// EMPTY work_dir must launch its child in the binary's OWN directory, not in
// whatever cwd the agent happens to have. baseSpec sets no work_dir, so this is
// the ordinary case; the child records its actual os.Getwd() via -cwd-log,
// which is the only way to observe from the parent where the manager launched
// it. Before R2 the child inherited the test process's cwd; after R2, cmd.Dir
// is effectiveWorkDir(spec) = filepath.Dir(spec.Binary).
func TestManagerEmptyWorkDirRunsBesideTheBinary(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	cwdLog := filepath.Join(t.TempDir(), "cwd")
	spec := baseSpec("spec-a", "model-a")
	spec.WorkDir = "" // explicit: an empty work_dir must default to the binary's dir
	spec.Args = append(stubArgs(0, 0, 0, ""), "-cwd-log", cwdLog)

	m := newTestManager(t, allowlistPolicy())
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer release()

	want := filepath.Dir(stubchildPath)
	got := readCwdLog(t, cwdLog)
	// The stub reports its resolved cwd; compare resolved forms so a symlinked
	// TMPDIR (e.g. /var -> /private/var on macOS) does not flake the match.
	if resolve(t, got) != resolve(t, want) {
		t.Errorf("child ran in %q, want the binary's own directory %q (R2: an empty work_dir runs beside the binary)", got, want)
	}
}

// readCwdLog reads a stubchild -cwd-log file, polling until the child has
// written it during its own startup (a read racing the exec would flake).
func readCwdLog(t *testing.T, path string) string {
	t.Helper()
	var record string
	waitUntil(t, 5*time.Second, "child to write its cwd log at "+path, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		record = string(data)
		return record != ""
	})
	return record
}

// resolve returns the symlink-resolved absolute path, falling back to the input
// when resolution fails (a path that does not exist resolves to itself here).
func resolve(t *testing.T, p string) string {
	t.Helper()
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// TestManagerVisibleDevicesRefusalIsNotPermitted pins how the two refusals
// SURFACE to an operator: as StateNotPermitted with the explanation in
// LastError.Message, on the same path every other ExpandPlaceholders refusal
// takes -- not as a crash loop the operator has to read stderr to understand.
func TestManagerVisibleDevicesRefusalIsNotPermitted(t *testing.T) {
	skipOnWindows(t)

	cases := []struct {
		name     string
		mutate   func(*Spec)
		wantText string
	}{
		{
			name:     "no gpus declared",
			mutate:   func(s *Spec) { s.GPUs = []SpecGPU{} },
			wantText: "no gpus",
		},
		{
			name: "hand-set variable conflicts",
			mutate: func(s *Spec) {
				s.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1}}
				s.Env = map[string]string{"CUDA_VISIBLE_DEVICES": "3"}
			},
			wantText: "CUDA_VISIBLE_DEVICES",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shrinkTimings(t)
			spec := baseSpec("spec-a", "model-a")
			spec.SetVisibleDevices = true
			tc.mutate(&spec)

			m := NewManager(ManagerOptions{
				Policy:    allowlistPolicy(),
				Getenv:    func(string) string { return "" },
				GPUVendor: GPUVendorNVIDIA,
			})
			t.Cleanup(m.Close)
			m.Apply(Config{Specs: []Spec{spec}})

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, _, err := m.EnsureRunning(ctx, "model-a"); !errors.Is(err, ErrNotPermitted) {
				t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted", err)
			}
			st := statusFor(m, "spec-a")
			if st == nil || st.State != StateNotPermitted {
				t.Fatalf("Status()[spec-a] = %+v, want not_permitted", st)
			}
			if st.LastError == nil || !strings.Contains(st.LastError.Message, tc.wantText) {
				t.Errorf("LastError = %+v, want a message containing %q -- this text is the operator's only explanation", st.LastError, tc.wantText)
			}
		})
	}
}

// TestStartRefusalCarriesGPUPlanCode: a spec the per-spec device plan refuses
// (#434) is not_permitted with the plan's stable code in last_error, so the
// gateway can map it to its own message; a Vulkan spec on the same mixed host
// starts once the hardware report has mapped its cards, and its child sees the
// injected GGML_VK_VISIBLE_DEVICES (the owner's topology reads the pushed
// HostInfo.Vulkan).
func TestStartRefusalCarriesGPUPlanCode(t *testing.T) {
	skipOnWindows(t)
	nvAMD := []SpecGPU{{Index: 0, Vendor: GPUVendorNVIDIA, VRAMMB: 1}, {Index: 0, Vendor: GPUVendorAMD, VRAMMB: 1}}
	newMixed := func(t *testing.T) *Manager {
		m := NewManager(ManagerOptions{
			Policy:     allowlistPolicy(),
			Getenv:     func(string) string { return "" },
			GPUVendor:  GPUVendorNVIDIA,
			GPUVendors: GPUVendors{GPUVendorNVIDIA, GPUVendorAMD},
		})
		t.Cleanup(m.Close)
		return m
	}
	nvOnly := []SpecGPU{{Index: 0, Vendor: GPUVendorNVIDIA, VRAMMB: 1}}
	cases := []struct {
		name     string
		gpus     []SpecGPU
		backend  string
		inject   bool
		extra    []string
		wantCode string
	}{
		{"cuda on both vendors", nvAMD, "cuda", true, nil, codeGPUVendorBackendMismatch},
		{"vulkan before the cards are mapped", nvAMD, "vulkan", true, nil, codeVulkanMappingUnavailable},
		// On a mixed host a plan refusal refuses the model
		// spec even when neither the variable nor a device token uses it.
		{"cuda on both vendors, no tokens, no injection", nvAMD, "cuda", false, nil, codeGPUVendorBackendMismatch},
		// On a mixed host a Vulkan token never renders a host
		// index; without injected GGML_VK_VISIBLE_DEVICES it is refused.
		{"vulkan token on an nvidia-only auto spec", nvOnly, "", false, []string{"--device", "${VULKAN_DEVICES}"}, codeVulkanVisibleDevicesRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shrinkTimings(t)
			spec := baseSpec("spec-a", "model-a")
			spec.Args = append(spec.Args, tc.extra...)
			spec.GPUs = tc.gpus
			spec.DeviceBackend = tc.backend
			spec.SetVisibleDevices = tc.inject
			m := newMixed(t)
			m.Apply(Config{Specs: []Spec{spec}})

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, _, err := m.EnsureRunning(ctx, "model-a"); !errors.Is(err, ErrNotPermitted) {
				t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted", err)
			}
			st := statusFor(m, "spec-a")
			if st == nil || st.State != StateNotPermitted {
				t.Fatalf("Status()[spec-a] = %+v, want not_permitted", st)
			}
			if st.LastError == nil || st.LastError.Code != tc.wantCode {
				t.Errorf("LastError = %+v, want code %s", st.LastError, tc.wantCode)
			}
		})
	}

	t.Run("vulkan with mapped cards starts", func(t *testing.T) {
		shrinkTimings(t)
		envLog := filepath.Join(t.TempDir(), "env")
		spec := baseSpec("spec-a", "model-a")
		spec.Args = visibleDevicesStubArgs(envLog, "GGML_VK_VISIBLE_DEVICES")
		spec.GPUs = nvAMD
		spec.DeviceBackend = "vulkan"
		spec.SetVisibleDevices = true
		m := newMixed(t)
		m.SetHostInfo(HostInfo{Vulkan: VulkanMap{
			Ordinals:    map[GPUKey]int{{GPUVendorNVIDIA, 0}: 1, {GPUVendorAMD, 0}: 0},
			DeviceCount: 2,
		}})
		m.Apply(Config{Specs: []Spec{spec}})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, release, err := m.EnsureRunning(ctx, "model-a")
		if err != nil {
			t.Fatalf("EnsureRunning: %v", err)
		}
		defer release()
		if got, want := readEnvLog(t, envLog), "set:1,0"; got != want {
			t.Errorf("child read GGML_VK_VISIBLE_DEVICES as %q, want %q", got, want)
		}
	})
}

// newSnapshotOwner assembles an owner just far enough to call buildSnapshot:
// one spec, one live generation, no goroutine and no child process.
// buildSnapshot reads only owner state (o.specs, o.cfg, o.allowedPairs) plus
// the installed measurer, so an owner built here decides exactly as the real
// one does on its own goroutine -- and going through it directly is the only
// way to READ the charged number at all: it is consumed by Admit inside
// admitAndStart and never reported anywhere.
func newSnapshotOwner(spec Spec, pid int, measurer func(pids []int) map[int]map[GPUKey]int) (*owner, *specState) {
	m := &Manager{}
	m.SetMeasurer(measurer)
	st := &specState{
		spec:  spec,
		state: StateRunning,
		proc:  &runningProc{specID: spec.ID, pid: pid},
	}
	return &owner{
		m:     m,
		cfg:   Config{Specs: []Spec{spec}},
		specs: map[string]*specState{spec.ID: st},
	}, st
}

// gpusChargedFor returns the effective per-GPU VRAM a snapshot charges to
// specID -- the number Admit sums against each GPU budget (policy.go rule 3).
func gpusChargedFor(t *testing.T, snap PolicySnapshot, specID string) map[GPUKey]int {
	t.Helper()
	for _, r := range snap.Running {
		if r.SpecID == specID {
			return r.GPUs
		}
	}
	t.Fatalf("PolicySnapshot.Running has no row for %q -- the test's own premise (a live generation) does not hold", specID)
	return nil
}

// TestBuildSnapshotCarriesTheSpecRole: the role a spec was pushed with reaches
// the policy on its RunningProc row, normalized by roleOf, so Admit can compare
// an occupant's role with the candidate's. A spec with no role (an older gateway,
// a hand-written file-mode document) reads as RoleOther -- never as a separate
// empty role.
func TestBuildSnapshotCarriesTheSpecRole(t *testing.T) {
	for _, tc := range []struct{ name, role, want string }{
		{"a pushed role is carried", "asr", "asr"},
		{"an absent role is other", "", RoleOther},
		{"a hand-written role is normalized", " TTS ", "tts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec("spec-a", "model-a")
			spec.Role = tc.role
			o, _ := newSnapshotOwner(spec, 4242, nil)
			snap := o.buildSnapshot()
			if len(snap.Running) != 1 {
				t.Fatalf("Running = %d rows, want the one live spec", len(snap.Running))
			}
			if got := snap.Running[0].Role; got != tc.want {
				t.Errorf("RunningProc.Role = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBuildSnapshotCarriesTheGraceWindowAndClock: the owner's configured grace
// (OP_AGENT_EVICTION_GRACE_SECONDS, plumbed to o.evictionGrace) reaches Admit
// through the snapshot verbatim, stamped with the instant the snapshot was
// assembled, so the one place that interprets it is isEvictable. The default of a
// caller that sets nothing (most tests) is 0: the window off.
func TestBuildSnapshotCarriesTheGraceWindowAndClock(t *testing.T) {
	o, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	o.evictionGrace = 30 * time.Second
	before := time.Now()
	snap := o.buildSnapshot()
	after := time.Now()
	if snap.EvictionGrace != 30*time.Second {
		t.Errorf("EvictionGrace = %v, want the configured 30s", snap.EvictionGrace)
	}
	if snap.Now.Before(before) || snap.Now.After(after) {
		t.Errorf("Now = %v, want the assembly instant within [%v, %v]", snap.Now, before, after)
	}

	o2, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	if got := o2.buildSnapshot().EvictionGrace; got != 0 {
		t.Errorf("EvictionGrace = %v with nothing configured, want 0 (off)", got)
	}
}

// TestSnapshotAdmitSparesARecentlyUsedModel runs the real owner's snapshot
// through Admit: a running model the candidate's pair is not permitted with is
// the ordinary victim once it has been idle past the grace, and untouchable --
// the start waits -- while it was used within it. This is the end-to-end seam
// the pure policy tests cannot see: that st.lastUsed and the owner's clock are
// what reach isEvictable.
func TestSnapshotAdmitSparesARecentlyUsedModel(t *testing.T) {
	candidate := baseSpec("cand", "model-cand")
	for _, tc := range []struct {
		name     string
		idleFor  time.Duration
		grace    time.Duration
		wantWait bool
	}{
		{"used 2s ago, 30s grace: protected", 2 * time.Second, 30 * time.Second, true},
		{"used 2m ago, 30s grace: evictable", 2 * time.Minute, 30 * time.Second, false},
		{"used 2s ago, grace off: evictable", 2 * time.Second, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, st := newSnapshotOwner(baseSpec("occ", "model-occ"), 4242, nil)
			o.evictionGrace = tc.grace
			st.lastUsed = time.Now().Add(-tc.idleFor)
			// o.allowedPairs is empty: (cand, occ) is not permitted, so the
			// occupant must go for the candidate to start.
			got := Admit(o.buildSnapshot(), candidate)
			if tc.wantWait {
				assertDecision(t, tc.name, got, Decision{Wait: true, Evict: []string{}})
				return
			}
			assertDecision(t, tc.name, got, Decision{Evict: []string{"occ"}})
		})
	}
}

// TestBuildSnapshotNeverLetsANonPositiveMeasurementOverrideTheEstimate is the
// zero-guard. The defect is the absence of one rule that the OTHER end of
// this very loop already has: the gateway's telemetry ingest skips any
// measured value <= 0 (`if g.VRAMMeasuredMB <= 0 { continue }` in
// gateway/backend/internal/gateway/agent_ingest.go, documented in
// agent-runtime-manager.md section 5), while buildSnapshot took whatever the
// measurer said and fell back to the operator's estimate only when the GPU
// index was ABSENT from the map.
//
// A measured 0 does not mean "this process needs no VRAM", it means
// "unknown" -- the same meaning SpecGPU.VRAMMB attaches to its own 0 ("0 =
// unknown demand, never a real zero-cost claim"). Charging it as 0 is what
// turns an unknown into a free lunch: the running process contributes nothing
// to rule 3's `sum += v`, the GPU looks entirely free however much is
// actually resident on it, and co-residency admission admits without limit --
// losing exactly the OOM protection the VRAM budget exists for.
//
// Not hypothetical. On Windows the WDDM driver model reports `used_memory` as
// `[N/A]` for every compute app, collector.naInt("[N/A]") is 0, and the
// shipped compute-apps measurer therefore hands back a NON-NIL map of zeros
// for every managed pid -- so every managed model process on every Windows
// host was charged 0 MB for admission, silently.
//
// The rule is applied PER GPU INDEX, not per pid, for the same reason the
// gateway's is: a multi-GPU spec can have one index answered and another not,
// and throwing away a real 8 GB number because a sibling index came back
// unknown would be its own bug.
func TestBuildSnapshotNeverLetsANonPositiveMeasurementOverrideTheEstimate(t *testing.T) {
	const (
		estimate0 = 6000
		estimate1 = 7000
		pid       = 4242
	)
	cases := []struct {
		name string
		// measured is what the installed measurer answers for this pid.
		measured map[GPUKey]int
		// wantCharged is what admission must be charged per GPU index.
		wantCharged map[GPUKey]int
		// wantReported is what st.measuredVRAM must hold afterwards -- the
		// telemetry/portal side of the same value. nil = nothing stored.
		wantReported map[GPUKey]int
	}{
		{
			name:         "a zero is unknown, not free",
			measured:     map[GPUKey]int{{Index: 0}: 0, {Index: 1}: 0},
			wantCharged:  map[GPUKey]int{{Index: 0}: estimate0, {Index: 1}: estimate1},
			wantReported: nil,
		},
		{
			name:         "a real measurement still wins over the estimate",
			measured:     map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: 9000},
			wantCharged:  map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: 9000},
			wantReported: map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: 9000},
		},
		{
			name:         "per GPU index, not per pid",
			measured:     map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: 0},
			wantCharged:  map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: estimate1},
			wantReported: map[GPUKey]int{{Index: 0}: 8000},
		},
		{
			// A measurer converting an unsigned byte counter to MB is
			// exactly where a negative can appear, and the house rule the
			// gateway applies is <= 0, not == 0.
			name:         "a negative measurement is not a credit either",
			measured:     map[GPUKey]int{{Index: 0}: -1, {Index: 1}: -4096},
			wantCharged:  map[GPUKey]int{{Index: 0}: estimate0, {Index: 1}: estimate1},
			wantReported: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec("spec-a", "model-a")
			spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: estimate0}, {Index: 1, VRAMMB: estimate1}}
			o, st := newSnapshotOwner(spec, pid, func(pids []int) map[int]map[GPUKey]int {
				return map[int]map[GPUKey]int{pid: tc.measured}
			})

			snap := o.buildSnapshot()

			if got := gpusChargedFor(t, snap, "spec-a"); !reflect.DeepEqual(got, tc.wantCharged) {
				t.Errorf("admission is charged %v for the measurement %v, want %v (estimates: gpu 0 = %d MB, gpu 1 = %d MB) -- a measured value <= 0 is UNKNOWN and must fall through to the operator's estimate, exactly as the gateway's write-back already skips it; charging it as 0 makes the GPU look free and lets co-residency admission admit without limit", got, tc.measured, tc.wantCharged, estimate0, estimate1)
			}
			if !reflect.DeepEqual(st.measuredVRAM, tc.wantReported) {
				t.Errorf("st.measuredVRAM = %v for the measurement %v, want %v -- measuredVRAM is documented as the last REAL measurement and is what Status() reports and the agent attaches to every telemetry sample, so storing zeros means the agent ships an all-zero `gpus` array once per second for the gateway to discard", st.measuredVRAM, tc.measured, tc.wantReported)
			}
		})
	}
}

// TestBuildSnapshotEffectiveVRAMIsMax pins how a live measurement combines
// with the demand the gateway pushed: the charge is max(live, pushed), so the
// pushed demand is a FLOOR and a fresher live reading can only RAISE it.
//
// The pushed demand (SpecGPU.VRAMMB) already is max(persisted measurement,
// operator estimate) -- the gateway applies the same rule when it builds the
// document. Before this rule buildSnapshot let a present live value REPLACE
// that number, so a transient dip (a reading taken while the child is between
// allocations, or while a KV cache is being resized) lowered the reservation
// below the floor for exactly as long as it lasted, and a co-resident start
// admitted into the gap is how an OOM happens. "Never under-reserve" means the
// live reading has no authority to lower anything.
//
// A reading that is not a real measurement (<= 0, dropped by realMeasurement)
// is absent here and so lands on the pushed demand, like an index the
// measurer never mentioned. And what is REPORTED is untouched by any of this:
// st.measuredVRAM keeps the raw live reading (the portal's evidence), only the
// admission charge is floored.
func TestBuildSnapshotEffectiveVRAMIsMax(t *testing.T) {
	const (
		demand = 8000
		pid    = 4242
	)
	cases := []struct {
		name string
		// measured is what the installed measurer answers for this pid; nil
		// means the measurer has no row for the pid at all.
		measured map[GPUKey]int
		// wantCharged is what admission must be charged per GPU index.
		wantCharged map[GPUKey]int
		// wantReported is what st.measuredVRAM must hold: the raw real
		// readings, never the floored charge. nil = nothing stored.
		wantReported map[GPUKey]int
	}{
		{
			name:         "live above the demand raises it",
			measured:     map[GPUKey]int{{Index: 0}: 9000},
			wantCharged:  map[GPUKey]int{{Index: 0}: 9000},
			wantReported: map[GPUKey]int{{Index: 0}: 9000},
		},
		{
			name:         "live below the demand is floored at the demand",
			measured:     map[GPUKey]int{{Index: 0}: 7000},
			wantCharged:  map[GPUKey]int{{Index: 0}: demand},
			wantReported: map[GPUKey]int{{Index: 0}: 7000},
		},
		{
			name:         "live equal to the demand charges the demand",
			measured:     map[GPUKey]int{{Index: 0}: demand},
			wantCharged:  map[GPUKey]int{{Index: 0}: demand},
			wantReported: map[GPUKey]int{{Index: 0}: demand},
		},
		{
			name:         "live absent charges the demand",
			measured:     nil,
			wantCharged:  map[GPUKey]int{{Index: 0}: demand},
			wantReported: nil,
		},
		{
			name:         "live zero is unknown and charges the demand",
			measured:     map[GPUKey]int{{Index: 0}: 0},
			wantCharged:  map[GPUKey]int{{Index: 0}: demand},
			wantReported: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec("spec-a", "model-a")
			spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: demand}}
			o, st := newSnapshotOwner(spec, pid, func(pids []int) map[int]map[GPUKey]int {
				if tc.measured == nil {
					return map[int]map[GPUKey]int{}
				}
				return map[int]map[GPUKey]int{pid: tc.measured}
			})

			snap := o.buildSnapshot()

			if got := gpusChargedFor(t, snap, "spec-a"); !reflect.DeepEqual(got, tc.wantCharged) {
				t.Errorf("admission is charged %v for the live reading %v against a pushed demand of %d MB, want %v -- the charge is max(live, pushed demand): the demand is a floor a live reading may raise but never lower", got, tc.measured, demand, tc.wantCharged)
			}
			if !reflect.DeepEqual(st.measuredVRAM, tc.wantReported) {
				t.Errorf("st.measuredVRAM = %v for the live reading %v, want %v -- what is reported is the raw real reading, not the floored admission charge", st.measuredVRAM, tc.measured, tc.wantReported)
			}
		})
	}

	// Per GPU index, like the zero-guard: one index raised by its live reading
	// while a sibling is floored by a lower one in the same snapshot.
	t.Run("applied per GPU index", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: demand}, {Index: 1, VRAMMB: demand}}
		o, _ := newSnapshotOwner(spec, pid, func(pids []int) map[int]map[GPUKey]int {
			return map[int]map[GPUKey]int{pid: {{Index: 0}: 9000, {Index: 1}: 7000}}
		})

		snap := o.buildSnapshot()

		want := map[GPUKey]int{{Index: 0}: 9000, {Index: 1}: demand}
		if got := gpusChargedFor(t, snap, "spec-a"); !reflect.DeepEqual(got, want) {
			t.Errorf("admission is charged %v, want %v -- max() is decided per GPU index, never per pid", got, want)
		}
	})
}

// TestApplyMeasurementNeverStoresANonPositiveMeasurement closes the second
// door onto st.measuredVRAM. buildSnapshot is the admission path; this is the
// recurring off-owner one (dispatchMeasurement -> cmdMeasured), and it is the
// path that runs once per housekeeping beat on every server, so it is where
// zeros would accumulate into the telemetry sample.
//
// The field's own contract is the reason: measuredVRAM is "the last real
// per-GPU measurement", nil when nothing has been measured, and F2 already
// established what a value that is not a live truth costs -- the agent
// attaches `gpus` to every sample and the gateway rewrites it once per second
// forever. A zero is not a measurement, so it must leave the field alone,
// which also keeps a previous real number from being erased by one unknown
// cycle (applyMeasurement's own rule: only an exit clears it).
func TestApplyMeasurementNeverStoresANonPositiveMeasurement(t *testing.T) {
	const pid = 4242
	cases := []struct {
		name     string
		previous map[GPUKey]int
		measured map[GPUKey]int
		want     map[GPUKey]int
	}{
		{
			name:     "zeros do not become a measurement",
			previous: nil,
			measured: map[GPUKey]int{{Index: 0}: 0},
			want:     nil,
		},
		{
			name:     "zeros do not erase a previous real measurement",
			previous: map[GPUKey]int{{Index: 0}: 8000},
			measured: map[GPUKey]int{{Index: 0}: 0},
			want:     map[GPUKey]int{{Index: 0}: 8000},
		},
		{
			name:     "a real measurement is still stored",
			previous: nil,
			measured: map[GPUKey]int{{Index: 0}: 8000},
			want:     map[GPUKey]int{{Index: 0}: 8000},
		},
		{
			name:     "only the answered index is stored",
			previous: nil,
			measured: map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: 0},
			want:     map[GPUKey]int{{Index: 0}: 8000},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec("spec-a", "model-a")
			spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 6000}, {Index: 1, VRAMMB: 7000}}
			o, st := newSnapshotOwner(spec, pid, nil)
			st.measuredVRAM = tc.previous

			o.applyMeasurement(cmdMeasured{
				targets: []measureTarget{{specID: spec.ID, proc: st.proc, pid: pid}},
				byPID:   map[int]map[GPUKey]int{pid: tc.measured},
			})

			if !reflect.DeepEqual(st.measuredVRAM, tc.want) {
				t.Errorf("st.measuredVRAM = %v after measuring %v (previously %v), want %v -- a value <= 0 is not a measurement: storing it makes Status() report a zero the portal cannot tell apart from `never measured`, and makes the agent attach an all-zero `gpus` array to every telemetry sample for the gateway's write-back to throw away", st.measuredVRAM, tc.measured, tc.previous, tc.want)
			}
		})
	}
}

// TestManagerZeroMeasurementDoesNotDefeatTheGPUBudget is the whole-path
// counterpart to TestBuildSnapshotNeverLetsANonPositiveMeasurementOverrideTheEstimate,
// in the shape TestManagerZeroGPUBudgetIsUnconstrained established: it drives
// a real Config through Apply -> buildSnapshot -> Admit rather than reading a
// snapshot, so what is asserted is the operator-visible consequence -- the
// budget still refuses a second, co-resident process.
//
// spec-a is pinned (so Apply alone starts it, and it can never be evicted to
// make room), the measurer answers 0 MB for every pid exactly as the Windows
// compute-apps measurer does, and the pair is explicitly co-resident so the
// matrix rule cannot be what blocks spec-b. The two estimates (6000 + 6000)
// exceed the 8000 MB budget, so the only admission answer consistent with
// them is "wait", which spec-b's 1 s admission-wait timeout turns into
// ErrAdmissionBlocked.
//
// Against the unfixed tree spec-a is charged 0, the sum is 6000, and spec-b
// STARTS -- two models on a GPU whose budget fits one.
func TestManagerZeroMeasurementDoesNotDefeatTheGPUBudget(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	// Exactly what naInt("[N/A]") produces for every managed pid on Windows.
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		out := make(map[int]map[GPUKey]int, len(pids))
		for _, p := range pids {
			out[p] = map[GPUKey]int{{Index: 0}: 0}
		}
		return out
	})

	specA := baseSpec("spec-a", "model-a")
	specA.Pinned = true
	specA.GPUs = []SpecGPU{{Index: 0, VRAMMB: 6000}}
	specB := baseSpec("spec-b", "model-b")
	specB.GPUs = []SpecGPU{{Index: 0, VRAMMB: 6000}}
	specB.AdmissionWaitTimeoutSeconds = 1
	m.Apply(Config{
		GPUBudgets: []GPUBudget{{Index: 0, BudgetMB: 8000}},
		Specs:      []Spec{specA, specB},
		Coresident: [][2]string{{"spec-a", "spec-b"}},
	})

	waitUntil(t, 5*time.Second, "spec-a is running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-b")
	if release != nil {
		release()
	}
	if !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("EnsureRunning(model-b) = %v, want ErrAdmissionBlocked: spec-a's measurement came back 0 MB, so admission must charge its 6000 MB estimate, and 6000+6000 does not fit an 8000 MB budget -- a measured 0 accepted as the truth makes the GPU look free and admits a second model onto a budget that fits one", err)
	}
	if st := statusFor(m, "spec-b"); st != nil && st.PID != 0 {
		t.Fatalf("Status()[spec-b] = state %v, pid %d -- spec-b was actually started on a GPU whose budget only fits spec-a", st.State, st.PID)
	}
}

// TestSnapshotStatusCopiesProbeConfig covers the Task 9 gap left after
// review: snapshotStatus copies a spec's resolved Type, MetricsPath, and
// ContextProbePath onto the Status it returns (manager.go, "Probe config
// (Task 9)"), and nothing exercised that those three lines actually run.
// Manager.Status() is exactly snapshotStatus() executed on the owner's
// command goroutine (see handleClose's sibling handler for cmdStatus), so
// calling the pure function directly through newSnapshotOwner -- the same
// no-goroutine, no-child-process seam TestBuildSnapshotNeverLetsA... already
// uses for buildSnapshot -- proves the same guarantee without spawning a
// stub child: a future refactor that silently drops the copy would fail
// here immediately, instead of only showing up as a blank type/probe-path
// column somewhere downstream.
func TestSnapshotStatusCopiesProbeConfig(t *testing.T) {
	spec := baseSpec("spec-a", "model-a")
	spec.Type = "vllm"
	spec.MetricsPath = "/metrics"
	spec.ContextProbePath = "/v1/internal/context"
	spec.APIToken = "tok-status-copy"
	spec.APITokenHeader = "X-Api-Key"

	o, _ := newSnapshotOwner(spec, 4242, nil)

	statuses := o.snapshotStatus()
	if len(statuses) != 1 {
		t.Fatalf("snapshotStatus() returned %d statuses, want 1", len(statuses))
	}
	got := statuses[0]
	if got.Type != spec.Type {
		t.Errorf("Status.Type = %q, want %q (spec.Type) -- snapshotStatus must copy the spec's resolved runtime kind onto Status", got.Type, spec.Type)
	}
	if got.MetricsPath != spec.MetricsPath {
		t.Errorf("Status.MetricsPath = %q, want %q (spec.MetricsPath)", got.MetricsPath, spec.MetricsPath)
	}
	if got.ContextProbePath != spec.ContextProbePath {
		t.Errorf("Status.ContextProbePath = %q, want %q (spec.ContextProbePath)", got.ContextProbePath, spec.ContextProbePath)
	}
	// The probe credential (#424): the agent's own child probes authenticate
	// with the spec's token in its effective header.
	if got.APIToken != spec.APIToken || got.APITokenHeader != spec.APITokenHeader {
		t.Errorf("Status probe credential = (%q, %q), want the spec's (%q, %q)", got.APIToken, got.APITokenHeader, spec.APIToken, spec.APITokenHeader)
	}
	// ... and it never rides Status's JSON form.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), spec.APIToken) || strings.Contains(string(raw), "api_token") {
		t.Errorf("Status JSON carries the probe credential: %s", raw)
	}
}

// --- issue #63: a changed running spec relaunches with the new launch shape ---

// TestApplyRelaunchesRunningChildOnLaunchChange is the core acceptance case for
// issue #63: when a launch-affecting field of a RUNNING spec changes, the child
// must be drained and relaunched with the new shape -- not left running the old
// one until it restarts for some unrelated reason. The two invocation logs make
// "relaunched with the NEW args" observable from the child side: the first
// generation writes to logA, and only a genuine relaunch that consumed the new
// Args (which now name logB) can make logB appear.
func TestApplyRelaunchesRunningChildOnLaunchChange(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	logA := filepath.Join(t.TempDir(), "invocations-a.log")
	logB := filepath.Join(t.TempDir(), "invocations-b.log")

	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, logA)
	spec.Pinned = true // so the relaunch is immediate, not deferred to a request
	m.Apply(Config{ETag: "e1", Specs: []Spec{spec}})

	waitUntil(t, 3*time.Second, "spec-a running from the first launch", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})
	if n := countInvocations(t, logA); n != 1 {
		t.Fatalf("first launch invocation count = %d, want 1", n)
	}

	// A launch-affecting edit: point the child at a different invocation log.
	changed := baseSpec("spec-a", "model-a")
	changed.Args = stubArgs(0, 0, 0, logB)
	changed.Pinned = true
	m.Apply(Config{ETag: "e2", Specs: []Spec{changed}})

	waitUntil(t, 5*time.Second, "spec-a relaunched and running again", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning && countInvocations(t, logB) == 1
	})

	if n := countInvocations(t, logB); n != 1 {
		t.Errorf("relaunch invocation count (new args, logB) = %d, want 1", n)
	}
	if n := countInvocations(t, logA); n != 1 {
		t.Errorf("old-args invocation count (logA) = %d, want 1: the child must not have re-run with the stale args", n)
	}
}

// TestApplyDoesNotRelaunchRunningChildOnMetadataChange is the other half of
// issue #63: a metadata-only edit (here, the idle timeout on a pinned spec)
// must NOT bounce a healthy child. Because applyConfig runs synchronously under
// Apply, a relaunch would have moved the spec to draining by the time Apply
// returns -- so the state staying running is a deterministic assertion, not a
// race against a restart that might not have happened yet.
func TestApplyDoesNotRelaunchRunningChildOnMetadataChange(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	invLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, invLog)
	spec.Pinned = true
	m.Apply(Config{ETag: "e1", Specs: []Spec{spec}})

	waitUntil(t, 3*time.Second, "spec-a running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})
	if n := countInvocations(t, invLog); n != 1 {
		t.Fatalf("first launch invocation count = %d, want 1", n)
	}

	// Metadata-only edit: idle timeout (pure metadata, and inert on a pinned
	// spec, which is never idle-unloaded). Same launch shape.
	changed := baseSpec("spec-a", "model-a")
	changed.Args = stubArgs(0, 0, 0, invLog)
	changed.Pinned = true
	changed.IdleTimeoutSeconds = 300
	m.Apply(Config{ETag: "e2", Specs: []Spec{changed}})

	// Deterministic: if a relaunch had been triggered, applyConfig would have
	// drained the child synchronously before Apply returned.
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
		t.Fatalf("state after metadata-only change = %+v, want still running (no drain)", st)
	}
	// And it never relaunches after the fact either.
	time.Sleep(300 * time.Millisecond)
	if n := countInvocations(t, invLog); n != 1 {
		t.Errorf("invocation count after metadata-only change = %d, want 1 (no relaunch)", n)
	}
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
		t.Errorf("state = %+v, want still running", st)
	}
}

// TestApplyRelaunchDrainsInFlightBeforeRelaunch proves the relaunch respects the
// drain: while a request is in flight, the changed spec's child moves to
// draining but is NOT killed or relaunched until the request releases. This is
// the "in-flight requests drain rather than being killed" clause of issue #63.
func TestApplyRelaunchDrainsInFlightBeforeRelaunch(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	// A comfortably long drain grace so the "in-flight holds off the kill"
	// window does not race the grace timer under parallel test load; restored
	// by shrinkTimings' own cleanup (to the production default).
	drainGrace = 3 * time.Second
	m := newTestManager(t, allowlistPolicy())

	invLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, invLog)
	spec.Pinned = true
	m.Apply(Config{ETag: "e1", Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if n := countInvocations(t, invLog); n != 1 {
		t.Fatalf("first launch invocation count = %d, want 1", n)
	}

	// A launch-affecting edit (a new env var) while the request is still in
	// flight -- the child ignores the var, so it stays healthy after relaunch.
	changed := baseSpec("spec-a", "model-a")
	changed.Args = stubArgs(0, 0, 0, invLog)
	changed.Env = map[string]string{"OP_RESPEC": "1"}
	changed.Pinned = true
	m.Apply(Config{ETag: "e2", Specs: []Spec{changed}})

	// The child is draining, not killed, and has NOT relaunched while the
	// request is in flight.
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateDraining {
		t.Fatalf("state with a request in flight = %+v, want draining", st)
	}
	if n := countInvocations(t, invLog); n != 1 {
		t.Errorf("invocation count while draining = %d, want 1 (no relaunch until in-flight drains)", n)
	}

	// Releasing the in-flight request lets the drain finish, and the pinned
	// spec relaunches with the new shape.
	release()
	waitUntil(t, 5*time.Second, "spec-a relaunched after the in-flight request drained", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning && countInvocations(t, invLog) == 2
	})
}

// TestSameLaunchShape pins the launch-affecting vs metadata classification that
// decides whether a changed running spec relaunches (issue #63). Launch-baked
// fields must read as a DIFFERENT shape (false -> relaunch); live/next-start
// metadata must read as the SAME shape (true -> no bounce). New Spec fields
// default to launch-affecting (they are not stripped), so a forgotten field
// over-relaunches rather than silently going stale.
func TestSameLaunchShape(t *testing.T) {
	base := Spec{
		ID: "s", Model: "m", UpstreamModel: "um", Binary: "/bin/x",
		Args: []string{"-p", "${PORT}"}, Env: map[string]string{"A": "1"},
		WorkDir: "/w", ListenPort: 8080,
		GPUs:               []SpecGPU{{Index: 0, VRAMMB: 8000}},
		RAMMB:              4096,
		SetVisibleDevices:  true,
		VisibleDevicesMode: "env",
		APIToken:           "tok",
		HealthPath:         "/health", HealthTimeoutSeconds: 2, StartupTimeoutSeconds: 5,
		IdleTimeoutSeconds: 0, AdmissionWaitTimeoutSeconds: 5,
		Pinned: false, AdminState: "", Type: "llama_cpp",
		MetricsPath: "/metrics", ContextProbePath: "/props",
	}
	if !sameLaunchShape(base, base) {
		t.Fatal("a spec must have the same launch shape as itself")
	}

	// Launch-affecting: any of these must force a relaunch.
	launch := map[string]func(*Spec){
		"Binary":             func(s *Spec) { s.Binary = "/bin/y" },
		"Args":               func(s *Spec) { s.Args = []string{"-p", "${PORT}", "-x"} },
		"Env value":          func(s *Spec) { s.Env = map[string]string{"A": "2"} },
		"Env key":            func(s *Spec) { s.Env = map[string]string{"A": "1", "B": "2"} },
		"WorkDir":            func(s *Spec) { s.WorkDir = "/w2" },
		"ListenPort":         func(s *Spec) { s.ListenPort = 9090 },
		"GPU index":          func(s *Spec) { s.GPUs = []SpecGPU{{Index: 1, VRAMMB: 8000}} }, // index feeds the visibility/--device list
		"SetVisibleDevices":  func(s *Spec) { s.SetVisibleDevices = false },
		"VisibleDevicesMode": func(s *Spec) { s.VisibleDevicesMode = "args" },
		"APIToken":           func(s *Spec) { s.APIToken = "tok2" },
		"UpstreamModel":      func(s *Spec) { s.UpstreamModel = "um2" },        // feeds ${MODEL}
		"ProcessTree":        func(s *Spec) { s.ProcessTree = ProcessTreeJob }, // how the child is created on Windows (#424)
	}
	for name, mut := range launch {
		b := base
		mut(&b)
		if sameLaunchShape(base, b) {
			t.Errorf("changing %s must change the launch shape (relaunch), but sameLaunchShape returned true", name)
		}
	}

	// Metadata: none of these may bounce a healthy child.
	meta := map[string]func(*Spec){
		"Model":                       func(s *Spec) { s.Model = "m2" },
		"HealthPath":                  func(s *Spec) { s.HealthPath = "/healthz" },
		"HealthTimeoutSeconds":        func(s *Spec) { s.HealthTimeoutSeconds = 9 },
		"StartupTimeoutSeconds":       func(s *Spec) { s.StartupTimeoutSeconds = 99 },
		"IdleTimeoutSeconds":          func(s *Spec) { s.IdleTimeoutSeconds = 300 },
		"AdmissionWaitTimeoutSeconds": func(s *Spec) { s.AdmissionWaitTimeoutSeconds = 60 },
		"Pinned":                      func(s *Spec) { s.Pinned = true },
		"AdminState":                  func(s *Spec) { s.AdminState = "force_running" },
		"Type":                        func(s *Spec) { s.Type = "vllm" },
		"MetricsPath":                 func(s *Spec) { s.MetricsPath = "/m2" },
		"ContextProbePath":            func(s *Spec) { s.ContextProbePath = "/p2" },
		// The token header is read only by the agent's own child probes
		// (#424); no placeholder bakes it into the process.
		"APITokenHeader": func(s *Spec) { s.APITokenHeader = "X-Api-Key" },
		// A GPU row's vram_mb is the admission DEMAND, not a launch input; the
		// gateway churns it via measured-VRAM write-back, so an edit to it alone
		// must not bounce a running child (issue #63 review finding).
		"GPU vram_mb": func(s *Spec) { s.GPUs = []SpecGPU{{Index: 0, VRAMMB: 9000}} },
		// ram_mb is the host-RAM admission DEMAND, the spec-level twin of the
		// row above: the gateway pushes max(measured, estimate), so each
		// measured-RAM write-back moves it, and it must not bounce a healthy
		// child either.
		"RAMMB": func(s *Spec) { s.RAMMB = 9000 },
		// role is the eviction policy's input, derived by the gateway on every
		// build, so an operator's capability verdict moves it (and the document)
		// without any change to what the child is. It must not bounce a healthy
		// child, nor may the first push that carries it relaunch the fleet.
		"Role": func(s *Spec) { s.Role = "asr" },
	}
	for name, mut := range meta {
		b := base
		mut(&b)
		if !sameLaunchShape(base, b) {
			t.Errorf("changing %s is metadata and must NOT trigger a relaunch, but sameLaunchShape returned false", name)
		}
	}
}

// TestApplyRelaunchesOnDemandChildOnNextRequest covers the on-demand half of
// issue #63's relaunch contract: a NON-pinned running child whose launch shape
// changes is drained now (freeing its slot) but not auto-restarted; the new
// shape then takes effect on the next request. The two invocation logs prove
// the next start used the NEW args, and that the old child never re-ran.
func TestApplyRelaunchesOnDemandChildOnNextRequest(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := newTestManager(t, allowlistPolicy())

	logA := filepath.Join(t.TempDir(), "invocations-a.log")
	logB := filepath.Join(t.TempDir(), "invocations-b.log")

	spec := baseSpec("spec-a", "model-a") // not pinned; IdleTimeoutSeconds 0 = never idle-unload
	spec.Args = stubArgs(0, 0, 0, logA)
	m.Apply(Config{ETag: "e1", Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	release() // drop in-flight so the respec drain can proceed at once
	if n := countInvocations(t, logA); n != 1 {
		t.Fatalf("first launch invocation count = %d, want 1", n)
	}

	// A launch-affecting edit to the on-demand spec.
	changed := baseSpec("spec-a", "model-a")
	changed.Args = stubArgs(0, 0, 0, logB)
	m.Apply(Config{ETag: "e2", Specs: []Spec{changed}})

	// Drained and NOT auto-restarted (no pending request, not pinned): it rests
	// at stopped rather than relaunching on its own.
	waitUntil(t, 3*time.Second, "spec-a drained to stopped without auto-restart", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStopped
	})
	if n := countInvocations(t, logB); n != 0 {
		t.Errorf("on-demand spec must not auto-relaunch: logB count = %d, want 0", n)
	}

	// The next request starts it with the NEW shape (logB), not the old one.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	_, release2, err := m.EnsureRunning(ctx2, "model-a")
	if err != nil {
		t.Fatalf("second EnsureRunning: %v", err)
	}
	defer release2()
	if n := countInvocations(t, logB); n != 1 {
		t.Errorf("next-request relaunch invocation count (new args, logB) = %d, want 1", n)
	}
	if n := countInvocations(t, logA); n != 1 {
		t.Errorf("old-args invocation count (logA) = %d, want 1: the child must not re-run with stale args", n)
	}
}

// TestSetHostInfoVisibleInSnapshot pins the push half of the hardware plumbing:
// whatever the agent's collect loop last handed SetHostInfo is what the owner
// sees on its next admission, with no polling and no shelling out on that path.
//
// It asserts through owner.hostInfo, the single reader buildSnapshot uses, on
// an owner built the same way the snapshot tests build theirs. Three things are
// pinned: nothing is detected before the first sample (the pre-feature state,
// which must read as "unknown", not as a zero-capacity host), the newest push
// replaces the previous one wholesale, and the manager keeps its OWN copy of the
// per-GPU map -- the collect loop is a different goroutine from the owner, so a
// caller that went on to mutate the map it passed in would otherwise race the
// owner's read.
func TestSetHostInfoVisibleInSnapshot(t *testing.T) {
	spec := baseSpec("spec-a", "model-a")
	o, _ := newSnapshotOwner(spec, 4242, nil)

	if got := o.hostInfo(); len(got.GPUTotalsMB) != 0 || got.MemAvailableMB != 0 {
		t.Fatalf("hostInfo() before any SetHostInfo = %+v, want the zero HostInfo (no detected GPUs, MemAvailableMB 0 = unknown)", got)
	}

	pushed := HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}, MemAvailableMB: 32000}
	o.m.SetHostInfo(pushed)
	if got := o.hostInfo(); !reflect.DeepEqual(got, pushed) {
		t.Fatalf("hostInfo() after SetHostInfo(%+v) = %+v, want the pushed value", pushed, got)
	}
	// The snapshot path that reads it must keep working with a sample present.
	_ = o.buildSnapshot()

	// The caller mutating its own map afterwards must not reach the owner.
	pushed.GPUTotalsMB[GPUKey{Index: 0}] = 1
	pushed.GPUTotalsMB[GPUKey{Index: 7}] = 99
	if got := o.hostInfo().GPUTotalsMB; !reflect.DeepEqual(got, map[GPUKey]int{{Index: 0}: 24000}) {
		t.Errorf("hostInfo().GPUTotalsMB = %v after the caller mutated the map it pushed, want {0: 24000} -- SetHostInfo must copy, the collect loop and the owner are different goroutines", got)
	}

	// The newest push replaces the old one: both fields, wholesale.
	next := HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000, {Index: 1}: 12000}, MemAvailableMB: 1500}
	o.m.SetHostInfo(next)
	if got := o.hostInfo(); !reflect.DeepEqual(got, next) {
		t.Errorf("hostInfo() after a second SetHostInfo = %+v, want %+v (the latest sample wins)", got, next)
	}
}

// snapshotBudgets builds a snapshot on an owner that has been handed cfgBudgets
// as its operator config, hi as the latest hardware sample (nil = none pushed
// yet) and headroomMB as its VRAM headroom knob, and returns the Budgets map
// Admit will decide on.
func snapshotBudgets(t *testing.T, cfgBudgets []GPUBudget, hi *HostInfo, headroomMB int) map[GPUKey]int {
	t.Helper()
	o, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	o.cfg.GPUBudgets = cfgBudgets
	o.vramHeadroomMB = headroomMB
	if hi != nil {
		o.m.SetHostInfo(*hi)
	}
	return o.buildSnapshot().Budgets
}

// TestBudgetsAutoDetectedFromGPUTotals is the default-on half of the feature:
// with no operator budget at all, a GPU the hardware sample reported gets a
// budget equal to its detected total -- so VRAM admission is enforced where it
// used to be effectively off (an absent budget is "unconstrained").
func TestBudgetsAutoDetectedFromGPUTotals(t *testing.T) {
	got := snapshotBudgets(t, nil, &HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000, {Index: 1}: 12000}}, 0)
	if want := map[GPUKey]int{{Index: 0}: 24000, {Index: 1}: 12000}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v (detected total, one per sampled GPU)", got, want)
	}
}

// TestExplicitGPUBudgetOverridesDetected pins the precedence: an operator's
// positive budget for a GPU wins over what was detected, per GPU index -- a
// GPU the operator did not mention still gets its detected value.
func TestExplicitGPUBudgetOverridesDetected(t *testing.T) {
	got := snapshotBudgets(t,
		[]GPUBudget{{Index: 0, BudgetMB: 8000}},
		&HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000, {Index: 1}: 12000}}, 0)
	if want := map[GPUKey]int{{Index: 0}: 8000, {Index: 1}: 12000}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v (operator's 8000 wins on GPU 0, detected 12000 stands on GPU 1)", got, want)
	}
}

// TestOperatorBudgetAboveDetectedStillWins: the override is the operator's
// word, not a value clamped to the hardware -- a deliberate over-subscription
// (or a detected total that is wrong for their setup) is theirs to make.
func TestOperatorBudgetAboveDetectedStillWins(t *testing.T) {
	got := snapshotBudgets(t,
		[]GPUBudget{{Index: 0, BudgetMB: 30000}},
		&HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}}, 0)
	if want := map[GPUKey]int{{Index: 0}: 30000}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v", got, want)
	}
}

// TestNonPositiveOperatorBudgetFallsThroughToDetected: a `budget_mb: 0` row is
// "no budget set" (the portal seeds fresh rows at 0), not an explicit override,
// so the detected value replaces it. Without a detected value the row is still
// copied verbatim -- buildSnapshot must not filter zeros, Admit owns that rule
// (see TestManagerZeroGPUBudgetIsUnconstrained).
func TestNonPositiveOperatorBudgetFallsThroughToDetected(t *testing.T) {
	got := snapshotBudgets(t,
		[]GPUBudget{{Index: 0, BudgetMB: 0}, {Index: 1, BudgetMB: 0}},
		&HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}}, 0)
	if want := map[GPUKey]int{{Index: 0}: 24000, {Index: 1}: 0}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v (GPU 0: 0 row replaced by the detected total; GPU 1: nothing detected, the 0 row is copied verbatim)", got, want)
	}
}

// TestVRAMHeadroomSubtracted: the optional headroom is held back from every
// AUTO budget, so the card keeps room for the driver, display and other
// tenants.
func TestVRAMHeadroomSubtracted(t *testing.T) {
	got := snapshotBudgets(t, nil, &HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}}, 1024)
	if want := map[GPUKey]int{{Index: 0}: 22976}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v (24000 detected - 1024 headroom)", got, want)
	}
}

// TestVRAMHeadroomDoesNotTouchAnExplicitBudget: headroom belongs to the
// detected value; an operator who typed a budget has already decided how much
// to hold back.
func TestVRAMHeadroomDoesNotTouchAnExplicitBudget(t *testing.T) {
	got := snapshotBudgets(t,
		[]GPUBudget{{Index: 0, BudgetMB: 8000}},
		&HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}}, 1024)
	if want := map[GPUKey]int{{Index: 0}: 8000}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v", got, want)
	}
}

// TestVRAMHeadroomAtOrAboveTheDeviceReservesTheWholeGPU: a headroom that eats
// the entire device must not become a 0 budget, because a 0 budget means
// UNCONSTRAINED -- the exact opposite of "reserve everything". It is floored at
// 1 MB so Admit refuses any spec with a known VRAM demand on that GPU.
func TestVRAMHeadroomAtOrAboveTheDeviceReservesTheWholeGPU(t *testing.T) {
	for _, headroom := range []int{8000, 9000} {
		got := snapshotBudgets(t, nil, &HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 8000}}, headroom)
		if want := map[GPUKey]int{{Index: 0}: 1}; !reflect.DeepEqual(got, want) {
			t.Errorf("headroom %d on an 8000 MB GPU: Budgets = %v, want %v (never 0: that would read as unconstrained)", headroom, got, want)
		}
	}
}

// TestNoGPUSampleLeavesBudgetsEmpty is the no-GPU-host case: nothing detected
// and nothing configured must leave Budgets empty (every GPU unconstrained, the
// pre-feature behaviour) and must not panic on the nil sample, the nil map or a
// GPU-less sample.
func TestNoGPUSampleLeavesBudgetsEmpty(t *testing.T) {
	for name, hi := range map[string]*HostInfo{
		"no sample pushed yet": nil,
		"nil totals map":       {MemAvailableMB: 8000},
		"empty totals map":     {GPUTotalsMB: map[GPUKey]int{}},
		"a zero total":         {GPUTotalsMB: map[GPUKey]int{{Index: 0}: 0}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := snapshotBudgets(t, nil, hi, 1024); len(got) != 0 {
				t.Errorf("Budgets = %v, want empty (nothing detected, nothing configured)", got)
			}
		})
	}
}

// TestUnifiedMemoryGPUIsNotAutoBudgeted: an Apple GPU has no dedicated VRAM.
// Its collector's "total" is the system memory the GPU has allocated at that
// instant (ioreg "Alloc system memory") -- a figure that moves with load, not a
// ceiling -- so turning it into a budget would refuse a spec larger than
// whatever happens to be allocated right now. Apple hosts keep the pre-feature
// behaviour: unconstrained unless the operator sets a budget.
func TestUnifiedMemoryGPUIsNotAutoBudgeted(t *testing.T) {
	o, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	o.gpuVendor = GPUVendorApple
	o.m.SetHostInfo(HostInfo{GPUTotalsMB: map[GPUKey]int{{Vendor: GPUVendorApple, Index: 0}: 14000}})
	if got := o.buildSnapshot().Budgets; len(got) != 0 {
		t.Errorf("Budgets = %v on an Apple host, want empty", got)
	}
	o.cfg.GPUBudgets = []GPUBudget{{Vendor: GPUVendorApple, Index: 0, BudgetMB: 20000}}
	if got, want := o.buildSnapshot().Budgets, map[GPUKey]int{{Vendor: GPUVendorApple, Index: 0}: 20000}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v on an Apple host with an operator budget, want %v", got, want)
	}
}

// TestManagerEnforcesAutoDetectedBudget drives the new default through the real
// Manager -> owner -> Admit chain: a spec whose known VRAM demand exceeds the
// detected device total is refused, with no operator budget configured anywhere;
// the paired case without a sample keeps starting it (the pre-feature
// behaviour). The headroom option, which arrives via ManagerOptions, turns a
// spec that fits the device into one that does not.
func TestManagerEnforcesAutoDetectedBudget(t *testing.T) {
	ensure := func(t *testing.T, opts ManagerOptions, hi *HostInfo, vramMB int) error {
		t.Helper()
		skipOnWindows(t)
		shrinkTimings(t)
		opts.Policy = allowlistPolicy()
		opts.Getenv = func(string) string { return "" }
		m := NewManager(opts)
		t.Cleanup(m.Close)
		if hi != nil {
			m.SetHostInfo(*hi)
		}
		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: vramMB}}
		m.Apply(Config{Specs: []Spec{spec}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, release, err := m.EnsureRunning(ctx, "model-a")
		if err == nil {
			release()
		}
		return err
	}
	device := &HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 8000}}

	t.Run("a spec larger than the detected device is refused", func(t *testing.T) {
		if err := ensure(t, ManagerOptions{}, device, 12000); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning(12000 MB on an 8000 MB GPU, no operator budget) = %v, want ErrNotPermitted", err)
		}
	})
	t.Run("a spec that fits the detected device starts", func(t *testing.T) {
		if err := ensure(t, ManagerOptions{}, device, 6000); err != nil {
			t.Fatalf("EnsureRunning(6000 MB on an 8000 MB GPU) = %v, want nil", err)
		}
	})
	t.Run("without a hardware sample the GPU stays unconstrained", func(t *testing.T) {
		if err := ensure(t, ManagerOptions{}, nil, 12000); err != nil {
			t.Fatalf("EnsureRunning before any sample = %v, want nil (unconstrained, as before this feature)", err)
		}
	})
	t.Run("ManagerOptions.VRAMHeadroomMB shrinks the detected budget", func(t *testing.T) {
		// 6000 fits 8000 on its own, but not 8000 - 4000.
		if err := ensure(t, ManagerOptions{VRAMHeadroomMB: 4000}, device, 6000); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning(6000 MB, 4000 MB headroom on an 8000 MB GPU) = %v, want ErrNotPermitted", err)
		}
	})
}

// TestManagerBindsProductionGPUKeys drives the key shape main.go installs
// end to end: an NVIDIA host (ManagerOptions.GPUVendor), a vendor-less spec
// (legacy wire data), hardware totals keyed {nvidia, 0} and a measurer that
// answers {nvidia, 0}. Both must land on the spec's GPU: the detected total
// refuses a spec above it, and a live measurement above the spec's estimate is
// what admission charges. A spec GPU that resolved to a different key ({"",
// 0}) would leave the GPU unconstrained and the measurement unread, and both
// halves below would pass the wrong way.
func TestManagerBindsProductionGPUKeys(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	nvidia0 := GPUKey{Vendor: GPUVendorNVIDIA, Index: 0}
	m := NewManager(ManagerOptions{Policy: allowlistPolicy(), Getenv: func(string) string { return "" }, GPUVendor: GPUVendorNVIDIA})
	t.Cleanup(m.Close)
	m.SetHostInfo(HostInfo{GPUTotalsMB: map[GPUKey]int{nvidia0: 8000}})
	m.SetMeasurer(func(pids []int) map[int]map[GPUKey]int {
		out := make(map[int]map[GPUKey]int, len(pids))
		for _, p := range pids {
			out[p] = map[GPUKey]int{nvidia0: 7000}
		}
		return out
	})

	big := baseSpec("spec-big", "model-big")
	big.GPUs = []SpecGPU{{Index: 0, VRAMMB: 12000}}
	resident := baseSpec("spec-a", "model-a")
	resident.Pinned = true
	resident.GPUs = []SpecGPU{{Index: 0, VRAMMB: 1000}} // measured at 7000
	candidate := baseSpec("spec-b", "model-b")
	candidate.GPUs = []SpecGPU{{Index: 0, VRAMMB: 2000}} // fits next to the estimate, not the measurement
	candidate.AdmissionWaitTimeoutSeconds = 1
	m.Apply(Config{Specs: []Spec{big, resident, candidate}, Coresident: [][2]string{{"spec-a", "spec-b"}}})

	ensure := func(model string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, release, err := m.EnsureRunning(ctx, model)
		if err == nil {
			release()
		}
		return err
	}
	if err := ensure("model-big"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning(12000 MB on an {nvidia,0} total of 8000) = %v, want ErrNotPermitted -- the detected total did not bind to the vendor-less spec", err)
	}

	waitUntil(t, 5*time.Second, "spec-a carries its {nvidia,0} measurement", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning && st.MeasuredVRAM[nvidia0] == 7000
	})
	if err := ensure("model-b"); err == nil {
		t.Fatal("EnsureRunning(2000 MB next to a pinned spec measured at 7000 on 8000) = nil -- the {nvidia,0} measurement was not charged, admission used the 1000 MB estimate")
	}
}

// snapshotHostRAMBudget builds a snapshot on an owner holding hi as its latest
// hardware sample (nil = none pushed yet) and reserveMB as its host-RAM
// reserve, and returns the HostRAMBudgetMB Admit will decide on. The owner's one
// live generation has no RAM measurement, so nothing managed is resident as far
// as the budget is concerned.
func snapshotHostRAMBudget(t *testing.T, hi *HostInfo, reserveMB int) int {
	t.Helper()
	o, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	o.hostRAMReserveMB = reserveMB
	if hi != nil {
		o.m.SetHostInfo(*hi)
	}
	return o.buildSnapshot().HostRAMBudgetMB
}

// TestSnapshotHostRAMBudgetFromLiveAvailable pins the basis of the host-RAM
// pool: it is built from the host's LIVE available memory (the sample's
// MemAvailable), so it follows what is obtainable right now rather than a
// static total-minus-reserve. That is the point on a shared host -- a
// co-located docker stack that grows shrinks the budget on the very next
// sample, with no configuration change. With nothing managed resident the pool
// is exactly MemAvailable minus the operator's reserve; what the managed
// processes hold is added back on top (see
// TestSnapshotHostRAMBudgetAddsBackWhatManagedProcessesHold).
func TestSnapshotHostRAMBudgetFromLiveAvailable(t *testing.T) {
	const reserve = 2048

	if got, want := snapshotHostRAMBudget(t, &HostInfo{MemAvailableMB: 30000}, reserve), 27952; got != want {
		t.Errorf("HostRAMBudgetMB with MemAvailable 30000 and reserve %d = %d, want %d", reserve, got, want)
	}

	// The budget tracks the LIVE sample: the same owner, a newer push.
	o, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	o.hostRAMReserveMB = reserve
	o.m.SetHostInfo(HostInfo{MemAvailableMB: 30000})
	if got, want := o.buildSnapshot().HostRAMBudgetMB, 27952; got != want {
		t.Fatalf("HostRAMBudgetMB before the host shrank = %d, want %d", got, want)
	}
	o.m.SetHostInfo(HostInfo{MemAvailableMB: 12000})
	if got, want := o.buildSnapshot().HostRAMBudgetMB, 9952; got != want {
		t.Errorf("HostRAMBudgetMB after MemAvailable fell to 12000 = %d, want %d -- the budget must follow live available memory, not a total that never moves", got, want)
	}

	t.Run("a zero reserve holds nothing back", func(t *testing.T) {
		if got, want := snapshotHostRAMBudget(t, &HostInfo{MemAvailableMB: 30000}, 0), 30000; got != want {
			t.Errorf("HostRAMBudgetMB with reserve 0 = %d, want %d", got, want)
		}
	})
}

// TestSnapshotHostRAMBudgetWithoutASampleIsUnconstrained: before the first
// hardware sample (or when the read failed) MemAvailableMB is 0, which means "no
// reading", not "an exhausted host". The budget then stays 0 -- the same
// UNCONSTRAINED sentinel every per-GPU budget uses -- so RAM admission is a
// no-op until the host has actually been looked at, instead of refusing every
// spec on an agent that has not sampled yet.
func TestSnapshotHostRAMBudgetWithoutASampleIsUnconstrained(t *testing.T) {
	for name, hi := range map[string]*HostInfo{
		"no sample pushed yet":     nil,
		"a sample with no RAM":     {GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}},
		"an explicit zero reading": {MemAvailableMB: 0},
	} {
		t.Run(name, func(t *testing.T) {
			if got := snapshotHostRAMBudget(t, hi, 2048); got != 0 {
				t.Errorf("HostRAMBudgetMB = %d without a MemAvailable reading, want 0 (unconstrained)", got)
			}
		})
	}
}

// TestSnapshotHostRAMBudgetReserveAtOrAboveAvailableStaysConstrained: a host
// that has LESS available memory than the reserve asks to keep back is the
// tightest host there is, and its budget must not collapse to 0 -- 0 is the
// UNCONSTRAINED sentinel, so a naive max(0, available-reserve) would turn the
// most RAM-starved host into one that admits anything (the opposite of keeping
// everything back), exactly the hazard fillDetectedBudgets floors its VRAM
// budget at 1 MB for. 1 MB is a real ceiling: Admit then refuses (Wait) every
// spec with a known RAM demand until the host recovers.
func TestSnapshotHostRAMBudgetReserveAtOrAboveAvailableStaysConstrained(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available int
		reserve   int
	}{
		{"reserve above available", 1500, 2048},
		{"reserve exactly available", 2048, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := snapshotHostRAMBudget(t, &HostInfo{MemAvailableMB: tc.available}, tc.reserve), 1; got != want {
				t.Errorf("HostRAMBudgetMB with MemAvailable %d and reserve %d = %d, want %d -- 0 would mean unconstrained", tc.available, tc.reserve, got, want)
			}
		})
	}
}

// TestRunningProcRAMEffectiveIsMax pins the RAM a running process is charged
// to the host pool: max(live measurement, the pushed spec demand). The demand
// (Spec.RAMMB) is already the gateway's max(persisted measurement, estimate), so
// it is a FLOOR here -- a fresher, higher live reading raises the charge, a
// reading below it (a transient dip) never lowers it, and a reading that is not
// a real measurement (<= 0, see realRAM) is absent and charges the demand. The
// charge is never "this process needs no RAM": with neither a demand nor a
// reading it stays 0 = unknown, which Admit treats as contributing nothing.
func TestRunningProcRAMEffectiveIsMax(t *testing.T) {
	for _, tc := range []struct {
		name   string
		demand int
		live   int
		want   int
	}{
		{"live above the demand raises it", 4096, 5000, 5000},
		{"live below the demand is floored at the demand", 4096, 3000, 4096},
		{"live equal to the demand charges the demand", 4096, 4096, 4096},
		{"live zero is unknown and charges the demand", 4096, 0, 4096},
		{"a negative live reading is not a credit either", 4096, -1, 4096},
		{"a live reading alone is charged when no demand is known", 0, 3000, 3000},
		{"neither a demand nor a reading stays unknown", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec("spec-a", "model-a")
			spec.RAMMB = tc.demand
			o, st := newSnapshotOwner(spec, 4242, nil)
			st.measuredRAM = tc.live

			snap := o.buildSnapshot()

			if len(snap.Running) != 1 {
				t.Fatalf("Running = %+v, want exactly the one live generation", snap.Running)
			}
			if got := snap.Running[0].RAMMB; got != tc.want {
				t.Errorf("RunningProc.RAMMB = %d for demand %d and live reading %d, want %d -- the charge is max(live, demand), the demand a floor and a non-positive reading no measurement at all", got, tc.demand, tc.live, tc.want)
			}
		})
	}
}

// addRunningRAMSpec puts a second live generation on o, with the given pushed
// RAM demand and live RAM measurement, so a test can sum several of them.
func addRunningRAMSpec(o *owner, id string, demandMB, measuredMB int) {
	spec := baseSpec(id, "model-"+id)
	spec.RAMMB = demandMB
	o.specs[id] = &specState{
		spec:        spec,
		state:       StateRunning,
		proc:        &runningProc{specID: id, pid: 5000 + len(o.specs)},
		measuredRAM: measuredMB,
	}
}

// TestSnapshotHostRAMBudgetAddsBackWhatManagedProcessesHold pins the other half
// of the pool's basis. MemAvailable already EXCLUDES the RAM the managed
// processes hold, and rule 6 sums those same processes into its left-hand side,
// so a pool of plain MemAvailable - reserve would charge them twice and cap the
// managed set at about half the host. The pool therefore adds back the RAM the
// managed processes actually hold: their LIVE MEASUREMENTS, zero-guarded, and
// never a pushed demand -- the demand is a reservation floor, not residency.
func TestSnapshotHostRAMBudgetAddsBackWhatManagedProcessesHold(t *testing.T) {
	const (
		reserve   = 2048
		available = 30000
	)
	budget := func(t *testing.T, mutate func(o *owner)) int {
		t.Helper()
		spec := baseSpec("spec-a", "model-a")
		spec.RAMMB = 4096
		o, _ := newSnapshotOwner(spec, 4242, nil)
		o.hostRAMReserveMB = reserve
		o.m.SetHostInfo(HostInfo{MemAvailableMB: available})
		if mutate != nil {
			mutate(o)
		}
		return o.buildSnapshot().HostRAMBudgetMB
	}

	t.Run("nothing measured adds back nothing, whatever the demand", func(t *testing.T) {
		// spec-a has a 4096 MB demand and no reading: the demand is charged by
		// Admit's sum, but it is not residency, so the pool is untouched.
		if got, want := budget(t, nil), available-reserve; got != want {
			t.Errorf("HostRAMBudgetMB = %d with an unmeasured 4096 MB-demand process, want %d", got, want)
		}
	})
	t.Run("a measured process is added back", func(t *testing.T) {
		got := budget(t, func(o *owner) { o.specs["spec-a"].measuredRAM = 6000 })
		if want := available + 6000 - reserve; got != want {
			t.Errorf("HostRAMBudgetMB = %d with 6000 MB resident, want %d", got, want)
		}
	})
	t.Run("every managed process is added back", func(t *testing.T) {
		got := budget(t, func(o *owner) {
			o.specs["spec-a"].measuredRAM = 6000
			addRunningRAMSpec(o, "spec-b", 0, 4000)
			addRunningRAMSpec(o, "spec-c", 9000, 0) // demand only: nothing resident to add back
		})
		if want := available + 6000 + 4000 - reserve; got != want {
			t.Errorf("HostRAMBudgetMB = %d with 6000 + 4000 MB resident, want %d", got, want)
		}
	})
	t.Run("a non-positive reading is no measurement", func(t *testing.T) {
		got := budget(t, func(o *owner) { o.specs["spec-a"].measuredRAM = -500 })
		if want := available - reserve; got != want {
			t.Errorf("HostRAMBudgetMB = %d with a negative reading, want %d -- it must not be subtracted", got, want)
		}
	})
	t.Run("a process that is not running holds nothing", func(t *testing.T) {
		got := budget(t, func(o *owner) {
			addRunningRAMSpec(o, "spec-b", 0, 4000)
			o.specs["spec-b"].proc = nil // exited: no live generation, nothing resident
		})
		if want := available - reserve; got != want {
			t.Errorf("HostRAMBudgetMB = %d with an exited process holding a stale 4000 MB, want %d", got, want)
		}
	})
	t.Run("what the managed set holds cannot make a missing sample a constraint", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		o, st := newSnapshotOwner(spec, 4242, nil)
		o.hostRAMReserveMB = reserve
		st.measuredRAM = 6000
		if got := o.buildSnapshot().HostRAMBudgetMB; got != 0 {
			t.Errorf("HostRAMBudgetMB = %d with no hardware sample, want 0 (unconstrained)", got)
		}
	})
	t.Run("a starved host stays constrained however little the managed set holds", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		o, st := newSnapshotOwner(spec, 4242, nil)
		o.hostRAMReserveMB = reserve
		o.m.SetHostInfo(HostInfo{MemAvailableMB: 1000})
		st.measuredRAM = 500 // 1000 + 500 - 2048 < 0: floored at 1, never the 0 sentinel
		if got, want := o.buildSnapshot().HostRAMBudgetMB, 1; got != want {
			t.Errorf("HostRAMBudgetMB = %d, want %d -- 0 would mean unconstrained", got, want)
		}
	})
}

// TestBuildSnapshotReadsHostInfoOnce pins that one snapshot is built from ONE
// hardware sample. buildSnapshot derives two things from HostInfo -- the
// detected per-GPU budgets and the host-RAM budget -- and the collect loop
// replaces the whole sample (SetHostInfo) about once a second, concurrently.
// Reading it twice lets a push land between the two reads, handing Admit a VRAM
// budget from one sample and a RAM budget from the next.
//
// The pusher alternates between two samples whose figures are tied together
// (GPU total and available RAM move as a pair); every snapshot must carry the
// pair of ONE of them, never half of each.
func TestBuildSnapshotReadsHostInfoOnce(t *testing.T) {
	const reserve = 1000
	a := HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 8000}, MemAvailableMB: 11000}
	b := HostInfo{GPUTotalsMB: map[GPUKey]int{{Index: 0}: 24000}, MemAvailableMB: 31000}
	o, _ := newSnapshotOwner(baseSpec("spec-a", "model-a"), 4242, nil)
	o.hostRAMReserveMB = reserve
	o.m.SetHostInfo(a)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for flip := false; ; flip = !flip {
			select {
			case <-stop:
				return
			default:
			}
			if flip {
				o.m.SetHostInfo(a)
			} else {
				o.m.SetHostInfo(b)
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	for i := 0; i < 20000; i++ {
		snap := o.buildSnapshot()
		vram, ram := snap.Budgets[GPUKey{Index: 0}], snap.HostRAMBudgetMB
		fromA := vram == 8000 && ram == 11000-reserve
		fromB := vram == 24000 && ram == 31000-reserve
		if !fromA && !fromB {
			t.Fatalf("snapshot %d mixed two hardware samples: VRAM budget %d with host-RAM budget %d -- load HostInfo once per snapshot", i, vram, ram)
		}
	}
}

// TestRAMOnlyHostAdmission is the host-RAM pool proved end to end on a host with
// NO GPU: no GPU total in the hardware sample, no VRAM measurer, and specs that
// declare no GPU at all -- only a spec-level RAM demand. It drives the real
// Apply -> EnsureRunning -> buildSnapshot -> Admit -> drain-stop chain, so what
// is pinned is that RAM alone admits, evicts and holds back, with every VRAM
// mechanism absent rather than merely idle.
//
// No RAM measurer is installed either, so nothing running has a live reading and
// the pool adds nothing back for the managed set: it is exactly MemAvailable
// minus the reserve, 20000 - 2000 = 18000 MB, and every running process is
// charged at its demand floor. (The measured regime, where what the managed
// processes hold is added back, is TestRAMOnlyHostPoolAddsBackMeasuredRAM.) The
// co-residency matrix is opened for every pair so the RAM pool is the ONLY thing
// that can refuse or evict anything below.
//
//  1. spec-a (10000) starts and goes idle.
//  2. spec-b (6000) starts and stays busy: 16000 fits 18000, so a is left alone
//     -- a fitting start evicts nobody.
//  3. spec-c (8000) overflows (24000 > 18000). The one idle process, a, is drained
//     -- the only victim, host-wide, though no card is involved -- and b, busy,
//     is untouched. 14000 fits.
//  4. a is asked for again while b and c are both busy: 24000 > 18000 and nothing
//     idle can be drained, so it waits out its admission timeout and nobody is
//     evicted.
//  5. spec-d declares 20000, more than the whole 18000 pool: no eviction could
//     ever make it fit, so it is refused (ErrNotPermitted) rather than left to
//     wait, and nobody is evicted for it. The refusal is a durable verdict, so it
//     is only issued against a pool consistent with the running set: spec-a exited
//     in step 3 and the host has not yet reported its memory back, so the request
//     first waits, and it is refused once two samples have landed that show what b
//     and c actually hold (6000 left of 20000). The sample wake delivers it.
func TestRAMOnlyHostAdmission(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	specA := baseSpec("spec-a", "model-a")
	specA.RAMMB = 10000
	specA.AdmissionWaitTimeoutSeconds = 1 // step 4 must give up quickly
	specB := baseSpec("spec-b", "model-b")
	specB.RAMMB = 6000
	specC := baseSpec("spec-c", "model-c")
	specC.RAMMB = 8000
	specD := baseSpec("spec-d", "model-d")
	specD.RAMMB = 20000
	for _, s := range []Spec{specA, specB, specC, specD} {
		if len(s.GPUs) != 0 {
			t.Fatalf("premise: %s declares GPUs %v, this test is about a spec with RAM alone", s.ID, s.GPUs)
		}
	}

	m := NewManager(ManagerOptions{
		Policy:           allowlistPolicy(),
		Getenv:           func(string) string { return "" },
		HostRAMReserveMB: 2000,
	})
	t.Cleanup(m.Close)
	if m.measurer.Load() != nil {
		t.Fatal("premise: a VRAM measurer is installed, this test is about a host that has none")
	}
	if m.ramMeasurer.Load() != nil {
		t.Fatal("premise: a RAM measurer is installed, this test is about the regime where nothing is measured")
	}
	// A hardware sample with host RAM and nothing else: no GPU total at all.
	m.SetHostInfo(HostInfo{MemAvailableMB: 20000})
	m.Apply(Config{
		Specs: []Spec{specA, specB, specC, specD},
		Coresident: [][2]string{
			{"spec-a", "spec-b"}, {"spec-a", "spec-c"}, {"spec-b", "spec-c"},
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	running := func(id string) bool {
		st := statusFor(m, id)
		return st != nil && st.State == StateRunning
	}

	// 1. spec-a starts, then goes idle (evictable).
	_, releaseA, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning(model-a) = %v, want it admitted: 10000 MB fits an 18000 MB pool", err)
	}
	releaseA()

	// 2. spec-b fits beside it and stays busy; spec-a must not be touched.
	_, releaseB, err := m.EnsureRunning(ctx, "model-b")
	if err != nil {
		t.Fatalf("EnsureRunning(model-b) = %v, want it admitted: 10000 + 6000 MB fits an 18000 MB pool", err)
	}
	defer releaseB()
	if !running("spec-a") || !running("spec-b") {
		t.Fatalf("spec-a = %+v, spec-b = %+v, want both running: a start that fits the pool must evict nobody", statusFor(m, "spec-a"), statusFor(m, "spec-b"))
	}

	// 3. spec-c overflows the pool: the idle spec-a is the one victim.
	_, releaseC, err := m.EnsureRunning(ctx, "model-c")
	if err != nil {
		t.Fatalf("EnsureRunning(model-c) = %v, want it admitted after draining the idle spec-a", err)
	}
	defer releaseC()
	waitUntil(t, 3*time.Second, "spec-a drained to make room in the RAM pool", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateStopped
	})
	if !running("spec-b") || !running("spec-c") {
		t.Fatalf("spec-b = %+v, spec-c = %+v, want both running: only the idle process may be drained, never the busy one", statusFor(m, "spec-b"), statusFor(m, "spec-c"))
	}

	// 4. spec-a again, with the only two holders busy: it must wait, not evict.
	if _, release, err := m.EnsureRunning(ctx, "model-a"); !errors.Is(err, ErrAdmissionBlocked) {
		if err == nil {
			release()
		}
		t.Fatalf("EnsureRunning(model-a) with both holders busy = %v, want ErrAdmissionBlocked (a Wait that timed out, nothing evictable)", err)
	}
	if !running("spec-b") || !running("spec-c") {
		t.Fatalf("spec-b = %+v, spec-c = %+v, want both still running: a blocked admission must not evict", statusFor(m, "spec-b"), statusFor(m, "spec-c"))
	}

	// 5. spec-d is larger than the whole pool: terminal, and nobody is drained.
	// The sample has said 20000 available throughout, which is no longer true
	// (b and c hold 14000), and spec-a's exit is too recent for the pool to be
	// trusted for a durable verdict, so deliver the samples a real collect loop
	// would: two that show what is actually left.
	resultD := make(chan error, 1)
	go func() {
		_, release, err := m.EnsureRunning(ctx, "model-d")
		if err == nil {
			release()
		}
		resultD <- err
	}()
	m.SetHostInfo(HostInfo{MemAvailableMB: 20000 - 14000})
	m.SetHostInfo(HostInfo{MemAvailableMB: 20000 - 14000})
	select {
	case err := <-resultD:
		if !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning(model-d) = %v, want ErrNotPermitted: 20000 MB cannot fit an 18000 MB pool whatever is evicted", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("EnsureRunning(model-d) was neither refused nor admitted within 4s of two samples consistent with the running set, want the terminal ErrNotPermitted")
	}
	if st := statusFor(m, "spec-d"); st == nil || st.State != StateNotPermitted || st.LastError == nil {
		t.Fatalf("Status()[spec-d] = %+v, want not_permitted with the reason recorded", st)
	}
	if !running("spec-b") || !running("spec-c") {
		t.Fatalf("spec-b = %+v, spec-c = %+v, want both still running: a terminal refusal must not evict", statusFor(m, "spec-b"), statusFor(m, "spec-c"))
	}
}

// TestRAMOnlyHostPoolAddsBackMeasuredRAM is the measured regime of the same
// no-GPU host, end to end, and the reason the pool adds back what the managed
// processes hold. A RAM measurer reports spec-a at 10000 MB and spec-b at 6000
// MB; the host sample then says only 4000 MB is available (they hold the other
// 16000 of a 20000 MB host), with a reserve of 2000. MemAvailable already
// excludes what a and b hold, so the pool is 4000 + 16000 - 2000 = 18000 MB --
// and the genuinely free headroom is 4000 - 2000 = 2000 MB.
//
//   - A 2000 MB spec-c fits that headroom exactly and is admitted with nothing
//     evicted. A pool of plain MemAvailable - reserve (2000) would charge a
//     and b's 16000 on top of it and refuse it.
//   - A 2001 MB spec-d is one MB over the headroom; with every holder busy it
//     waits out its admission timeout and nobody is evicted.
//
// Everything is held busy and the sample never has to change, so no step depends
// on the next hardware sample arriving: the admission outcomes are
// deterministic.
func TestRAMOnlyHostPoolAddsBackMeasuredRAM(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	specA := baseSpec("spec-a", "model-a")
	specA.RAMMB = 10000
	specB := baseSpec("spec-b", "model-b")
	specB.RAMMB = 6000
	specC := baseSpec("spec-c", "model-c")
	specC.RAMMB = 2000
	specD := baseSpec("spec-d", "model-d")
	specD.RAMMB = 2001
	specD.AdmissionWaitTimeoutSeconds = 1
	specs := []Spec{specA, specB, specC, specD}
	var pairs [][2]string
	for i := range specs {
		for j := i + 1; j < len(specs); j++ {
			pairs = append(pairs, [2]string{specs[i].ID, specs[j].ID})
		}
	}

	m := NewManager(ManagerOptions{
		Policy:           allowlistPolicy(),
		Getenv:           func(string) string { return "" },
		HostRAMReserveMB: 2000,
	})
	t.Cleanup(m.Close)
	var heldMB sync.Map // child pid -> MB it holds, filled in as children start
	m.SetRAMMeasurer(func(pids []int) map[int]int {
		out := make(map[int]int, len(pids))
		for _, p := range pids {
			if mb, ok := heldMB.Load(p); ok {
				out[p] = mb.(int)
			}
		}
		return out
	})
	m.SetHostInfo(HostInfo{MemAvailableMB: 20000}) // an idle host: nothing is running yet
	m.Apply(Config{Specs: specs, Coresident: pairs})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := func(model, specID string, holdsMB int) {
		t.Helper()
		_, release, err := m.EnsureRunning(ctx, model)
		if err != nil {
			t.Fatalf("EnsureRunning(%s) = %v, want it admitted", model, err)
		}
		t.Cleanup(release) // held busy for the whole test
		st := statusFor(m, specID)
		if st == nil || st.PID == 0 {
			t.Fatalf("Status()[%s] = %+v, want a live child", specID, st)
		}
		heldMB.Store(st.PID, holdsMB)
		waitUntil(t, 5*time.Second, specID+" reports the RAM it holds", func() bool {
			st := statusFor(m, specID)
			return st != nil && st.MeasuredRAMMB == holdsMB
		})
	}
	start("model-a", "spec-a", 10000)
	start("model-b", "spec-b", 6000)

	// The host now reports what is left once a and b hold their 16000 MB.
	m.SetHostInfo(HostInfo{MemAvailableMB: 4000})

	_, releaseC, err := m.EnsureRunning(ctx, "model-c")
	if err != nil {
		t.Fatalf("EnsureRunning(model-c) = %v, want it admitted: 2000 MB fits the 2000 MB of genuinely free headroom (4000 available - 2000 reserve) once what a and b hold is added back to the pool", err)
	}
	defer releaseC()
	for _, id := range []string{"spec-a", "spec-b", "spec-c"} {
		if st := statusFor(m, id); st == nil || st.State != StateRunning {
			t.Fatalf("Status()[%s] = %+v, want running: a start that fits the free headroom must evict nobody", id, st)
		}
	}

	if _, release, err := m.EnsureRunning(ctx, "model-d"); !errors.Is(err, ErrAdmissionBlocked) {
		if err == nil {
			release()
		}
		t.Fatalf("EnsureRunning(model-d) = %v, want ErrAdmissionBlocked: 2001 MB is one over the free headroom and every holder is busy", err)
	}
	for _, id := range []string{"spec-a", "spec-b", "spec-c"} {
		if st := statusFor(m, id); st == nil || st.State != StateRunning {
			t.Fatalf("Status()[%s] = %+v, want still running: a blocked admission must not evict", id, st)
		}
	}
}

// TestRAMOnlyHostWithoutASampleIsUnconstrained is the paired case: before the
// first hardware sample there is no MemAvailable reading, the host-RAM pool is
// the UNCONSTRAINED 0, and a spec declaring an absurd RAM demand starts exactly
// as it did before RAM was an admission axis. Without it the test above could
// pass against an implementation that simply refuses every RAM-bearing spec.
func TestRAMOnlyHostWithoutASampleIsUnconstrained(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	spec := baseSpec("spec-a", "model-a")
	spec.RAMMB = 1_000_000
	m := NewManager(ManagerOptions{
		Policy:           allowlistPolicy(),
		Getenv:           func(string) string { return "" },
		HostRAMReserveMB: 2000,
	})
	t.Cleanup(m.Close)
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning(model-a) before any hardware sample = %v, want nil: no MemAvailable reading means an unconstrained pool", err)
	}
	release()
}

// --- VRAM bootstrap: the one-shot guard lives on the owner ----------------
//
// The one-shot VRAM bootstrap eviction (task 4.3) is granted by the owner and
// guarded by a single durable marker, specState.vramBootstrapDone. These tests
// pin the owner half of the guard: who the grant is offered to, what sets the
// marker, that the marker outlives the process it was earned under (the whole
// point -- a marker cleared on exit would let the exception thrash), and that
// admitAndStart burns it on the eviction and then reverts to the ADR-032 wait.

// TestVRAMBootstrapEligibility pins the grant predicate: the owner offers the
// one-shot only to an unknown-VRAM spec that has not yet resolved its bootstrap
// (no measurement captured, shot unspent) AND only on a host where a VRAM
// measurer is installed -- the exception exists to capture a measurement, so it
// never fires where none can be taken (§5.3). A known-demand spec is never
// offered it (rule 4 does not even apply to it), and neither is one already
// marked.
func TestVRAMBootstrapEligibility(t *testing.T) {
	unknown := func() Spec {
		s := baseSpec("spec-a", "model-a")
		s.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}
		return s
	}
	known := func() Spec {
		s := baseSpec("spec-a", "model-a")
		s.GPUs = []SpecGPU{{Index: 0, VRAMMB: 5000}}
		return s
	}
	cases := []struct {
		name     string
		st       *specState
		measurer bool
		want     bool
	}{
		{"unknown, unresolved, measurer installed: offered the shot", &specState{spec: unknown(), vramBootstrapDone: false}, true, true},
		{"unknown and unresolved but NO measurer: not offered (nothing to measure)", &specState{spec: unknown(), vramBootstrapDone: false}, false, false},
		{"unknown but already resolved: not offered", &specState{spec: unknown(), vramBootstrapDone: true}, true, false},
		{"known demand: never offered (rule 4 does not apply)", &specState{spec: known(), vramBootstrapDone: false}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := &owner{m: &Manager{}}
			if tc.measurer {
				o.m.SetMeasurer(func([]int) map[int]map[GPUKey]int { return nil })
			}
			if got := o.vramBootstrapEligible(tc.st); got != tc.want {
				t.Errorf("vramBootstrapEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestVRAMBootstrapMarkerSetWhenMeasured: a real VRAM measurement resolves the
// bootstrap -- the spec has a number now, so it must never spend the eviction
// shot. Both places that record a measurement (the off-owner beat via
// applyMeasurement, and the synchronous admission-time read in buildSnapshot)
// set the durable marker; a non-measurement (a measured 0, which realMeasurement
// drops) does not.
func TestVRAMBootstrapMarkerSetWhenMeasured(t *testing.T) {
	const pid = 4242

	t.Run("applyMeasurement marks a real measurement", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}
		o, st := newSnapshotOwner(spec, pid, nil)
		o.applyMeasurement(cmdMeasured{
			targets: []measureTarget{{specID: spec.ID, proc: st.proc, pid: pid}},
			byPID:   map[int]map[GPUKey]int{pid: {{Index: 0}: 7000}},
		})
		if !st.vramBootstrapDone {
			t.Error("a real VRAM measurement must resolve the bootstrap (set vramBootstrapDone)")
		}
	})

	t.Run("applyMeasurement does not mark a measured zero", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}
		o, st := newSnapshotOwner(spec, pid, nil)
		o.applyMeasurement(cmdMeasured{
			targets: []measureTarget{{specID: spec.ID, proc: st.proc, pid: pid}},
			byPID:   map[int]map[GPUKey]int{pid: {{Index: 0}: 0}}, // not a measurement (realMeasurement drops it)
		})
		if st.vramBootstrapDone {
			t.Error("a measured 0 is not a measurement and must not resolve the bootstrap")
		}
	})

	t.Run("buildSnapshot marks a measured live occupant", func(t *testing.T) {
		spec := baseSpec("spec-a", "model-a")
		spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}
		measurer := func([]int) map[int]map[GPUKey]int { return map[int]map[GPUKey]int{pid: {{Index: 0}: 7000}} }
		o, st := newSnapshotOwner(spec, pid, measurer)
		_ = o.buildSnapshot()
		if !st.vramBootstrapDone {
			t.Error("buildSnapshot's synchronous measurement must also resolve the bootstrap")
		}
	})
}

// TestVRAMBootstrapMarkerSurvivesProcessExit is the backbone of the anti-thrash
// guarantee. The marker is DURABLE: unlike the per-process measurement (which
// onProcExited clears, F2), a spent/resolved bootstrap must outlive the process
// it was earned under, or every restart would re-arm the one-shot and the
// ADR-032 thrash would be back one exit at a time. onProcExited clears the
// measurement and leaves the marker standing.
func TestVRAMBootstrapMarkerSurvivesProcessExit(t *testing.T) {
	spec := baseSpec("spec-a", "model-a")
	spec.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}}
	logs := NewLogStore(0, 0)
	o := &owner{
		m:     &Manager{},
		cfg:   Config{Specs: []Spec{spec}},
		specs: map[string]*specState{},
	}
	st := &specState{
		spec:              spec,
		state:             StateDraining,
		intentionalStop:   true, // a clean stop, so onProcExited rests it at Stopped
		measuredVRAM:      map[GPUKey]int{{Index: 0}: 7000},
		measuredRAM:       5000,
		vramBootstrapDone: true, // the shot was spent (or a measurement had landed)
		proc:              &runningProc{specID: spec.ID, pid: 4242, log: logs.newProc(spec.ID), exited: make(chan struct{})},
	}
	o.specs[spec.ID] = st

	o.onProcExited(st, nil)

	if !st.vramBootstrapDone {
		t.Error("vramBootstrapDone was cleared on exit: the one-shot would re-arm and the ADR-032 thrash would return")
	}
	// Sanity: the exit path really ran -- the per-process measurement IS cleared,
	// which is exactly what the durable marker is contrasted against.
	if st.measuredVRAM != nil || st.measuredRAM != 0 {
		t.Errorf("the per-process measurement should be cleared on exit: measuredVRAM=%v measuredRAM=%d", st.measuredVRAM, st.measuredRAM)
	}
}

// TestVRAMBootstrapOneShotBurnsMarkerThenWaits drives the whole guard through
// the owner: the first admission of a never-measured unknown-VRAM spec spends
// its one shot to evict the idle known occupant (burning the marker), and the
// very next admission against the same host is back to the ADR-032 wait -- no
// second eviction, ever.
func TestVRAMBootstrapOneShotBurnsMarkerThenWaits(t *testing.T) {
	cand := baseSpec("cand", "model-cand")
	cand.GPUs = []SpecGPU{{Index: 0, VRAMMB: 0}} // unknown demand
	cand.Pinned = true                           // wantUp without a queued waiter

	victim := baseSpec("victim", "model-victim")
	victim.GPUs = []SpecGPU{{Index: 0, VRAMMB: 5000}} // known demand

	o := &owner{
		m:            &Manager{},
		policy:       allowlistPolicy(),
		cfg:          Config{Specs: []Spec{cand, victim}},
		allowedPairs: allowPairs("cand", "victim"), // open pair: only rule 4 can act
		specs:        map[string]*specState{},
	}
	// A measurer must be installed for the bootstrap to be eligible at all: the
	// one-shot exists to capture a measurement, so it never fires where none can
	// be taken. Its return value is irrelevant here (no candidate pid is live).
	o.m.SetMeasurer(func([]int) map[int]map[GPUKey]int { return nil })
	candSt := &specState{spec: cand, state: StateStopped}
	// The victim is already Draining, so admitAndStart's beginDrain is a no-op --
	// the test needs no live child or SIGTERM, only a row in the running set.
	victimSt := &specState{spec: victim, state: StateDraining, proc: &runningProc{specID: "victim", pid: 5555}}
	o.specs["cand"] = candSt
	o.specs["victim"] = victimSt

	// First admission: the one shot fires.
	o.admitAndStart("cand")
	if !candSt.vramBootstrapDone {
		t.Fatal("the one-shot eviction must burn the marker (vramBootstrapDone)")
	}
	if candSt.proc != nil {
		t.Fatal("an Evict decision must not start the candidate")
	}
	if !contains(victimSt.drainedFor, "cand") {
		t.Errorf("the victim must record the candidate as the beneficiary of its drain, got %v", victimSt.drainedFor)
	}

	// Second admission against the same (still-draining) host: the grant is gone,
	// so rule 4 is back to the ADR-032 precedence wait -- the candidate records it
	// as its last_error and does NOT evict the occupant again.
	candSt.lastError = nil
	o.admitAndStart("cand")
	if candSt.proc != nil {
		t.Fatal("the candidate must still Wait, not start, after the shot is spent")
	}
	if candSt.lastError == nil || !strings.Contains(candSt.lastError.Message, "waits for spec victim to leave") {
		t.Errorf("after the shot the candidate must revert to the ADR-032 precedence wait, got lastError=%v", candSt.lastError)
	}
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// TestApplyConfigVendorBackfillDoesNotRelaunch is the upgrade guarantee of
// #434: a gateway from before the vendor field pushes spec GPUs without one,
// the upgraded gateway later pushes the same spec with the host's legacy
// vendor filled in. The manager's own relaunch decision (reconcileSpec) must
// see no change, so the running process is neither drained nor exec'd again.
// Counted from the child side, the stub's invocation log.
func TestApplyConfigVendorBackfillDoesNotRelaunch(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m := NewManager(ManagerOptions{
		Policy:    allowlistPolicy(),
		Getenv:    func(string) string { return "" },
		GPUVendor: GPUVendorNVIDIA, // the host's legacy vendor
	})
	t.Cleanup(m.Close)

	invocationLog := filepath.Join(t.TempDir(), "invocations.log")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = stubArgs(0, 0, 0, invocationLog)
	spec.Pinned = true
	spec.GPUs = []SpecGPU{{Index: 0}} // as pushed by a gateway before the upgrade
	m.Apply(Config{Specs: []Spec{spec}})
	waitUntil(t, 3*time.Second, "pinned spec-a running", func() bool {
		st := statusFor(m, "spec-a")
		return st != nil && st.State == StateRunning
	})
	pid := statusFor(m, "spec-a").PID

	backfilled := spec
	backfilled.GPUs = []SpecGPU{{Index: 0, Vendor: GPUVendorNVIDIA}} // the same spec after the gateway's backfill
	m.Apply(Config{Specs: []Spec{backfilled}})
	// A relaunch would drain the idle child at once and exec a new one; give
	// it the time to show.
	time.Sleep(300 * time.Millisecond)

	st := statusFor(m, "spec-a")
	if n := countInvocations(t, invocationLog); n != 1 || st == nil || st.State != StateRunning || st.PID != pid {
		t.Fatalf("an upgrade that only adds the legacy vendor relaunched: invocations %d (want 1), status %+v (want running, pid %d)", n, st, pid)
	}
}

// TestFillDetectedBudgetsSkipsAppleKeysOnly: an Apple GPU's "total" is not a
// ceiling (see fillDetectedBudgets), so it gets no detected budget -- but that
// is a property of the Apple GPU, not of the host: an NVIDIA card on the same
// host keeps its detected budget.
func TestFillDetectedBudgetsSkipsAppleKeysOnly(t *testing.T) {
	nv0 := GPUKey{Vendor: GPUVendorNVIDIA, Index: 0}
	apple0 := GPUKey{Vendor: GPUVendorApple, Index: 0}
	got := snapshotBudgets(t, nil, &HostInfo{GPUTotalsMB: map[GPUKey]int{nv0: 11264, apple0: 65536}}, 1024)
	if want := map[GPUKey]int{nv0: 11264 - 1024}; !reflect.DeepEqual(got, want) {
		t.Errorf("Budgets = %v, want %v (detected NVIDIA budget, none for the Apple GPU)", got, want)
	}
}

// TestPartialReadingKeepsSpecVendorsMixed: a first reading that missed a
// vendor (a cold nvidia-smi left only AMD in the totals and the Vulkan map)
// must not make a real NVIDIA+AMD host look single-vendor for a spec that
// names an NVIDIA card: the spec's own GPU keys prove that vendor, so a
// Vulkan spec on nvidia:0 is refused rather than guessed.
func TestPartialReadingKeepsSpecVendorsMixed(t *testing.T) {
	skipOnWindows(t)
	amdOnly := HostInfo{
		GPUTotalsMB: map[GPUKey]int{{GPUVendorAMD, 0}: 16000},
		Vulkan:      VulkanMap{Ordinals: map[GPUKey]int{{GPUVendorAMD, 0}: 0}, DeviceCount: 2},
	}
	for _, tc := range []struct {
		name     string
		inject   bool
		wantCode string
	}{
		{"env injection", true, codeVulkanMappingUnavailable},
		{"no injection", false, codeVulkanVisibleDevicesRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shrinkTimings(t)
			m := NewManager(ManagerOptions{
				Policy:     allowlistPolicy(),
				Getenv:     func(string) string { return "" },
				GPUVendor:  GPUVendorNVIDIA,
				GPUVendors: GPUVendors{GPUVendorNVIDIA, GPUVendorAMD},
			})
			t.Cleanup(m.Close)
			m.SetHostInfo(amdOnly)
			spec := baseSpec("spec-a", "model-a")
			spec.GPUs = []SpecGPU{{Index: 0, Vendor: GPUVendorNVIDIA, VRAMMB: 1}}
			spec.DeviceBackend = "vulkan"
			spec.SetVisibleDevices = tc.inject
			m.Apply(Config{Specs: []Spec{spec}})

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, _, err := m.EnsureRunning(ctx, "model-a"); !errors.Is(err, ErrNotPermitted) {
				t.Fatalf("EnsureRunning error = %v, want ErrNotPermitted", err)
			}
			if st := statusFor(m, "spec-a"); st == nil || st.LastError == nil || st.LastError.Code != tc.wantCode {
				t.Fatalf("Status()[spec-a] = %+v, want last_error code %s", st, tc.wantCode)
			}
		})
	}

	// A Vulkan RPC member on nvidia:0 is pinned through the Vulkan map as on
	// a mixed host, so the missing ordinal refuses it too.
	o := &owner{m: &Manager{}, gpuVendor: GPUVendorNVIDIA, gpuVendors: GPUVendors{GPUVendorNVIDIA, GPUVendorAMD}}
	o.m.SetHostInfo(amdOnly)
	member := Spec{Kind: SpecKindRPCServer, DeviceBackend: "vulkan", GPUs: []SpecGPU{{Index: 0, Vendor: GPUVendorNVIDIA}}}
	var pe *GPUPlanError
	if _, err := o.memberDevicePlan(member); !errors.As(err, &pe) || pe.Code != codeVulkanMappingUnavailable {
		t.Fatalf("member plan err = %v, want %s", err, codeVulkanMappingUnavailable)
	}
}

// TestManagerMirrorEnvReachesChild: ManagerOptions.MirrorEnv's entries reach
// a native child on the real Apply -> EnsureRunning -> exec path.
func TestManagerMirrorEnvReachesChild(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)

	envLog := filepath.Join(t.TempDir(), "env")
	spec := baseSpec("spec-a", "model-a")
	spec.Args = visibleDevicesStubArgs(envLog, "PIP_INDEX_URL")
	mirror := &targetMirrorEnv{}
	m := NewManager(ManagerOptions{
		Policy:    allowlistPolicy(),
		Getenv:    func(string) string { return "" },
		MirrorEnv: mirror.env,
	})
	t.Cleanup(m.Close)
	m.Apply(Config{Specs: []Spec{spec}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, "model-a")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer release()
	if got, want := readEnvLog(t, envLog), "set:http://127.0.0.1:7480/pypi/simple/"; got != want {
		t.Errorf("child read PIP_INDEX_URL as %q, want %q", got, want)
	}
	if got := mirror.asked(); !slices.Equal(got, []string{"native"}) {
		t.Errorf("MirrorEnv targets = %q, want [native]", got)
	}
}

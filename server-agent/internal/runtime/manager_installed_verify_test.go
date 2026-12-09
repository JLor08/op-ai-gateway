// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"context"
	"errors"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// goroutineID is the calling goroutine's id, read from its stack header
// ("goroutine N [running]:"). Test use only.
func goroutineID() int64 {
	var buf [64]byte
	n := goruntime.Stack(buf[:], false)
	f := strings.Fields(string(buf[:n]))
	if len(f) < 2 {
		return -1
	}
	id, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return -1
	}
	return id
}

// loopVerifier is an installed-binary verifier for one path. Its warm check
// is cold until a full verification has succeeded (or always, with churn),
// and it records the goroutine it is called on: Permit calls it on the
// manager's event loop, so that goroutine is the loop. VerifyInstalledBinary
// panics when called from the loop.
type loopVerifier struct {
	path string

	mu         sync.Mutex
	loop       map[int64]bool // goroutines the warm check ran on
	warm       bool
	churn      bool // every warm check misses
	deleted    bool // a delete has marked the package: not installed
	verifies   int
	warmChecks int
	verifyErr  error
	delay      time.Duration
	onVerify   func(*loopVerifier) // runs inside the verification, unlocked
	started    chan struct{}       // closed when the first verification begins
	startOnce  sync.Once
}

func newLoopVerifier(path string) *loopVerifier {
	return &loopVerifier{path: path, loop: map[int64]bool{}, started: make(chan struct{})}
}

func (v *loopVerifier) CheckInstalledBinaryWarm(p string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loop[goroutineID()] = true
	v.warmChecks++
	if p != v.path || v.deleted {
		return false, nil
	}
	if !v.warm || v.churn {
		return true, ErrVerificationCold
	}
	return true, nil
}

func (v *loopVerifier) VerifyInstalledBinary(p string) (bool, error) {
	v.mu.Lock()
	if v.loop[goroutineID()] {
		v.mu.Unlock()
		panic("VerifyInstalledBinary called on the manager's event loop")
	}
	v.verifies++
	delay, hook, verr := v.delay, v.onVerify, v.verifyErr
	v.mu.Unlock()
	v.startOnce.Do(func() { close(v.started) })
	time.Sleep(delay)
	if hook != nil {
		hook(v)
	}
	if p != v.path {
		return false, nil
	}
	if verr != nil {
		return true, verr
	}
	v.mu.Lock()
	v.warm = true
	v.mu.Unlock()
	return true, nil
}

func (v *loopVerifier) counts() (verifies, warmChecks int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.verifies, v.warmChecks
}

// installedPolicy permits only what the verifier calls installed (an empty
// allowlist).
func installedPolicy(v InstalledBinaryVerifier) LocalPolicy {
	return LocalPolicy{InstalledBinaries: v}
}

func ensure(t *testing.T, m *Manager, model string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, model)
	if err == nil {
		release()
	}
	return err
}

// TestPermitNeverHashesOnLoop: a cold start of an installed binary verifies
// it once, off the event loop, and then runs.
func TestPermitNeverHashesOnLoop(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	v := newLoopVerifier(stubchildPath)
	m := newTestManager(t, installedPolicy(v))
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
		t.Fatalf("status = %+v, want running", st)
	}
	if n, _ := v.counts(); n != 1 {
		t.Fatalf("off-loop verifications = %d, want 1", n)
	}
	// Warm now: a restart verifies nothing more.
	m.Apply(Config{})
	waitUntil(t, 5*time.Second, "spec removed", func() bool { return statusFor(m, "spec-a") == nil })
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("warm EnsureRunning: %v", err)
	}
	if n, _ := v.counts(); n != 1 {
		t.Fatalf("a warm start verified again (%d)", n)
	}
}

// TestColdVerifyFailureNotPermitted: an off-loop verification that fails
// refuses the start with the failure class and no path.
func TestColdVerifyFailureNotPermitted(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	v := newLoopVerifier(stubchildPath)
	v.verifyErr = classErr{"changed: " + stubchildPath, "file changed"}
	m := newTestManager(t, installedPolicy(v))
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	st := statusFor(m, "spec-a")
	want := "runtime: installed binary failed verification (runtime_allow_installed_binaries): file changed"
	if st == nil || st.State != StateNotPermitted || st.LastError == nil || st.LastError.Message != want {
		t.Fatalf("status = %+v, want not_permitted %q", st, want)
	}
}

// TestDeleteDuringVerifyRefusesStart: a delete marks the package while it is
// being verified; the warm check made in the start's own turn sees the mark,
// so the start is refused as not in the allowlist.
func TestDeleteDuringVerifyRefusesStart(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	v := newLoopVerifier(stubchildPath)
	v.onVerify = func(v *loopVerifier) {
		v.mu.Lock()
		v.deleted = true
		v.mu.Unlock()
	}
	m := newTestManager(t, installedPolicy(v))
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted || st.LastError == nil ||
		!strings.Contains(st.LastError.Message, "is not in the allowed-binaries list") {
		t.Fatalf("status = %+v, want the not-in-the-list refusal", st)
	}
	if n, _ := v.counts(); n != 1 {
		t.Fatalf("verifications = %d, want 1", n)
	}
}

// TestLoopStaysResponsiveDuringColdVerify: a slow verification does not hold
// the event loop.
func TestLoopStaysResponsiveDuringColdVerify(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	v := newLoopVerifier(stubchildPath)
	v.delay = 2 * time.Second
	m := newTestManager(t, installedPolicy(v))
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	done := make(chan error, 1)
	go func() { done <- ensure(t, m, "model-a") }()
	select {
	case <-v.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the verification never started")
	}
	begin := time.Now()
	m.ResolveAddress("model-a")
	if d := time.Since(begin); d > 100*time.Millisecond {
		t.Fatalf("ResolveAddress took %s during the verification, want <= 100ms", d)
	}
	if err := <-done; err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
}

// TestColdAfterVerifyTwiceNotPermitted pins the controller's ruling: a warm
// check that misses again right after a successful verification asks for
// exactly one more verification, and a second such miss in a row refuses
// the start as "file changed" instead of verifying forever.
func TestColdAfterVerifyTwiceNotPermitted(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	// Restored after the manager's Close (cleanups run last-registered
	// first), as the owner reads it.
	origInterval := notPermittedRetryInterval
	notPermittedRetryInterval = 100 * time.Millisecond
	t.Cleanup(func() { notPermittedRetryInterval = origInterval })
	v := newLoopVerifier(stubchildPath)
	v.churn = true
	m := newTestManager(t, installedPolicy(v))
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	st := statusFor(m, "spec-a")
	want := "runtime: installed binary failed verification (runtime_allow_installed_binaries): file changed"
	if st == nil || st.State != StateNotPermitted || st.LastError == nil || st.LastError.Message != want {
		t.Fatalf("status = %+v, want not_permitted %q", st, want)
	}
	if n, _ := v.counts(); n != 2 {
		t.Fatalf("verifications = %d, want 2", n)
	}
	// Once the package settles, a later start goes through.
	v.mu.Lock()
	v.churn = false
	v.mu.Unlock()
	waitUntil(t, 5*time.Second, "a later start runs", func() bool {
		return ensure(t, m, "model-a") == nil
	})
}

// TestInstalledVerifyOnePerBinary: instances waiting on one binary share a
// single verification.
func TestInstalledVerifyOnePerBinary(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	v := newLoopVerifier(stubchildPath)
	v.delay = 300 * time.Millisecond
	m := newTestManager(t, installedPolicy(v))
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a"), baseSpec("spec-b", "model-b")}})
	errs := make(chan error, 2)
	for _, model := range []string{"model-a", "model-b"} {
		go func() { errs <- ensure(t, m, model) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("EnsureRunning: %v", err)
		}
	}
	if n, _ := v.counts(); n != 1 {
		t.Fatalf("verifications = %d, want 1", n)
	}
}

// TestInstalledVerifyBurstRefusedAtOnce: a burst instance never waits for a
// verification -- it is refused at once with ErrInstanceNoCapacity and leaves
// no row behind -- while the verification it needs is started, so a later
// attempt finds the cache warm.
func TestInstalledVerifyBurstRefusedAtOnce(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	v := newLoopVerifier(stubchildPath)
	v.delay = 300 * time.Millisecond
	m := newTestManager(t, installedPolicy(v))
	spec := baseSpec("S", "m")
	spec.Replicable = true
	spec.RAMMB = 64
	m.Apply(Config{Specs: []Spec{spec}})
	begin := time.Now()
	if err := ensure(t, m, "m#1"); !errors.Is(err, ErrInstanceNoCapacity) {
		t.Fatalf("EnsureRunning(m#1) = %v, want ErrInstanceNoCapacity", err)
	}
	if d := time.Since(begin); d > 200*time.Millisecond {
		t.Fatalf("the refusal took %s; a burst refusal must not wait for the verification", d)
	}
	if st := instanceStatus(m, "S", 1); st != nil {
		t.Fatalf("instance-1 row = %+v, want none", st)
	}
	waitUntil(t, 5*time.Second, "the verification the burst asked for", func() bool {
		n, _ := v.counts()
		v.mu.Lock()
		defer v.mu.Unlock()
		return n == 1 && v.warm
	})
}

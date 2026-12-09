// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/wslentry"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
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

// fakeClock is a settable clock shared by the policy and the verifier stub.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// stubResult is the stub's record of its last successful off-loop check.
type stubResult struct {
	at    time.Time // when the check ended (the ledger's verifiedAt)
	entry int       // the entry point's identity the check saw, before checking
}

// loopVerifier is an installed-binary verifier for one path, modelled on the
// ledger. The entry-point check (the only one Permit makes) records the
// goroutine it runs on -- the manager's event loop -- and both off-loop
// checks panic when called from it. The warm check succeeds once the hash
// cache is warm (after a full verification); each successful off-loop
// check records a result: its end time and the entry point's identity as it
// saw it before checking.
type loopVerifier struct {
	path  string
	clock *fakeClock

	mu          sync.Mutex
	loop        map[int64]bool // goroutines the entry-point check ran on
	cacheWarm   bool
	deleted     bool // a delete has marked the package: not installed
	entry       int  // the entry point's current identity
	result      *stubResult
	entryChecks int
	warms       int
	verifies    int
	verifyErr   error
	delay       time.Duration
	took        time.Duration       // a full verification advances the fake clock by this much
	block       chan struct{}       // when set, a full verification waits for it to close
	onVerify    func(*loopVerifier) // runs inside a full verification, before it decides
	onCheck     func(*loopVerifier) // runs after any successful off-loop check
	onWarm      func()              // runs as a warm check begins
	started     chan struct{}       // closed when the first full verification begins
	startOnce   sync.Once
	returned    chan struct{} // closed when the first full verification returns
	returnOnce  sync.Once

	// The WSL entry point the stub answers for (empty: none), and its
	// state: the end of the last successful off-loop verification, the
	// calls, the next verification's failure and a gate it waits on.
	wslDistro   string
	wslPath     string
	wslResult   *time.Time
	wslChecks   int
	wslVerifies int
	wslErr      error
	wslBlock    chan struct{}
}

func (v *loopVerifier) CheckInstalledWSLWarm(distro, p string) (bool, time.Time, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loop[goroutineID()] = true
	v.wslChecks++
	if v.wslPath == "" || distro != v.wslDistro || p != v.wslPath || v.deleted {
		return false, time.Time{}, nil
	}
	if v.wslResult == nil {
		return true, time.Time{}, ErrVerificationCold
	}
	return true, *v.wslResult, nil
}

func (v *loopVerifier) VerifyInstalledWSL(distro, p string) (bool, error) {
	v.mu.Lock()
	v.offLoopLocked("VerifyInstalledWSL")
	v.wslVerifies++
	block, verr := v.wslBlock, v.wslErr
	v.mu.Unlock()
	if block != nil {
		<-block
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.wslPath == "" || distro != v.wslDistro || p != v.wslPath || v.deleted {
		return false, nil
	}
	if verr != nil {
		v.wslResult = nil
		return true, verr
	}
	now := v.clock.Now()
	v.wslResult = &now
	return true, nil
}

// wslCalls returns the WSL entry-point checks and verifications.
func (v *loopVerifier) wslCalls() (checks, verifies int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.wslChecks, v.wslVerifies
}

func newLoopVerifier(path string, clock *fakeClock) *loopVerifier {
	return &loopVerifier{path: path, clock: clock, loop: map[int64]bool{}, started: make(chan struct{}), returned: make(chan struct{})}
}

func (v *loopVerifier) CheckInstalledEntrypoint(p string) (bool, time.Time, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loop[goroutineID()] = true
	v.entryChecks++
	if p != v.path || v.deleted {
		return false, time.Time{}, nil
	}
	switch {
	case v.result == nil:
		return true, time.Time{}, ErrVerificationCold
	case v.result.entry != v.entry:
		return true, v.result.at, ErrEntrypointChanged
	}
	return true, v.result.at, nil
}

// offLoop panics when called on a goroutine the entry-point check ran on.
// Caller holds mu.
func (v *loopVerifier) offLoopLocked(what string) {
	if v.loop[goroutineID()] {
		v.mu.Unlock()
		panic(what + " called on the manager's event loop")
	}
}

func (v *loopVerifier) CheckInstalledBinaryWarm(p string) (bool, error) {
	v.mu.Lock()
	v.offLoopLocked("CheckInstalledBinaryWarm")
	v.warms++
	if onWarm := v.onWarm; onWarm != nil {
		v.mu.Unlock()
		onWarm()
		v.mu.Lock()
	}
	if p != v.path || v.deleted {
		v.mu.Unlock()
		return false, nil
	}
	if !v.cacheWarm {
		v.mu.Unlock()
		return true, ErrVerificationCold
	}
	v.result = &stubResult{at: v.clock.Now(), entry: v.entry}
	hook := v.onCheck
	v.mu.Unlock()
	if hook != nil {
		hook(v)
	}
	return true, nil
}

func (v *loopVerifier) VerifyInstalledBinary(p string) (bool, error) {
	v.mu.Lock()
	v.offLoopLocked("VerifyInstalledBinary")
	v.verifies++
	entry := v.entry
	delay, took, block, onVerify, verr := v.delay, v.took, v.block, v.onVerify, v.verifyErr
	v.mu.Unlock()
	v.clock.Advance(took)
	defer v.returnOnce.Do(func() { close(v.returned) })
	v.startOnce.Do(func() { close(v.started) })
	time.Sleep(delay)
	if block != nil {
		<-block
	}
	if onVerify != nil {
		onVerify(v)
	}
	v.mu.Lock()
	if p != v.path || v.deleted {
		v.mu.Unlock()
		return false, nil
	}
	if verr != nil {
		v.result = nil
		v.mu.Unlock()
		return true, verr
	}
	v.cacheWarm = true
	v.result = &stubResult{at: v.clock.Now(), entry: entry}
	hook := v.onCheck
	v.mu.Unlock()
	if hook != nil {
		hook(v)
	}
	return true, nil
}

func (v *loopVerifier) set(f func(v *loopVerifier)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f(v)
}

// offLoopChecks returns the warm and full check counts.
func (v *loopVerifier) offLoopChecks() (warms, verifies int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.warms, v.verifies
}

// installedPolicy permits only what the verifier calls installed (an empty
// allowlist), on clock.
func installedPolicy(v InstalledBinaryVerifier, clock *fakeClock) LocalPolicy {
	p := LocalPolicy{InstalledBinaries: v}
	if clock != nil {
		p.now = clock.Now
	}
	return p
}

// ensureWithin is EnsureRunning bounded by d, releasing at once.
func ensureWithin(t *testing.T, m *Manager, model string, d time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	_, release, err := m.EnsureRunning(ctx, model)
	if err == nil {
		release()
	}
	return err
}

func ensure(t *testing.T, m *Manager, model string) error {
	t.Helper()
	return ensureWithin(t, m, model, 8*time.Second)
}

// restart removes spec's row and applies it again, so the next ensure is a
// fresh start.
func restart(t *testing.T, m *Manager, specs ...Spec) {
	t.Helper()
	m.Apply(Config{})
	waitUntil(t, 5*time.Second, "specs removed", func() bool { return len(m.Status()) == 0 })
	m.Apply(Config{Specs: specs})
}

func newInstalledManager(t *testing.T) (*Manager, *loopVerifier, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	v := newLoopVerifier(stubchildPath, clock)
	return newTestManager(t, installedPolicy(v, clock)), v, clock
}

const fileChangedRefusal = "runtime: installed binary failed verification (runtime_allow_installed_binaries): file changed"

// TestPermitNeverHashesOnLoop: a cold start of an installed binary verifies
// it once, off the event loop, and then runs.
func TestPermitNeverHashesOnLoop(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
		t.Fatalf("status = %+v, want running", st)
	}
	if warms, verifies := v.offLoopChecks(); warms != 1 || verifies != 1 {
		t.Fatalf("off-loop checks: warm %d, full %d; want 1, 1 (the warm check found the cache cold)", warms, verifies)
	}
}

// TestLoopNeverWalksTree: both off-loop checks panic on the event loop; a
// cold start, a warm start and a burst of wakes while a check is in flight
// all end correctly, with the loop making entry-point checks only.
func TestLoopNeverWalksTree(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, clock := newInstalledManager(t)
	a, b := baseSpec("spec-a", "model-a"), baseSpec("spec-b", "model-b")
	m.Apply(Config{Specs: []Spec{a}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("cold start: %v", err)
	}
	// A warm start: the result has aged out, the cache is warm.
	clock.Advance(installedVerifyFreshness + time.Second)
	restart(t, m, a)
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("warm start: %v", err)
	}
	if warms, verifies := v.offLoopChecks(); warms != 2 || verifies != 1 {
		t.Fatalf("off-loop checks: warm %d, full %d; want 2, 1", warms, verifies)
	}
	// A burst of wakes while a full verification is in flight: Apply after
	// Apply and a second spec's request, each asking every waiting spec.
	clock.Advance(installedVerifyFreshness + time.Second)
	block := make(chan struct{})
	v.set(func(v *loopVerifier) { v.cacheWarm, v.block = false, block })
	restart(t, m, a, b)
	errs := make(chan error, 2)
	for _, model := range []string{"model-a", "model-b"} {
		go func() { errs <- ensure(t, m, model) }()
	}
	waitUntil(t, 5*time.Second, "the full verification to start", func() bool {
		_, n := v.offLoopChecks()
		return n == 2
	})
	for i := range 20 {
		m.Apply(Config{ETag: strconv.Itoa(i), Specs: []Spec{a, b}})
		_ = m.Status()
	}
	close(block)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("start after the burst: %v", err)
		}
	}
	if _, verifies := v.offLoopChecks(); verifies != 2 {
		t.Fatalf("full verifications = %d, want 2 (one per cold period, shared by both specs)", verifies)
	}
}

// TestFreshResultStartsWithoutWalk: a start within installedVerifyFreshness
// of a successful check makes neither off-loop check.
func TestFreshResultStartsWithoutWalk(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, clock := newInstalledManager(t)
	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("cold start: %v", err)
	}
	w0, f0 := v.offLoopChecks()
	clock.Advance(installedVerifyFreshness - time.Second)
	restart(t, m, spec)
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("fresh start: %v", err)
	}
	if w, f := v.offLoopChecks(); w != w0 || f != f0 {
		t.Fatalf("a fresh start ran off-loop checks: warm %d->%d, full %d->%d", w0, w, f0, f)
	}
}

// TestStaleResultReverifies: once the result is older than
// installedVerifyFreshness, the next start makes one off-loop warm check
// (no hashing: the cache is warm) and starts.
func TestStaleResultReverifies(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, clock := newInstalledManager(t)
	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("cold start: %v", err)
	}
	w0, f0 := v.offLoopChecks()
	clock.Advance(31 * time.Second)
	restart(t, m, spec)
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("stale start: %v", err)
	}
	if w, f := v.offLoopChecks(); w != w0+1 || f != f0 {
		t.Fatalf("stale start: warm %d->%d, full %d->%d; want one warm check, no full one", w0, w, f0, f)
	}
	if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
		t.Fatalf("status = %+v, want running", st)
	}
}

// TestEntrypointChangedAfterVerify pins the controller's ruling: an entry
// point replaced between a successful check and the start asks for exactly
// one more check; replaced again, the start is refused as "file changed"
// instead of checking forever.
func TestEntrypointChangedAfterVerify(t *testing.T) {
	skipOnWindows(t)
	t.Run("once", func(t *testing.T) {
		shrinkTimings(t)
		m, v, _ := newInstalledManager(t)
		replaced := false
		v.set(func(v *loopVerifier) {
			v.onCheck = func(v *loopVerifier) {
				v.set(func(v *loopVerifier) {
					if !replaced {
						replaced = true
						v.entry++
					}
				})
			}
		})
		m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
		if err := ensure(t, m, "model-a"); err != nil {
			t.Fatalf("EnsureRunning: %v", err)
		}
		if w, f := v.offLoopChecks(); w != 2 || f != 1 {
			t.Fatalf("off-loop checks: warm %d, full %d; want 2, 1 (cold warm, full, one more warm)", w, f)
		}
	})
	t.Run("twice", func(t *testing.T) {
		shrinkTimings(t)
		// Restored after the manager's Close (cleanups run last-registered
		// first), as the owner reads it.
		origInterval := notPermittedRetryInterval
		notPermittedRetryInterval = 100 * time.Millisecond
		t.Cleanup(func() { notPermittedRetryInterval = origInterval })
		m, v, _ := newInstalledManager(t)
		v.set(func(v *loopVerifier) {
			v.onCheck = func(v *loopVerifier) { v.set(func(v *loopVerifier) { v.entry++ }) }
		})
		m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
		if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
		}
		st := statusFor(m, "spec-a")
		if st == nil || st.State != StateNotPermitted || st.LastError == nil || st.LastError.Message != fileChangedRefusal {
			t.Fatalf("status = %+v, want not_permitted %q", st, fileChangedRefusal)
		}
		w, f := v.offLoopChecks()
		if f != 1 || w != 2 {
			t.Fatalf("off-loop checks: warm %d, full %d; want 2, 1", w, f)
		}
		// Once the entry point settles, a later start goes through. Each
		// try is bounded well inside the poll's own deadline.
		v.set(func(v *loopVerifier) { v.onCheck = nil })
		waitUntil(t, 10*time.Second, "a later start runs", func() bool {
			return ensureWithin(t, m, "model-a", time.Second) == nil
		})
	})
}

// TestDeleteMarkBeatsFreshResult: a delete mark refuses a start however fresh
// the package's result, with no off-loop check.
func TestDeleteMarkBeatsFreshResult(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	spec := baseSpec("spec-a", "model-a")
	m.Apply(Config{Specs: []Spec{spec}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("cold start: %v", err)
	}
	w0, f0 := v.offLoopChecks()
	v.set(func(v *loopVerifier) { v.deleted = true })
	restart(t, m, spec)
	if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted || st.LastError == nil || !strings.Contains(st.LastError.Message, "is not in the allowed-binaries list") {
		t.Fatalf("status = %+v, want the not-in-the-list refusal", st)
	}
	if w, f := v.offLoopChecks(); w != w0 || f != f0 {
		t.Fatalf("a marked package was checked off the loop: warm %d->%d, full %d->%d", w0, w, f0, f)
	}
}

// TestColdVerifyFailureNotPermitted: an off-loop verification that fails
// refuses the start with the failure class and no path.
func TestColdVerifyFailureNotPermitted(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	v.set(func(v *loopVerifier) { v.verifyErr = classErr{"changed: " + stubchildPath, "file changed"} })
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted || st.LastError == nil || st.LastError.Message != fileChangedRefusal {
		t.Fatalf("status = %+v, want not_permitted %q", st, fileChangedRefusal)
	}
}

// TestDeleteDuringVerifyRefusesStart: a delete marks the package while it is
// being verified; the entry-point check made in the start's own turn sees
// the mark, so the start is refused as not in the allowlist.
func TestDeleteDuringVerifyRefusesStart(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	v.set(func(v *loopVerifier) {
		v.onVerify = func(v *loopVerifier) { v.set(func(v *loopVerifier) { v.deleted = true }) }
	})
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	st := statusFor(m, "spec-a")
	if st == nil || st.State != StateNotPermitted || st.LastError == nil ||
		!strings.Contains(st.LastError.Message, "is not in the allowed-binaries list") {
		t.Fatalf("status = %+v, want the not-in-the-list refusal", st)
	}
}

// TestLoopStaysResponsiveDuringColdVerify: a slow verification does not hold
// the event loop.
func TestLoopStaysResponsiveDuringColdVerify(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	v.set(func(v *loopVerifier) { v.delay = 2 * time.Second })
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

// TestInstalledVerifyOnePerBinary: instances waiting on one binary share a
// single verification.
func TestInstalledVerifyOnePerBinary(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	v.set(func(v *loopVerifier) { v.delay = 300 * time.Millisecond })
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
	if _, f := v.offLoopChecks(); f != 1 {
		t.Fatalf("verifications = %d, want 1", f)
	}
}

// TestInstalledVerifyBurstRefusedAtOnce: a burst instance never waits for a
// verification -- it is refused at once with ErrInstanceNoCapacity and leaves
// no row behind -- while the verification it needs is started, so a later
// attempt finds the result fresh.
func TestInstalledVerifyBurstRefusedAtOnce(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	v.set(func(v *loopVerifier) { v.delay = 300 * time.Millisecond })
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
		_, f := v.offLoopChecks()
		v.mu.Lock()
		defer v.mu.Unlock()
		return f == 1 && v.result != nil
	})
}

// TestCloseDuringInstalledVerify: Close returns while a verification blocks;
// the verification's late answer is dropped without a panic.
func TestCloseDuringInstalledVerify(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	clock := newFakeClock()
	v := newLoopVerifier(stubchildPath, clock)
	block := make(chan struct{})
	v.set(func(v *loopVerifier) { v.block = block })
	m := NewManager(ManagerOptions{Policy: installedPolicy(v, clock), Getenv: func(string) string { return "" }})
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	done := make(chan error, 1)
	go func() { done <- ensure(t, m, "model-a") }()
	<-v.started
	closed := make(chan struct{})
	go func() { m.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the blocked verification")
	}
	if err := <-done; err == nil {
		t.Fatal("EnsureRunning succeeded on a closed manager")
	}
	close(block)
	select {
	case <-v.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the verification never returned")
	}
}

// TestCloseSkipsFullVerify: a manager closed while the warm check runs does
// not go on to the full hash -- nothing would start any more.
func TestCloseSkipsFullVerify(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	clock := newFakeClock()
	v := newLoopVerifier(stubchildPath, clock)
	m := NewManager(ManagerOptions{Policy: installedPolicy(v, clock), Getenv: func(string) string { return "" }})
	closed := make(chan struct{})
	v.set(func(v *loopVerifier) { v.onWarm = func() { m.Close(); close(closed) } })
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); err == nil {
		t.Fatal("EnsureRunning succeeded on a closed manager")
	}
	<-closed
	// The full verification would follow the cold warm check at once; an
	// absence needs a bound.
	select {
	case <-v.started:
		t.Fatal("the full verification ran after Close")
	case <-time.After(200 * time.Millisecond):
	}
}

// TestSpecChangedOrRemovedMidVerify: a verification whose spec was removed,
// or changed to another binary, while it ran is ignored, and its in-flight
// mark is cleared, so a later start checks again.
func TestSpecChangedOrRemovedMidVerify(t *testing.T) {
	skipOnWindows(t)
	t.Run("removed", func(t *testing.T) {
		shrinkTimings(t)
		m, v, clock := newInstalledManager(t)
		block := make(chan struct{})
		v.set(func(v *loopVerifier) { v.block = block })
		spec := baseSpec("spec-a", "model-a")
		m.Apply(Config{Specs: []Spec{spec}})
		done := make(chan error, 1)
		go func() { done <- ensure(t, m, "model-a") }()
		<-v.started
		m.Apply(Config{})
		if err := <-done; err == nil {
			t.Fatal("EnsureRunning succeeded for a removed spec")
		}
		close(block)
		<-v.returned
		// The answer lands on a table without the spec. Once its result has
		// aged, a new start must check again (the in-flight mark is gone).
		waitUntil(t, 5*time.Second, "the answer handled", func() bool { return statusFor(m, "spec-a") == nil })
		clock.Advance(installedVerifyFreshness + time.Second)
		w0, _ := v.offLoopChecks()
		m.Apply(Config{Specs: []Spec{spec}})
		waitUntil(t, 10*time.Second, "a new start runs", func() bool {
			return ensureWithin(t, m, "model-a", time.Second) == nil
		})
		if w, _ := v.offLoopChecks(); w <= w0 {
			t.Fatalf("the new start made no off-loop check (warm %d -> %d)", w0, w)
		}
	})
	t.Run("changed", func(t *testing.T) {
		shrinkTimings(t)
		// Another binary, allowlisted outright.
		other := filepath.Join(t.TempDir(), "stubchild-copy")
		data, err := os.ReadFile(stubchildPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(other, data, 0o755); err != nil {
			t.Fatal(err)
		}
		handled := make(chan string, 4)
		installedVerifiedHook = func(key string) { handled <- key }
		t.Cleanup(func() { installedVerifiedHook = nil }) // after Close: registered first
		clock := newFakeClock()
		v := newLoopVerifier(stubchildPath, clock)
		block := make(chan struct{})
		v.set(func(v *loopVerifier) { v.block = block })
		pol := installedPolicy(v, clock)
		pol.AllowedBinaries = []string{other}
		m := newTestManager(t, pol)
		spec := baseSpec("spec-a", "model-a")
		m.Apply(Config{Specs: []Spec{spec}})
		go func() { _ = ensure(t, m, "model-a") }()
		<-v.started
		changed := spec
		changed.Binary = other
		m.Apply(Config{ETag: "v2", Specs: []Spec{changed}})
		if err := ensure(t, m, "model-a"); err != nil {
			t.Fatalf("the changed spec: %v", err)
		}
		close(block)
		select {
		case key := <-handled:
			if key != stubchildPath {
				t.Fatalf("handled answer for %q", key)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the late answer was never handled")
		}
		// The late answer for the old binary left the running spec alone.
		if st := statusFor(m, "spec-a"); st == nil || st.State != StateRunning {
			t.Fatalf("status = %+v, want running", st)
		}
	})
}

// TestLongCheckStillStarts: a check that takes longer than
// installedVerifyFreshness still lets the start it was made for go ahead on
// its wake (freshness runs from the check's end), with no further check.
func TestLongCheckStillStarts(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _ := newInstalledManager(t)
	v.set(func(v *loopVerifier) { v.took = installedVerifyFreshness + 10*time.Second })
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if w, f := v.offLoopChecks(); w != 1 || f != 1 {
		t.Fatalf("off-loop checks: warm %d, full %d; want 1, 1 (no check after the long one)", w, f)
	}
}

// TestChangesSeparatedByAgingAreNotConsecutive: change, then a result that
// merely aged, then a change again is not two changes in a row -- the start
// goes ahead once the entry point holds still.
func TestChangesSeparatedByAgingAreNotConsecutive(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, clock := newInstalledManager(t)
	n := 0
	v.set(func(v *loopVerifier) {
		v.onCheck = func(v *loopVerifier) {
			n++
			switch n {
			case 1, 3:
				v.set(func(v *loopVerifier) { v.entry++ })
			case 2:
				clock.Advance(installedVerifyFreshness + time.Second)
			}
		}
	})
	m.Apply(Config{Specs: []Spec{baseSpec("spec-a", "model-a")}})
	if err := ensure(t, m, "model-a"); err != nil {
		t.Fatalf("EnsureRunning = %v, want a start", err)
	}
	if w, f := v.offLoopChecks(); w+f != 5 || f != 1 {
		// warm (cold cache), full, then three warm checks: after the
		// change, after the aging, after the second change.
		t.Fatalf("off-loop checks: warm %d, full %d; want 4, 1", w, f)
	}
}

// newInstalledWSLManager is a manager whose only way to start a WSL spec is
// an installed entry point: no wsl:// allowlist entry, the verifier stub
// answering for stubchild in the test distro, and the fake wsl.exe.
func newInstalledWSLManager(t *testing.T) (*Manager, *loopVerifier, *fakeClock, *fakeWSL) {
	t.Helper()
	clock := newFakeClock()
	v := newLoopVerifier("", clock)
	v.wslDistro, v.wslPath = wslTestDistro, stubchildPath
	pol := installedPolicy(v, clock)
	pol.WSL = wslTestPolicy()
	f := newFakeWSL(t)
	return newWSLTestManagerWith(t, pol, f.runner()), v, clock, f
}

const notNamedWSLRefusal = "runtime: the spec's WSL distro is not named by any wsl:// entry in runtime_allowed_binaries"

// TestPermitWSLInstalledEntrypoint: under runtime_allow_installed_binaries a
// WSL spec whose distro and binary are a committed WSL package's declared
// entry point starts without any wsl:// allowlist entry, after one off-loop
// verification (never on the loop); a binary that is no such entry point is
// refused as before, with no verification.
func TestPermitWSLInstalledEntrypoint(t *testing.T) {
	skipOnWindows(t)
	t.Run("entry point", func(t *testing.T) {
		shrinkTimings(t)
		m, v, _, f := newInstalledWSLManager(t)
		m.Apply(Config{Specs: []Spec{wslTestSpec(f, "S", "m")}})
		ensureWSL(t, m, "m")
		waitForState(t, m, "S", StateRunning)
		if _, verifies := v.wslCalls(); verifies != 1 {
			t.Fatalf("WSL verifications = %d, want 1", verifies)
		}
		if w, full := v.offLoopChecks(); w != 0 || full != 0 {
			t.Fatalf("native checks: warm %d, full %d; want none for a WSL spec", w, full)
		}
		if got := m.BinariesInUse(); !slices.Equal(got, []string{wslentry.Scheme + wslTestDistro + stubchildPath}) {
			t.Fatalf("BinariesInUse() = %v, want the wsl:// form of the running WSL spec", got)
		}
	})
	t.Run("not an entry point", func(t *testing.T) {
		shrinkTimings(t)
		m, v, _, f := newInstalledWSLManager(t)
		spec := wslTestSpec(f, "S", "m")
		spec.Binary = stubchildPath + "-other"
		m.Apply(Config{Specs: []Spec{spec}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, _, err := m.EnsureRunning(ctx, "m"); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
		}
		st := statusFor(m, "S")
		if st == nil || st.LastError == nil || !strings.HasPrefix(st.LastError.Message, notNamedWSLRefusal) {
			t.Fatalf("status = %+v, want the not-named refusal", st)
		}
		if _, verifies := v.wslCalls(); verifies != 0 {
			t.Fatalf("WSL verifications = %d, want 0", verifies)
		}
	})
	t.Run("another distro", func(t *testing.T) {
		shrinkTimings(t)
		m, v, _, f := newInstalledWSLManager(t)
		v.set(func(v *loopVerifier) { v.wslDistro = "Debian" })
		m.Apply(Config{Specs: []Spec{wslTestSpec(f, "S", "m")}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, _, err := m.EnsureRunning(ctx, "m"); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning = %v, want ErrNotPermitted (another distro's package permits nothing here)", err)
		}
		if _, verifies := v.wslCalls(); verifies != 0 {
			t.Fatalf("WSL verifications = %d, want 0", verifies)
		}
	})
	t.Run("verification fails", func(t *testing.T) {
		shrinkTimings(t)
		m, v, _, f := newInstalledWSLManager(t)
		v.set(func(v *loopVerifier) { v.wslErr = installedClass("unexpected file") })
		m.Apply(Config{Specs: []Spec{wslTestSpec(f, "S", "m")}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, _, err := m.EnsureRunning(ctx, "m"); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
		}
		want := "runtime: installed binary failed verification (runtime_allow_installed_binaries): unexpected file"
		if st := statusFor(m, "S"); st == nil || st.LastError == nil || st.LastError.Message != want {
			t.Fatalf("status = %+v, want %q", st, want)
		}
		if launches := f.find(t, "systemd-run"); len(launches) != 0 {
			t.Fatalf("a refused spec was launched: %+v", launches)
		}
	})
}

// TestPermitWSLStaleVerifyGoesCold: a WSL start within wslVerifyFreshness of
// a successful verification needs none; 31 s after it, the result is cold
// and the next start verifies again, off the loop.
func TestPermitWSLStaleVerifyGoesCold(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, clock, f := newInstalledWSLManager(t)
	spec := wslTestSpec(f, "S", "m")
	m.Apply(Config{Specs: []Spec{spec}})
	ensureWSL(t, m, "m")
	clock.Advance(wslVerifyFreshness - time.Second)
	restart(t, m, spec)
	ensureWSL(t, m, "m")
	if _, verifies := v.wslCalls(); verifies != 1 {
		t.Fatalf("WSL verifications after a fresh restart = %d, want 1", verifies)
	}
	clock.Advance(31 * time.Second)
	restart(t, m, spec)
	ensureWSL(t, m, "m")
	waitForState(t, m, "S", StateRunning)
	if _, verifies := v.wslCalls(); verifies != 2 {
		t.Fatalf("WSL verifications after a stale restart = %d, want 2", verifies)
	}
}

// TestWSLDeleteMarkBeatsFreshResult: a fresh WSL result does not start a
// package a delete has marked: the start gets the not-named refusal, with no
// verification.
func TestWSLDeleteMarkBeatsFreshResult(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _, f := newInstalledWSLManager(t)
	spec := wslTestSpec(f, "S", "m")
	m.Apply(Config{Specs: []Spec{spec}})
	ensureWSL(t, m, "m")
	v.set(func(v *loopVerifier) { v.deleted = true })
	restart(t, m, spec)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := m.EnsureRunning(ctx, "m"); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("EnsureRunning = %v, want ErrNotPermitted", err)
	}
	if st := statusFor(m, "S"); st == nil || st.LastError == nil || !strings.HasPrefix(st.LastError.Message, notNamedWSLRefusal) {
		t.Fatalf("status = %+v, want the not-named refusal", st)
	}
	if _, verifies := v.wslCalls(); verifies != 1 {
		t.Fatalf("WSL verifications = %d, want 1 (the first start's only)", verifies)
	}
}

// TestWSLVerifyOncePerEntrypoint: a burst of WSL instances of one entry point
// waits for one verification, and two distros' same path are two.
func TestWSLVerifyOncePerEntrypoint(t *testing.T) {
	skipOnWindows(t)
	shrinkTimings(t)
	m, v, _, f := newInstalledWSLManager(t)
	block := make(chan struct{})
	v.set(func(v *loopVerifier) { v.wslBlock = block })
	a, b := wslTestSpec(f, "A", "ma"), wslTestSpec(f, "B", "mb")
	m.Apply(Config{Specs: []Spec{a, b}})
	errs := make(chan error, 2)
	for _, model := range []string{"ma", "mb"} {
		go func() { errs <- ensureWithin(t, m, model, 10*time.Second) }()
	}
	waitUntil(t, 5*time.Second, "the verification to start", func() bool {
		_, n := v.wslCalls()
		return n >= 1
	})
	for i := range 10 {
		m.Apply(Config{ETag: strconv.Itoa(i), Specs: []Spec{a, b}})
	}
	close(block)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("start: %v", err)
		}
	}
	if _, n := v.wslCalls(); n != 1 {
		t.Fatalf("WSL verifications = %d, want 1 (shared by both specs)", n)
	}
	if got, want := installedVerifyKey(a), wslentry.Scheme+wslTestDistro+stubchildPath; got != want {
		t.Fatalf("installedVerifyKey = %q, want %q", got, want)
	}
	other := a
	other.Execution = &Execution{Mode: ExecutionModeWSL, WSL: &WSLExecution{Distro: "Debian"}}
	if installedVerifyKey(other) == installedVerifyKey(a) {
		t.Fatal("two distros' entry points share a verification key")
	}
}

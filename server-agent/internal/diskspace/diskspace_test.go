// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package diskspace

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const gib = int64(1) << 30

func TestReservationsPreventOvercommit(t *testing.T) {
	free := func(string) (uint64, error) { return uint64(100 * gib), nil }
	vol := func(p string) string {
		if strings.HasPrefix(p, "/other") {
			return "/other"
		}
		return "/data"
	}
	r := NewReservations(free, vol)
	if err := r.Reserve("A", "/data/a", 60*gib); err != nil {
		t.Fatal(err)
	}
	// 100 - 60 = 40 free; 39.5 GiB + 1 GiB margin does not fit.
	if err := r.Reserve("B", "/data/b", 39*gib+gib/2); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("B on same volume: %v, want ErrInsufficientSpace", err)
	}
	if err := r.Reserve("B", "/other/b", 39*gib+gib/2); err != nil {
		t.Fatalf("B on another volume: %v", err)
	}
	r.Release("B")
	r.Release("A")
	if err := r.Reserve("B", "/data/b", 39*gib+gib/2); err != nil {
		t.Fatalf("B after release(A): %v", err)
	}
}

func TestReservationsUpdateShrinksClaim(t *testing.T) {
	free := func(string) (uint64, error) { return uint64(100 * gib), nil }
	r := NewReservations(free, func(string) string { return "/v" })
	if err := r.Reserve("A", "/v/a", 90*gib); err != nil {
		t.Fatal(err)
	}
	if err := r.Reserve("B", "/v/b", 20*gib); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("got %v", err)
	}
	r.Update("A", 10*gib)
	if err := r.Reserve("B", "/v/b", 20*gib); err != nil {
		t.Fatal(err)
	}
}

func TestReservationsReReserveSameJobIgnoresOwnClaim(t *testing.T) {
	free := func(string) (uint64, error) { return uint64(100 * gib), nil }
	r := NewReservations(free, func(string) string { return "/v" })
	if err := r.Reserve("A", "/v/a", 60*gib); err != nil {
		t.Fatal(err)
	}
	if err := r.Reserve("A", "/v/a", 70*gib); err != nil {
		t.Fatalf("own claim counted twice: %v", err)
	}
}

func TestReservationsFreeError(t *testing.T) {
	boom := errors.New("boom")
	r := NewReservations(func(string) (uint64, error) { return 0, boom }, func(string) string { return "/v" })
	if err := r.Reserve("A", "/v", 1); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestSafetyMargin(t *testing.T) {
	cases := []struct{ size, want int64 }{
		{0, gib},
		{10 * gib, gib},
		{50 * gib, gib},
		{100 * gib, 2 * gib},
		{500 * gib, 10 * gib},
	}
	for _, c := range cases {
		if got := SafetyMargin(c.size); got != c.want {
			t.Errorf("SafetyMargin(%d) = %d, want %d", c.size, got, c.want)
		}
	}
}

func TestFreeAndVolumeOfReal(t *testing.T) {
	dir := t.TempDir()
	free, err := Free(dir)
	if err != nil {
		t.Fatal(err)
	}
	if free == 0 {
		t.Fatal("zero free space")
	}
	if v := VolumeOf(dir); v == "" {
		t.Fatal("empty volume")
	}
}

func TestLongestMountPoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix paths")
	}
	mounts := []string{"/", "/srv", "/srv/data", "/srv2", ""}
	cases := []struct{ path, want string }{
		{"/srv/data/models", "/srv/data"},
		{"/srv/data", "/srv/data"},
		{"/srv/other", "/srv"},
		{"/srv2/x", "/srv2"},
		{"/home", "/"},
	}
	for _, c := range cases {
		if got := LongestMountPoint(c.path, mounts); got != c.want {
			t.Errorf("LongestMountPoint(%q) = %q, want %q", c.path, got, c.want)
		}
	}
	if got := LongestMountPoint("/x", []string{"/srv"}); got != "" {
		t.Errorf("no match = %q, want empty", got)
	}
}

// resetPartitions installs a fake partition source and clears the cache.
func resetPartitions(t *testing.T, fn func() ([]string, error), timeout time.Duration) {
	t.Helper()
	partMu.Lock()
	oldFn, oldTO := partitionsFn, partitionTimeout
	partitionsFn, partitionTimeout = fn, timeout
	partMounts, partOK, partLoaded, partRetryAt, partInflight = nil, false, time.Time{}, time.Time{}, false
	partMu.Unlock()
	t.Cleanup(func() {
		partMu.Lock()
		partitionsFn, partitionTimeout = oldFn, oldTO
		partMounts, partOK, partLoaded, partRetryAt, partInflight = nil, false, time.Time{}, time.Time{}, false
		partMu.Unlock()
	})
}

func TestVolumeOfSingleInflightFetch(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	resetPartitions(t, func() ([]string, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return []string{"/"}, nil
	}, 10*time.Second)
	defer close(release)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); VolumeOf("/x") }() // blocks in the fetch
	<-started

	begin := time.Now()
	if got := VolumeOf("/y"); got != "/y" { // no cache yet: path itself
		t.Errorf("VolumeOf = %q, want the path itself", got)
	}
	if time.Since(begin) > time.Second {
		t.Fatal("second caller waited on the outstanding fetch")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("fetches started = %d, want 1", n)
	}
	release <- struct{}{}
	wg.Wait()
}

func TestVolumeOfFailureBacksOff(t *testing.T) {
	var calls atomic.Int32
	resetPartitions(t, func() ([]string, error) {
		calls.Add(1)
		return nil, errors.New("boom")
	}, time.Second)
	for range 5 {
		if got := VolumeOf("/x"); got != "/x" {
			t.Fatalf("VolumeOf = %q", got)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1 (failure must back off)", n)
	}
}

func TestVolumeOfTimeoutBacksOff(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	resetPartitions(t, func() ([]string, error) {
		calls.Add(1)
		<-release
		return nil, errors.New("late")
	}, 50*time.Millisecond)
	defer close(release)
	for range 3 {
		VolumeOf("/x")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
}

func TestReserveRejectsNegative(t *testing.T) {
	r := NewReservations(func(string) (uint64, error) { return uint64(100 * gib), nil }, func(string) string { return "/v" })
	if err := r.Reserve("A", "/v", -1); err == nil {
		t.Fatal("negative bytes accepted")
	}
}

func TestReserveBoundsHungLookups(t *testing.T) {
	old := lookupTimeout
	lookupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { lookupTimeout = old })
	block := make(chan struct{})
	defer close(block)
	r := NewReservations(func(string) (uint64, error) { <-block; return 0, nil }, func(string) string { return "/v" })
	if err := r.Reserve("A", "/v", 1); !errors.Is(err, ErrSpaceUnknown) {
		t.Fatalf("hung free: %v", err)
	}
	r = NewReservations(func(string) (uint64, error) { return 1 << 40, nil }, func(string) string { <-block; return "" })
	if err := r.Reserve("A", "/v", 1); !errors.Is(err, ErrSpaceUnknown) {
		t.Fatalf("hung volumeOf: %v", err)
	}
}

// gopsutil reports a Windows drive as "C:" (no separator), and
// filepath.Clean("C:") is the drive-relative "C:." -- the bare drive must
// still contain every path on it, or each directory looks like its own
// volume (no I/O counters, no merging, separate reservations).
func TestLongestMountPointWindows(t *testing.T) {
	mounts := []string{"C:", "D:", `C:\mnt\vol`, `\\srv\share`, ""}
	cases := []struct{ path, want string }{
		{`C:\models`, "C:"},
		{`c:\Models\llm`, "C:"},
		{`C:\`, "C:"},
		{"C:", "C:"},
		{`C:/bin/llama`, "C:"},
		{`D:\data`, "D:"},
		{`C:\mnt\vol\models`, `C:\mnt\vol`},
		{`C:\MNT\VOL`, `C:\mnt\vol`},
		{`C:\mnt\volume2`, "C:"},
		{`\\srv\share\models`, `\\srv\share`},
		{`E:\x`, ""},
	}
	for _, c := range cases {
		if got := LongestMountPointFor(c.path, mounts, true); got != c.want {
			t.Errorf("LongestMountPointFor(%q, windows) = %q, want %q", c.path, got, c.want)
		}
	}
	// Trailing separators on the mount, as other sources report them.
	if got := LongestMountPointFor(`C:\models`, []string{`C:\`}, true); got != `C:\` {
		t.Errorf(`mount "C:\" = %q, want "C:\"`, got)
	}
}

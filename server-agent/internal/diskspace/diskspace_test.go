// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package diskspace

import (
	"errors"
	"runtime"
	"strings"
	"testing"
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

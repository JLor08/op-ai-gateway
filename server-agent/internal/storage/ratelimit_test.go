// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"testing"
	"time"
)

func TestRateLimiterCapsThroughput(t *testing.T) {
	if newRateLimiter(0, time.Now, time.Sleep) != nil {
		t.Fatal("mbps 0 must give a nil limiter")
	}
	clock := time.Unix(1000, 0)
	var slept time.Duration
	l := newRateLimiter(8, func() time.Time { return clock }, func(d time.Duration) {
		slept += d
		clock = clock.Add(d)
	})
	var sink bytes.Buffer
	data := make([]byte, 3<<20)
	n, err := l.wrap(&sink).Write(data)
	if err != nil || n != len(data) || sink.Len() != len(data) {
		t.Fatalf("wrote %d of %d, err %v", n, len(data), err)
	}
	// 8 Mbit/s = 1 MB/s; 3 MiB minus the 1 MiB burst is ~2.1 s.
	if slept < 2*time.Second || slept > 3*time.Second {
		t.Fatalf("slept %v, want about 2.1 s", slept)
	}
	// An idle bucket refills to the burst, never beyond.
	clock = clock.Add(time.Hour)
	slept = 0
	if _, err := l.wrap(&sink).Write(make([]byte, 1<<20)); err != nil || slept != 0 {
		t.Fatalf("burst after idle slept %v (%v)", slept, err)
	}
	var nilLimiter *rateLimiter
	if w := nilLimiter.wrap(&sink); w != &sink {
		t.Fatal("nil limiter must pass the writer through")
	}
}

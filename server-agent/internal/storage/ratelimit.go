// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"io"
	"sync"
	"time"
)

const (
	// limiterBurst is the token bucket's capacity in bytes.
	limiterBurst = 1 << 20
	// limiterChunk bounds one write through the limiter, so the wait between
	// writes stays short and an abort is noticed promptly.
	limiterChunk = 64 << 10
)

// rateLimiter is one token bucket shared by every served copy response (R26:
// uploads and Hugging Face imports are not limited). Rate is mbps*125_000
// bytes/s. A nil *rateLimiter is "unlimited".
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64 // bytes per second
	tokens float64 // may go negative: debt that the caller sleeps off
	last   time.Time
	now    func() time.Time
	sleep  func(time.Duration)
}

// newRateLimiter returns nil for mbps <= 0 (no limit).
func newRateLimiter(mbps int, now func() time.Time, sleep func(time.Duration)) *rateLimiter {
	if mbps <= 0 {
		return nil
	}
	return &rateLimiter{rate: float64(mbps) * 125_000, tokens: limiterBurst, last: now(), now: now, sleep: sleep}
}

// take books n bytes and returns how long the caller must wait first.
func (l *rateLimiter) take(n int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	if el := t.Sub(l.last); el > 0 {
		l.tokens += el.Seconds() * l.rate
		if l.tokens > limiterBurst {
			l.tokens = limiterBurst
		}
		l.last = t
	}
	l.tokens -= float64(n)
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}

// wrap returns a writer that paces its writes through the shared bucket.
func (l *rateLimiter) wrap(w io.Writer) io.Writer {
	if l == nil {
		return w
	}
	return &limitedWriter{l: l, w: w}
}

type limitedWriter struct {
	l *rateLimiter
	w io.Writer
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), limiterChunk)
		if d := lw.l.take(n); d > 0 {
			lw.l.sleep(d)
		}
		m, err := lw.w.Write(p[:n])
		total += m
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

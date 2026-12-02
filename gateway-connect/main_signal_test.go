// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"os"
	"sync/atomic"
	"testing"
	"time"
)

type shutdownRig struct {
	sigs      chan os.Signal
	done      chan struct{}
	exited    chan int
	cancelled atomic.Bool
	finished  chan struct{}
}

func startShutdown(restore bool, grace time.Duration) *shutdownRig {
	r := &shutdownRig{
		sigs:     make(chan os.Signal, 2),
		done:     make(chan struct{}),
		exited:   make(chan int, 2),
		finished: make(chan struct{}),
	}
	go func() {
		watchShutdown(r.sigs, r.done, func() bool { return restore },
			func() { r.cancelled.Store(true) }, func(c int) { r.exited <- c }, grace)
		close(r.finished)
	}()
	return r
}

func (r *shutdownRig) expectNoExit(t *testing.T) {
	t.Helper()
	select {
	case c := <-r.exited:
		t.Fatalf("exited early with %d", c)
	case <-time.After(100 * time.Millisecond):
	}
}

func (r *shutdownRig) expectExit(t *testing.T) {
	t.Helper()
	select {
	case c := <-r.exited:
		if c != 130 {
			t.Fatalf("exit code %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit")
	}
}

func TestShutdownDuringPromptExitsImmediately(t *testing.T) {
	r := startShutdown(true, time.Minute)
	r.sigs <- os.Interrupt
	r.expectExit(t)
	if r.cancelled.Load() {
		t.Fatal("prompt path should not need cancel")
	}
}

func TestShutdownWhileBusyWaitsForRun(t *testing.T) {
	r := startShutdown(false, time.Minute)
	r.sigs <- os.Interrupt
	r.expectNoExit(t)
	if !r.cancelled.Load() {
		t.Fatal("context not cancelled")
	}
	close(r.done) // Run returned
	r.expectExit(t)
}

func TestShutdownSecondSignalExitsImmediately(t *testing.T) {
	r := startShutdown(false, time.Minute)
	r.sigs <- os.Interrupt
	r.expectNoExit(t)
	r.sigs <- os.Interrupt
	r.expectExit(t)
}

func TestShutdownGraceExpiryExits(t *testing.T) {
	r := startShutdown(false, 50*time.Millisecond)
	r.sigs <- os.Interrupt
	r.expectExit(t)
}

func TestShutdownWithoutSignalReturnsWhenDone(t *testing.T) {
	r := startShutdown(false, time.Minute)
	close(r.done)
	select {
	case <-r.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not return")
	}
	r.expectNoExit(t)
}

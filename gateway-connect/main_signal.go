// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"os"
	"time"
)

// shutdownGrace is how long a running action may finish (or roll back) after
// the first signal before the process exits anyway.
const shutdownGrace = 5 * time.Second

// watchShutdown reacts to termination signals. On the first signal it restores
// a raw-mode terminal; if a prompt (token, line or menu) was waiting for input
// nothing is being written, so it exits at once. Otherwise it cancels the context and gives the running
// action up to grace to return (so file transactions can roll back) before
// exiting. A second signal exits immediately. It returns without exiting when
// done is closed first. The exit code is always 130 after a signal.
func watchShutdown(sigs <-chan os.Signal, done <-chan struct{}, restore func() bool, cancel func(), exit func(int), grace time.Duration) {
	select {
	case <-done:
		return
	case <-sigs:
	}
	if restore() {
		exit(130)
		return
	}
	cancel()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-sigs:
	}
	exit(130)
}

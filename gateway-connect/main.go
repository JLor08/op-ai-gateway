// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command gateway-connect configures client applications to use the gateway.
package main

import (
	"context"
	"op-ai-gateway-connect/internal/cli"
	"op-ai-gateway-connect/internal/prompt"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/target/claudecode"
	"op-ai-gateway-connect/internal/target/claudedesktop"
	"op-ai-gateway-connect/internal/target/codex"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, shutdownSignals()...)
	done := make(chan struct{})
	defer close(done)
	go watchShutdown(sigs, done, prompt.RestoreActive, cancel, os.Exit, shutdownGrace)

	home, _ := os.UserHomeDir()
	exe, _ := os.Executable()
	cwd, _ := os.Getwd()
	return cli.Run(ctx, args, cli.Deps{
		Targets: []target.Target{claudedesktop.New(), claudecode.New(), codex.New()},
		Prompt:  prompt.NewStdio(),
		Env: target.Env{
			Home:   home,
			Getenv: os.Getenv,
			GOOS:   runtime.GOOS,
			Out:    os.Stdout,
			Now:    time.Now,
		},
		ExePath: exe,
		Cwd:     cwd,
		Err:     os.Stderr,
	})
}

// shutdownSignals are the signals that end the program; Ctrl+C in a raw-mode
// token prompt arrives as a byte instead and is handled by the prompt.
func shutdownSignals() []os.Signal {
	return append([]os.Signal{os.Interrupt, syscall.SIGTERM}, extraShutdownSignals...)
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package target defines the interface every client application (Claude
// Desktop, Claude Code, Codex) implements so the CLI and menu can drive it.
package target

import (
	"context"
	"io"
	"op-ai-gateway-connect/internal/gatewayapi"
	"time"
)

// Action is one operation a target can perform.
type Action string

// The supported actions.
const (
	ActionSetup  Action = "setup"
	ActionOn     Action = "on"
	ActionOff    Action = "off"
	ActionUpdate Action = "update"
)

// Env is the environment a target works in; everything is injectable so
// targets are testable without touching the real home directory.
type Env struct {
	Home   string
	Getenv func(string) string
	GOOS   string
	Out    io.Writer
	Now    func() time.Time
}

// Connection carries the gateway coordinates for setup.
type Connection struct {
	// Root is the gateway URL as entered/configured; each target normalises
	// it with gwurl (ClaudeRoot / CodexBase).
	Root   string
	Token  string
	Scheme gatewayapi.AuthScheme
}

// Options are the per-invocation settings shared by all actions.
type Options struct {
	DryRun  bool
	Timeout time.Duration
	// Extra holds target flag values as strings; bool flags are "true" when
	// present.
	Extra map[string]string
}

// Extra-flag names shared by several targets and the CLI.
const (
	FlagAuthScheme    = "auth-scheme"
	FlagConfigLibrary = "config-library"
	FlagDesktopConfig = "desktop-config"
)

// FlagSpec declares one target-specific command-line flag.
type FlagSpec struct {
	Name  string
	Usage string
	// Bool marks a flag without value; it is stored as "true" when present.
	Bool bool
}

// Status describes the current state of a target.
type Status struct {
	Installed, Configured, Active bool
	Detail                        string
}

// Result reports what an action did.
type Result struct {
	Changed   []string
	BackupDir string
	Warnings  []string
	// Message is the restart hint, e.g. "Claude vollständig neu starten.".
	Message string
}

// Target is one client application the gateway can be wired into.
type Target interface {
	ID() string
	Title() string
	Supports(a Action) bool
	Flags() []FlagSpec
	NeedsCredentials(a Action, o Options) bool
	Status(ctx context.Context, env Env, o Options) Status
	Setup(ctx context.Context, env Env, c Connection, o Options) (Result, error)
	Switch(ctx context.Context, env Env, on bool, o Options) (Result, error)
	Update(ctx context.Context, env Env, o Options) (Result, error)
}

// Preflighter is implemented by targets that can reject setup input before
// the token prompt, so a bad URL or a missing application fails before the
// user types a secret. It must not contact the gateway or write anything.
type Preflighter interface {
	PreflightSetup(ctx context.Context, env Env, rawURL string, o Options) error
}

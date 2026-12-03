// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package fake provides a recording test double for target.Target.
package fake

import (
	"context"
	"op-ai-gateway-connect/internal/target"
)

// Call records one invocation of Setup, Switch or Update.
type Call struct {
	Method string // "Setup", "Switch" or "Update"
	Conn   target.Connection
	On     bool
	Opts   target.Options
}

// Target is a configurable, recording target.Target.
type Target struct {
	TargetID, TargetTitle string
	// Actions lists the supported actions; nil means all of them.
	Actions    []target.Action
	FlagSpecs  []target.FlagSpec
	NeedsCreds bool
	StatusVal  target.Status
	ResultVal  target.Result
	// SetupErrs are returned by successive Setup calls (nil entries succeed).
	SetupErrs []error
	// SetupAlways is returned by Setup once SetupErrs is exhausted.
	SetupAlways error
	SwitchErr   error
	UpdateErr   error
	// PreflightErr is returned by PreflightSetup.
	PreflightErr error

	Calls []Call
	// Preflights records the raw URLs PreflightSetup was called with.
	Preflights []string
}

// PreflightSetup implements target.Preflighter.
func (f *Target) PreflightSetup(_ context.Context, _ target.Env, rawURL string, _ target.Options) error {
	f.Preflights = append(f.Preflights, rawURL)
	return f.PreflightErr
}

// ID implements target.Target.
func (f *Target) ID() string { return f.TargetID }

// Title implements target.Target.
func (f *Target) Title() string { return f.TargetTitle }

// Supports implements target.Target.
func (f *Target) Supports(a target.Action) bool {
	if f.Actions == nil {
		return true
	}
	for _, x := range f.Actions {
		if x == a {
			return true
		}
	}
	return false
}

// Flags implements target.Target.
func (f *Target) Flags() []target.FlagSpec { return f.FlagSpecs }

// NeedsCredentials implements target.Target; only setup ever needs them.
func (f *Target) NeedsCredentials(a target.Action, _ target.Options) bool {
	return f.NeedsCreds && a == target.ActionSetup
}

// Status implements target.Target.
func (f *Target) Status(context.Context, target.Env, target.Options) target.Status {
	return f.StatusVal
}

// Setup implements target.Target.
func (f *Target) Setup(_ context.Context, _ target.Env, c target.Connection, o target.Options) (target.Result, error) {
	f.Calls = append(f.Calls, Call{Method: "Setup", Conn: c, Opts: o})
	if len(f.SetupErrs) > 0 {
		err := f.SetupErrs[0]
		f.SetupErrs = f.SetupErrs[1:]
		return f.ResultVal, err
	}
	return f.ResultVal, f.SetupAlways
}

// Switch implements target.Target.
func (f *Target) Switch(_ context.Context, _ target.Env, on bool, o target.Options) (target.Result, error) {
	f.Calls = append(f.Calls, Call{Method: "Switch", On: on, Opts: o})
	return f.ResultVal, f.SwitchErr
}

// Update implements target.Target.
func (f *Target) Update(_ context.Context, _ target.Env, o target.Options) (target.Result, error) {
	f.Calls = append(f.Calls, Call{Method: "Update", Opts: o})
	return f.ResultVal, f.UpdateErr
}

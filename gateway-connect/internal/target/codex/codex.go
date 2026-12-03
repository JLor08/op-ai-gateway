// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"path/filepath"
	"strings"
	"time"
)

const (
	msgRestart      = "Codex vollständig neu starten und einen neuen Chat öffnen."
	msgOutputScope  = "--output ist nur bei update möglich."
	msgSwitchScope  = "on/off nicht mit --provider, --model oder --output kombinieren."
	msgUpdateScope  = "update nicht mit --model kombinieren."
	statusTimeout   = 15 * time.Second
	defaultHomeName = ".codex"
)

type cx struct{}

// New returns the Codex target: the Codex app and the Codex CLI both read
// CODEX_HOME/config.toml. Port of the reference's setup_gateway.py.
func New() target.Target { return cx{} }

func (cx) ID() string { return "codex" }

func (cx) Title() string { return "Codex (App und CLI)" }

// Supports reports all actions: setup, on, off and update.
func (cx) Supports(a target.Action) bool {
	switch a {
	case target.ActionSetup, target.ActionOn, target.ActionOff, target.ActionUpdate:
		return true
	}
	return false
}

func (cx) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: "codex-home", Usage: "Zielverzeichnis (Standard: CODEX_HOME oder ~/.codex)"},
		{Name: "codex", Usage: "Native Codex-CLI (Windows: codex.exe, keine .cmd/.bat)"},
		{Name: "provider", Usage: "Provider-ID (Standard: vorhandener Gateway-Provider oder aus der Domain abgeleitet)"},
		{Name: "model", Usage: "Nur setup: Standardmodell; muss in /models enthalten sein"},
		{Name: "output", Usage: "Nur update: alternativer Katalog; wird nicht aktiviert"},
	}
}

// NeedsCredentials: only setup asks for URL and token; switching and the
// catalog update use the provider stored in config.toml.
func (cx) NeedsCredentials(a target.Action, _ target.Options) bool {
	return a == target.ActionSetup
}

// PreflightSetup runs setup's checks that need no token before the token
// prompt: the --output scope, the gateway URL and the Codex CLI lookup.
func (cx) PreflightSetup(ctx context.Context, env target.Env, rawURL string, o target.Options) error {
	if o.Extra["output"] != "" {
		return targetutil.Fail(msgOutputScope)
	}
	if _, err := gwurl.CodexBase(rawURL); err != nil {
		return err
	}
	_, err := locate(ctx, env, o)
	return err
}

// codexHome is --codex-home, else CODEX_HOME, else ~/.codex, absolute with
// existing symlinks resolved (Python's Path.resolve()).
func codexHome(env target.Env, o target.Options) string {
	p := o.Extra["codex-home"]
	if p == "" {
		p = targetutil.Getenv(env, "CODEX_HOME")
	}
	if p == "" {
		p = filepath.Join(env.Home, defaultHomeName)
	}
	return resolvePath(targetutil.Absolute(env, p))
}

// resolvePath resolves symlinks in the longest existing prefix of p.
func resolvePath(p string) string {
	rest := ""
	for cur := p; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func locate(ctx context.Context, env target.Env, o target.Options) (string, error) {
	return Locator{Env: env}.Find(ctx, o.Extra["codex"])
}

// Setup configures the gateway provider, validated catalog and default
// model in CODEX_HOME (port of run_setup). The token is stored as
// experimental_bearer_token in config.toml only.
func (cx) Setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	if o.Extra["output"] != "" {
		return target.Result{}, targetutil.Fail(msgOutputScope)
	}
	base, err := gwurl.CodexBase(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	if !validToken(c.Token) {
		return target.Result{}, targetutil.Fail(msgBadToken)
	}
	binary, err := locate(ctx, env, o)
	if err != nil {
		return target.Result{}, err
	}
	out, err := runSetup(ctx, setupRun{
		env: env, opts: o, binary: binary, home: codexHome(env, o), base: base, token: c.Token,
		providerID: o.Extra["provider"], model: o.Extra["model"],
	})
	if err != nil {
		warnLeftover(env, out.leftover)
		return target.Result{}, withCLIHint(ctx, finalErr(err, c.Token), binary)
	}
	label := "Gateway eingerichtet"
	if o.DryRun {
		label = "Vorschau geprüft"
	}
	msg := fmt.Sprintf("%s: %d Modelle, Provider %s, Standardmodell %s.", label, out.visible, out.provider, out.model)
	if !o.DryRun {
		msg += " " + msgRestart
	}
	warnings := []string{msgTokenStored}
	for _, n := range out.notices {
		warnings = append(warnings, strings.ReplaceAll(n, c.Token, redacted))
	}
	warnings = append(warnings, out.leftover...)
	return target.Result{Changed: out.applied.Changed, BackupDir: out.applied.BackupDir, Warnings: warnings, Message: msg}, nil
}

// Switch activates the stored gateway (on) or the normal OpenAI account
// (off) without contacting the gateway or touching auth.json.
func (cx) Switch(ctx context.Context, env target.Env, on bool, o target.Options) (target.Result, error) {
	if o.Extra["provider"] != "" || o.Extra["model"] != "" || o.Extra["output"] != "" {
		return target.Result{}, targetutil.Fail(msgSwitchScope)
	}
	binary, err := locate(ctx, env, o)
	if err != nil {
		return target.Result{}, err
	}
	out, err := switchGateway(ctx, env, binary, codexHome(env, o), on, o.DryRun)
	if err != nil {
		warnLeftover(env, out.leftover)
		return target.Result{}, withCLIHint(ctx, finalErr(err, ""), binary)
	}
	parts := []string{"Normaler OpenAI-Account aktiv."}
	if on {
		parts[0] = "Gateway aktiv."
	}
	if o.DryRun {
		parts[0] = "Vorschau geprüft: " + parts[0]
	} else {
		parts = append(parts, msgRestart)
	}
	if !on {
		parts = append(parts, msgLoginHint)
	}
	return target.Result{
		Changed: out.applied.Changed, BackupDir: out.applied.BackupDir,
		Warnings: append(out.warnings, out.leftover...), Message: strings.Join(parts, " "),
	}, nil
}

// Update refreshes the gateway catalog with the stored credentials and
// keeps the current mode; in account mode it updates the saved gateway.
func (cx) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	if o.Extra["model"] != "" {
		return target.Result{}, targetutil.Fail(msgUpdateScope)
	}
	binary, err := locate(ctx, env, o)
	if err != nil {
		return target.Result{}, err
	}
	home := codexHome(env, o)
	output := filepath.Join(home, catalogFile)
	if p := o.Extra["output"]; p != "" {
		output = resolvePath(targetutil.Absolute(env, p))
	}
	out, err := updateCatalog(ctx, binary, home, o.Extra["provider"], output, o)
	if err != nil {
		warnLeftover(env, out.leftover)
		return target.Result{}, withCLIHint(ctx, finalErr(err, ""), binary)
	}
	lines := out.lines
	if !o.DryRun {
		lines = append(lines, msgRestart)
	}
	return target.Result{
		Changed: out.applied.Changed, BackupDir: out.applied.BackupDir,
		Warnings: append(out.notices, out.leftover...), Message: strings.Join(lines, "\n"),
	}, nil
}

// Status: Installed when the Codex CLI is found; Configured when a gateway
// provider is stored (active, or remembered in the switch state and still
// in config.toml); Active when model_provider is that gateway. Detail is
// the provider's display name and the CLI's version. It never fails and never contacts the
// gateway; a staging home it could not remove is reported on env.Out.
func (cx) Status(ctx context.Context, env target.Env, o target.Options) target.Status {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	binary, err := locate(ctx, env, o)
	if err != nil {
		return target.Status{}
	}
	version := versionDetail(ctx, binary)
	st := gatewayStatus(ctx, env, o, binary)
	st.Detail = targetutil.JoinDetail(st.Detail, version)
	return st
}

// gatewayStatus is Status for a found CLI, without the version.
func gatewayStatus(ctx context.Context, env target.Env, o target.Options, binary string) target.Status {
	st := target.Status{Installed: true}
	home := codexHome(env, o)
	configSnap, err := targetutil.Snapshot(filepath.Join(home, configFile))
	if err != nil {
		return st
	}
	stored := ""
	if switchSnap, err := targetutil.Snapshot(filepath.Join(home, switchStateFile)); err == nil {
		if saved, err := loadSwitchState(switchSnap); err == nil {
			stored = str(field(object(field(saved, modeGateway)), "model_provider"))
		}
	}
	if !configSnap.Exists {
		return st
	}
	stage, cleanup, err := newStage("codex-gateway-status-")
	if err != nil {
		return st
	}
	var leftover []string
	defer func() {
		closeStage(cleanup, &leftover)
		warnLeftover(env, leftover)
	}()
	// Bundled metadata first, in the still empty stage, as in setup.
	bundled, err := BundledCatalog(ctx, binary, stage.env)
	if err != nil {
		return st
	}
	if err := stage.copyConfig(configSnap); err != nil {
		return st
	}
	bootstrap, err := stage.writeJSON("models.json", bundled)
	if err != nil {
		return st
	}
	state, err := stage.readConfig(ctx, binary, bootstrap, false)
	if err != nil {
		return st
	}
	config := table(state, "config")
	if active, ok := field(config, "model_provider").(string); ok && active != modeOpenAI && isGatewayProvider(config, active) {
		st.Configured, st.Active = true, true
		st.Detail = providerTitle(config, active)
		return st
	}
	if stored != "" && targetutil.Truthy(field(table(table(config, "model_providers"), stored), "base_url")) {
		st.Configured = true
		st.Detail = providerTitle(config, stored)
	}
	return st
}

// warnLeftover prints staging-home warnings of a failed action or of a
// status check, which have no Result to carry them.
func warnLeftover(env target.Env, warnings []string) {
	if env.Out == nil {
		return
	}
	for _, w := range warnings {
		_, _ = fmt.Fprintln(env.Out, "Warnung: "+w)
	}
}

func providerTitle(config *jsonobj.Object, id string) string {
	if name := str(field(table(table(config, "model_providers"), id), "name")); name != "" {
		return name
	}
	return id
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package claudecode wires the Claude Code terminal CLI to the gateway: it
// writes the gateway connection and the offered models into the user's
// settings.json and refreshes that model list later. Port of the
// reference's setup_cli_gateway.py and update_cli_gateway_models.py.
package claudecode

import (
	"context"
	"errors"
	"op-ai-gateway-connect/internal/claudecat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/target/claudedesktop"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	prefixSetup = "cli-gateway-setup-"
	prefixSync  = "cli-gateway-sync-"
	stateName   = "state.json"

	msgRestart      = "Claude Code im Terminal neu starten und /model öffnen."
	msgCurrent      = "Die CLI-Modellliste ist aktuell."
	msgChanged      = "Claude-Dateien wurden parallel geändert; Einrichtung erneut starten."
	msgDistinct     = "CLI-Einstellungen und Desktop-Quelldateien müssen verschiedene Dateien sein."
	msgDesktopScope = "--desktop-config/--config-library erfordern --from-desktop."
	msgUpdateScope  = "--from-desktop, --desktop-config und --config-library sind nur bei der Einrichtung möglich."
	msgAuthScope    = "--auth-scheme ist nur bei der Einrichtung möglich."
	msgTokenInvalid = "Der Gateway-Token ist leer oder enthält ungültige Zeichen."
	msgTokenASCII   = "Der Gateway-Token muss ASCII-Zeichen enthalten."
	msgOneToken     = "Genau einen Gateway-Token in den CLI-Einstellungen hinterlegen; zuerst gateway-connect claude-code setup ausführen."
	msgRestrictions = "Vorhandene Modellbeschränkungen bleiben aktiv und können die Auswahl einschränken."
)

// German user-facing messages containing "Konfiguration", which misspell
// mistakes for a misspelt English word.
//
//nolint:misspell // German text
const (
	msgExternalVars = "Extern gesetzte Claude-Umgebungsvariablen können die lokale Konfiguration übersteuern."
	msgSetupFailed  = "CLI-Einrichtung fehlgeschlagen; Dateien und Gateway-Konfiguration prüfen."
)

// externalVariables override settings.json when set in the environment.
var externalVariables = append([]string{
	"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY",
}, providerFlags...)

type code struct{}

// New returns the Claude Code (terminal CLI) target.
func New() target.Target { return code{} }

func (code) ID() string { return "claude-code" }

func (code) Title() string { return "Claude Code (Terminal)" }

// Supports reports all actions: setup, on, off and update.
func (code) Supports(a target.Action) bool {
	switch a {
	case target.ActionSetup, target.ActionOn, target.ActionOff, target.ActionUpdate:
		return true
	}
	return false
}

func (code) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: "settings", Usage: "Ziel: CLI-Benutzereinstellungen (Standard: ~/.claude/settings.json bzw. $CLAUDE_CONFIG_DIR/settings.json)"},
		{Name: "backup-dir", Usage: "Private Sicherungen (Standard: backups neben settings.json)"},
		{Name: target.FlagAuthScheme, Usage: "Nur setup: Gateway-Authentifizierung bearer oder x-api-key (Standard: bearer)"},
		{Name: "from-desktop", Usage: "Nur setup: URL, Token und Modellnamen aus dem aktiven Claude-Desktop-Profil übernehmen", Bool: true},
		{Name: target.FlagDesktopConfig, Usage: "Nur mit --from-desktop: explizites Desktop-Profil"},
		{Name: target.FlagConfigLibrary, Usage: "Nur mit --from-desktop: Desktop-Profilbibliothek"},
	}
}

func fromDesktop(o target.Options) bool { return o.Extra["from-desktop"] == "true" }

// desktopSourceSet reports whether an explicit Desktop profile or profile
// library was given.
func desktopSourceSet(o target.Options) bool {
	return o.Extra[target.FlagDesktopConfig] != "" || o.Extra[target.FlagConfigLibrary] != ""
}

// checkNonSetupFlags rejects the setup-only flags for update and switch.
func checkNonSetupFlags(o target.Options) error {
	if o.Extra[target.FlagAuthScheme] != "" {
		return targetutil.Fail(msgAuthScope)
	}
	if fromDesktop(o) || desktopSourceSet(o) {
		return targetutil.Fail(msgUpdateScope)
	}
	return nil
}

// PreflightSetup rejects a gateway URL that setup would refuse, before
// the token prompt.
func (code) PreflightSetup(_ context.Context, _ target.Env, rawURL string, _ target.Options) error {
	_, err := gwurl.ClaudeRoot(rawURL)
	return err
}

// NeedsCredentials: setup asks for URL and token unless they come from the
// Desktop profile; update uses the stored ones.
func (code) NeedsCredentials(a target.Action, o target.Options) bool {
	return a == target.ActionSetup && !fromDesktop(o)
}

func settingsPath(env target.Env, o target.Options) string {
	if p := o.Extra["settings"]; p != "" {
		return targetutil.Absolute(env, p)
	}
	return targetutil.Absolute(env, DefaultSettingsPath(env))
}

func backupRoot(env target.Env, o target.Options, settings string) string {
	if p := o.Extra["backup-dir"]; p != "" {
		return targetutil.Absolute(env, p)
	}
	return filepath.Join(filepath.Dir(settings), "backups")
}

// sameFile reports whether a and b are the same existing file (also across
// symlinks, hard links and case-insensitive file systems).
func sameFile(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// checkTypedToken applies the reference's checks of a typed token.
func checkTypedToken(token string) error {
	bad := strings.TrimSpace(token) == "" || token != strings.TrimSpace(token)
	ascii := true
	for _, r := range token {
		bad = bad || r < 32 || r == 127
		ascii = ascii && r < 128
	}
	if bad {
		return targetutil.Fail(msgTokenInvalid)
	}
	if !ascii {
		return targetutil.Fail(msgTokenASCII)
	}
	return nil
}

func setupScheme(s gatewayapi.AuthScheme) (gatewayapi.AuthScheme, error) {
	if s == "" {
		return gatewayapi.Bearer, nil
	}
	if !validScheme(s) {
		return "", targetutil.Fail(msgUnknownScheme)
	}
	return s, nil
}

// credentials are the gateway coordinates of one run.
type credentials struct {
	root, token string
	scheme      gatewayapi.AuthScheme
}

// credentialsFromSettings reads the connection stored by an earlier setup.
func credentialsFromSettings(current *jsonobj.Object) (credentials, error) {
	env, err := settingsEnv(current)
	if err != nil {
		return credentials{}, err
	}
	bearer, _ := targetutil.Get(env, "ANTHROPIC_AUTH_TOKEN").(string)
	apiKey, _ := targetutil.Get(env, "ANTHROPIC_API_KEY").(string)
	if (bearer != "") == (apiKey != "") {
		return credentials{}, targetutil.Fail(msgOneToken)
	}
	base, _ := targetutil.Get(env, "ANTHROPIC_BASE_URL").(string)
	root, err := gwurl.ClaudeRoot(base)
	if err != nil {
		return credentials{}, err
	}
	c := credentials{root: root, token: bearer, scheme: gatewayapi.Bearer}
	if bearer == "" {
		c.token, c.scheme = apiKey, gatewayapi.XAPIKey
	}
	return c, validateSecret(c.token)
}

// Setup writes the gateway connection and model list into settings.json,
// from typed credentials or the active Desktop profile (port of
// setup_cli_gateway.py run).
func (code) Setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	res, err := setup(ctx, env, c, o)
	if err != nil {
		return res, targetutil.Translate(err, msgSetupFailed, msgSetupFailed)
	}
	res.Warnings = append(res.Warnings, versionWarning(ctx, env)...)
	return res, nil
}

func setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	path := settingsPath(env, o)
	if fromDesktop(o) {
		p, err := claudedesktop.ReadActiveProfile(env, o.Extra[target.FlagConfigLibrary], o.Extra[target.FlagDesktopConfig])
		if err != nil {
			return target.Result{}, err
		}
		if err := validateSecret(p.Token); err != nil {
			return target.Result{}, err
		}
		return syncSettings(ctx, env, o, syncRequest{
			path: path, cred: &credentials{p.Root, p.Token, p.Scheme},
			seed: p.Models, sources: p.Sources, setup: true,
		})
	}
	if desktopSourceSet(o) {
		return target.Result{}, targetutil.Fail(msgDesktopScope)
	}
	// Refuse a malformed destination before using the credentials.
	snap, err := targetutil.Snapshot(path)
	if err != nil {
		return target.Result{}, err
	}
	if _, err := targetutil.ObjectOf(snap); err != nil {
		return target.Result{}, err
	}
	root, err := gwurl.ClaudeRoot(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	if err := checkTypedToken(c.Token); err != nil {
		return target.Result{}, err
	}
	scheme, err := setupScheme(c.Scheme)
	if err != nil {
		return target.Result{}, err
	}
	return syncSettings(ctx, env, o, syncRequest{path: path, cred: &credentials{root, c.Token, scheme}, setup: true})
}

// Update refreshes the model list with the credentials stored in
// settings.json (port of update_cli_gateway_models.py main).
func (code) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	if err := checkNonSetupFlags(o); err != nil {
		return target.Result{}, err
	}
	res, err := syncSettings(ctx, env, o, syncRequest{path: settingsPath(env, o)})
	if err != nil {
		return res, targetutil.Translate(err, msgSetupFailed, msgSetupFailed)
	}
	res.Warnings = append(res.Warnings, versionWarning(ctx, env)...)
	return res, nil
}

// syncRequest describes one syncSettings run. cred nil means the
// credentials stored in the settings; sources are Desktop files the run
// depends on, which must stay unchanged and differ from settings.json.
type syncRequest struct {
	path    string
	cred    *credentials
	seed    []claudecat.Model
	sources []fsx.Snapshot
	setup   bool
}

// syncBase is the validated local state a sync run starts from.
type syncBase struct {
	snap      fsx.Snapshot
	current   *jsonobj.Object
	mode      string
	stateSnap fsx.Snapshot
	saved     switchState
	// expected are the snapshots that must still hold before writing.
	expected []fsx.Snapshot
	// offline: update in account mode works on the stored gateway values.
	offline bool
	// base is the settings the model list is built on.
	base *jsonobj.Object
}

// syncSettings is the reference's sync_settings: validate the local
// settings before contacting the gateway, fetch both catalogs, and write
// only files whose JSON content changes.
//
// It keeps the switch state consistent: setup in account mode records the
// current account values, and every setup stores the new gateway values
// (without the token, which is in settings.json); update in account mode
// rebuilds the stored gateway values and leaves settings.json untouched.
func syncSettings(ctx context.Context, env target.Env, o target.Options, req syncRequest) (target.Result, error) {
	b, err := loadSyncBase(req)
	if err != nil {
		return target.Result{}, err
	}
	cred, err := resolveCredentials(req.cred, b.base)
	if err != nil {
		return target.Result{}, err
	}
	if err := checkDistinct(req.path, req.sources); err != nil {
		return target.Result{}, err
	}
	rows, enrichment, warnings, err := claudecat.Fetch(ctx, gatewayapi.New(cred.token, cred.scheme, o.Timeout), cred.root)
	if err != nil {
		return target.Result{}, err
	}
	updated, err := BuildSettings(b.base, cred.root, cred.token, cred.scheme, rows, enrichment, req.seed)
	if err != nil {
		return target.Result{}, err
	}
	warnings = appendSyncWarnings(env, b.current, warnings)
	if err := checkUnchanged(b.expected); err != nil {
		return target.Result{}, err
	}
	changes, err := syncChanges(&b, updated, req.setup)
	if err != nil {
		return target.Result{}, err
	}
	prefix := prefixSync
	if req.setup {
		prefix = prefixSetup
	}
	applied, err := applyChanges(env, o, req.path, prefix, msgChanged, changes...)
	if err != nil {
		return target.Result{}, err
	}
	res := target.Result{Warnings: warnings, Changed: applied.Changed, BackupDir: applied.BackupDir}
	res.Message = syncMessage(o.DryRun, len(res.Changed) > 0, b.offline)
	return res, nil
}

// loadSyncBase reads and validates settings.json and, where the run needs
// it, the switch state.
func loadSyncBase(req syncRequest) (syncBase, error) {
	snap, err := targetutil.Snapshot(req.path)
	if err != nil {
		return syncBase{}, err
	}
	current, err := targetutil.ObjectOf(snap)
	if err != nil {
		return syncBase{}, err
	}
	if err := validateSettings(current); err != nil {
		return syncBase{}, err
	}
	b := syncBase{snap: snap, current: current, mode: CurrentMode(current), base: current}
	b.expected = append(slices.Clone(req.sources), snap)
	if req.setup || b.mode == modeAccount {
		if b.stateSnap, b.saved, err = loadState(statePath(req.path)); err != nil {
			return syncBase{}, err
		}
		b.expected = append(b.expected, b.stateSnap)
	}
	b.offline = !req.setup && b.mode == modeAccount && b.saved.gateway != nil
	if b.offline {
		b.base = Restore(current, b.saved.gateway)
		if err := validateSettings(b.base); err != nil {
			return syncBase{}, err
		}
	}
	return b, nil
}

// validateSettings checks the env object and the model picker.
func validateSettings(settings *jsonobj.Object) error {
	if _, err := settingsEnv(settings); err != nil {
		return err
	}
	_, _, err := pickerIndex(settings)
	return err
}

// resolveCredentials returns cred, or the credentials stored in base.
func resolveCredentials(cred *credentials, base *jsonobj.Object) (*credentials, error) {
	if cred != nil {
		return cred, nil
	}
	stored, err := credentialsFromSettings(base)
	if err != nil {
		return nil, err
	}
	return &stored, nil
}

// checkDistinct rejects Desktop source files that are settings.json itself.
func checkDistinct(path string, sources []fsx.Snapshot) error {
	for _, s := range sources {
		if sameFile(path, s.Path) {
			return targetutil.Fail(msgDistinct)
		}
	}
	return nil
}

// appendSyncWarnings adds the hints about model restrictions and external
// Claude variables.
func appendSyncWarnings(env target.Env, current *jsonobj.Object, warnings []string) []string {
	if targetutil.Truthy(targetutil.Get(current, "availableModels")) || targetutil.Truthy(targetutil.Get(current, "deniedModels")) {
		warnings = append(warnings, msgRestrictions)
	}
	for _, k := range externalVariables {
		if targetutil.Getenv(env, k) != "" {
			return append(warnings, msgExternalVars)
		}
	}
	return warnings
}

// checkUnchanged fails when one of the files the run depends on changed.
func checkUnchanged(expected []fsx.Snapshot) error {
	for _, s := range expected {
		if err := s.Check(); err != nil {
			if errors.Is(err, fsx.ErrConcurrentEdit) {
				err = targetutil.Fail(msgChanged)
			}
			return err
		}
	}
	return nil
}

// syncChanges returns the switch-state change (setup, or update in account
// mode) followed by the settings.json change (unless offline).
func syncChanges(b *syncBase, updated *jsonobj.Object, setup bool) ([]fsx.Change, error) {
	var changes []fsx.Change
	saved := b.saved
	switch {
	case setup:
		// The account mode is active: its current values, hand edits
		// included, are what off restores later.
		if b.mode == modeAccount {
			saved.account = Capture(b.current)
		}
		saved.gateway = withoutCredentials(Capture(updated))
	case b.offline:
		saved.gateway = Capture(updated)
	}
	if setup || b.offline {
		state, err := jsonChange(b.stateSnap, saved.object())
		if err != nil {
			return nil, err
		}
		changes = append(changes, state)
	}
	if !b.offline {
		settings, err := jsonChange(b.snap, updated)
		if err != nil {
			return nil, err
		}
		changes = append(changes, settings)
	}
	return changes, nil
}

// syncMessage is the closing hint of a sync run.
func syncMessage(dryRun, changed, offline bool) string {
	switch {
	case dryRun:
		return ""
	case changed && offline:
		return msgStoredUpdated
	case changed:
		return msgRestart
	}
	return msgCurrent
}

// Status: Installed when the settings directory exists; Configured when a
// gateway is stored for switching or settings.json names one; Active when
// settings.json uses the gateway. Detail names the active or stored
// gateway and the version of the claude on PATH. It never fails.
func (code) Status(ctx context.Context, env target.Env, o target.Options) target.Status {
	path := settingsPath(env, o)
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || !fi.IsDir() {
		return target.Status{}
	}
	st := gatewayStatus(path)
	if v, ok := installedVersion(ctx, env); ok {
		st.Detail = targetutil.JoinDetail(st.Detail, "Claude Code "+v.String())
	}
	return st
}

// gatewayStatus is Status for an existing settings directory, without the
// version.
func gatewayStatus(path string) target.Status {
	st := target.Status{Installed: true}
	snap, err := fsx.Read(path)
	if err != nil {
		return st
	}
	current := &jsonobj.Object{}
	if snap.Exists {
		if current, err = jsonobj.DecodeObject(snap.Data); err != nil {
			return st
		}
	}
	values := Capture(current)
	st.Active = CurrentMode(current) == modeGateway
	if !st.Active {
		_, saved, err := loadState(statePath(path))
		if err != nil || saved.gateway == nil {
			return st
		}
		values = saved.gateway
	}
	st.Configured = true
	if root, err := gwurl.ClaudeRoot(stringValue(values, keyBaseURL)); err == nil {
		st.Detail = gwurl.ClaudeDisplayName(root)
	}
	return st
}

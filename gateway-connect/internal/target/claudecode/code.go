// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package claudecode wires the Claude Code terminal CLI to the gateway: it
// writes the gateway connection and the offered models into the user's
// settings.json and refreshes that model list later. Port of the
// reference's setup_cli_gateway.py and update_cli_gateway_models.py.
package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"op-ai-gateway-connect/internal/claudecat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/target/claudedesktop"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	prefixSetup = "cli-gateway-setup-"
	prefixSync  = "cli-gateway-sync-"
	stateName   = "state.json"

	msgRestart       = "Claude Code im Terminal neu starten und /model öffnen."
	msgCurrent       = "Die CLI-Modellliste ist aktuell."
	msgChanged       = "Claude-Dateien wurden parallel geändert; Einrichtung erneut starten."
	msgDistinct      = "CLI-Einstellungen und Desktop-Quelldateien müssen verschiedene Dateien sein."
	msgDesktopScope  = "--desktop-config/--config-library erfordern --from-desktop."
	msgUpdateScope   = "--from-desktop, --desktop-config und --config-library sind nur bei der Einrichtung möglich."
	msgAuthScope     = "--auth-scheme ist nur bei der Einrichtung möglich."
	msgTokenInvalid  = "Der Gateway-Token ist leer oder enthält ungültige Zeichen."
	msgTokenASCII    = "Der Gateway-Token muss ASCII-Zeichen enthalten."
	msgOneToken      = "Genau einen Gateway-Token in den CLI-Einstellungen hinterlegen; zuerst gateway-connect claude-code setup ausführen."
	msgRestrictions  = "Vorhandene Modellbeschränkungen bleiben aktiv und können die Auswahl einschränken."
	msgSymlinkTarget = "Zieldateien dürfen keine symbolischen Links sein."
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

// Supports reports setup and update; on/off follow separately.
func (code) Supports(a target.Action) bool {
	return a == target.ActionSetup || a == target.ActionUpdate
}

func (code) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: "settings", Usage: "Ziel: CLI-Benutzereinstellungen (Standard: ~/.claude/settings.json bzw. $CLAUDE_CONFIG_DIR/settings.json)"},
		{Name: "backup-dir", Usage: "Private Sicherungen (Standard: backups neben settings.json)"},
		{Name: "auth-scheme", Usage: "Nur setup: Gateway-Authentifizierung bearer oder x-api-key (Standard: bearer)"},
		{Name: "from-desktop", Usage: "Nur setup: URL, Token und Modellnamen aus dem aktiven Claude-Desktop-Profil übernehmen", Bool: true},
		{Name: "desktop-config", Usage: "Nur mit --from-desktop: explizites Desktop-Profil"},
		{Name: "config-library", Usage: "Nur mit --from-desktop: Desktop-Profilbibliothek"},
	}
}

func fromDesktop(o target.Options) bool { return o.Extra["from-desktop"] == "true" }

// NeedsCredentials: setup asks for URL and token unless they come from the
// Desktop profile; update uses the stored ones.
func (code) NeedsCredentials(a target.Action, o target.Options) bool {
	return a == target.ActionSetup && !fromDesktop(o)
}

// wrappedError gives an OS error a German, credential-free message while
// keeping the cause for errors.Is.
type wrappedError struct {
	msg string
	err error
}

func (e *wrappedError) Error() string { return e.msg }

func (e *wrappedError) Unwrap() error { return e.err }

// translate replaces raw file-system errors (English, path-laden) with the
// reference's German message; all other errors pass through unchanged.
func translate(err error) error {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	if err == nil || !errors.As(err, &pathErr) && !errors.As(err, &linkErr) && !errors.As(err, &sysErr) {
		return err
	}
	return &wrappedError{msgSetupFailed, err}
}

// absolute expands "~" and makes p absolute without resolving symlinks.
func absolute(env target.Env, p string) string {
	p = expandUser(env, p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func settingsPath(env target.Env, o target.Options) string {
	if p := o.Extra["settings"]; p != "" {
		return absolute(env, p)
	}
	return absolute(env, DefaultSettingsPath(env))
}

func backupRoot(env target.Env, o target.Options, settings string) string {
	if p := o.Extra["backup-dir"]; p != "" {
		return absolute(env, p)
	}
	return filepath.Join(filepath.Dir(settings), "backups")
}

// snapshot reads a target file, refusing symbolic links.
func snapshot(path string) (fsx.Snapshot, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fsx.Snapshot{}, fail(msgSymlinkTarget)
	}
	return fsx.Read(path)
}

// objectOf decodes a snapshot that must hold a JSON object (key order
// kept); a missing file is an empty object.
func objectOf(s fsx.Snapshot) (*jsonobj.Object, error) {
	if !s.Exists {
		return &jsonobj.Object{}, nil
	}
	return jsonobj.DecodeObject(s.Data)
}

// truthy mirrors Python truthiness for decoded JSON values.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		return strings.Trim(t.String(), "0.-+eE") != ""
	case *jsonobj.Object:
		return t.Len() > 0
	case []any:
		return len(t) > 0
	}
	return true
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
		return fail(msgTokenInvalid)
	}
	if !ascii {
		return fail(msgTokenASCII)
	}
	return nil
}

func setupScheme(s gatewayapi.AuthScheme) (gatewayapi.AuthScheme, error) {
	if s == "" {
		return gatewayapi.Bearer, nil
	}
	if !validScheme(s) {
		return "", fail(msgUnknownScheme)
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
	bearer, _ := get(env, "ANTHROPIC_AUTH_TOKEN").(string)
	apiKey, _ := get(env, "ANTHROPIC_API_KEY").(string)
	if (bearer != "") == (apiKey != "") {
		return credentials{}, fail(msgOneToken)
	}
	base, _ := get(env, "ANTHROPIC_BASE_URL").(string)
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
	return res, translate(err)
}

func setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	path := settingsPath(env, o)
	if fromDesktop(o) {
		p, err := claudedesktop.ReadActiveProfile(env, o.Extra["config-library"], o.Extra["desktop-config"])
		if err != nil {
			return target.Result{}, err
		}
		if err := validateSecret(p.Token); err != nil {
			return target.Result{}, err
		}
		return syncSettings(ctx, env, o, path, &credentials{p.Root, p.Token, p.Scheme}, p.Models, p.Sources, prefixSetup)
	}
	if o.Extra["desktop-config"] != "" || o.Extra["config-library"] != "" {
		return target.Result{}, fail(msgDesktopScope)
	}
	// Refuse a malformed destination before using the credentials.
	snap, err := snapshot(path)
	if err != nil {
		return target.Result{}, err
	}
	if _, err := objectOf(snap); err != nil {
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
	return syncSettings(ctx, env, o, path, &credentials{root, c.Token, scheme}, nil, nil, prefixSetup)
}

// Switch is not supported yet (Supports reports false for on/off).
func (code) Switch(context.Context, target.Env, bool, target.Options) (target.Result, error) {
	return target.Result{}, fail("Claude Code (Terminal) unterstützt on/off noch nicht.")
}

// Update refreshes the model list with the credentials stored in
// settings.json (port of update_cli_gateway_models.py main).
func (code) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	if o.Extra["auth-scheme"] != "" {
		return target.Result{}, fail(msgAuthScope)
	}
	if fromDesktop(o) || o.Extra["desktop-config"] != "" || o.Extra["config-library"] != "" {
		return target.Result{}, fail(msgUpdateScope)
	}
	res, err := syncSettings(ctx, env, o, settingsPath(env, o), nil, nil, nil, prefixSync)
	return res, translate(err)
}

// syncSettings is the reference's sync_settings: validate the local
// settings before contacting the gateway, fetch both catalogs, and write
// settings.json only if its JSON content changes. cred nil means the
// credentials stored in the settings; sources are Desktop files the run
// depends on, which must stay unchanged and differ from settings.json.
func syncSettings(ctx context.Context, env target.Env, o target.Options, path string, cred *credentials,
	seed []claudecat.Model, sources []fsx.Snapshot, prefix string,
) (target.Result, error) {
	snap, err := snapshot(path)
	if err != nil {
		return target.Result{}, err
	}
	current, err := objectOf(snap)
	if err != nil {
		return target.Result{}, err
	}
	if _, err := settingsEnv(current); err != nil {
		return target.Result{}, err
	}
	if _, _, err := pickerIndex(current); err != nil {
		return target.Result{}, err
	}
	if cred == nil {
		stored, err := credentialsFromSettings(current)
		if err != nil {
			return target.Result{}, err
		}
		cred = &stored
	}
	for _, s := range sources {
		if sameFile(path, s.Path) {
			return target.Result{}, fail(msgDistinct)
		}
	}
	rows, enrichment, warnings, err := claudecat.Fetch(ctx, gatewayapi.New(cred.token, cred.scheme, o.Timeout), cred.root)
	if err != nil {
		return target.Result{}, err
	}
	updated, err := BuildSettings(current, cred.root, cred.token, cred.scheme, rows, enrichment, seed)
	if err != nil {
		return target.Result{}, err
	}
	if truthy(get(current, "availableModels")) || truthy(get(current, "deniedModels")) {
		warnings = append(warnings, msgRestrictions)
	}
	for _, k := range externalVariables {
		if getenv(env, k) != "" {
			warnings = append(warnings, msgExternalVars)
			break
		}
	}
	res := target.Result{Warnings: warnings}
	for _, s := range append(slices.Clone(sources), snap) {
		if err := s.Check(); err != nil {
			if errors.Is(err, fsx.ErrConcurrentEdit) {
				err = fail(msgChanged)
			}
			return target.Result{}, err
		}
	}
	if old, err := jsonobj.Decode(snap.Data); !snap.Exists || err != nil || !jsonobj.Equal(old, updated) {
		raw, err := jsonobj.Encode(updated)
		if err != nil {
			return target.Result{}, err
		}
		applied, err := fsx.Apply([]fsx.Change{{Expected: snap, Data: raw}}, fsx.ApplyOptions{
			BackupRoot: backupRoot(env, o, path), Prefix: prefix, StateName: stateName,
			DryRun: o.DryRun, Now: env.Now,
		})
		if errors.Is(err, fsx.ErrConcurrentEdit) {
			err = fail(msgChanged)
		}
		if err != nil {
			return target.Result{}, err
		}
		res.Changed, res.BackupDir = applied.Changed, applied.BackupDir
	}
	switch {
	case o.DryRun:
	case len(res.Changed) > 0:
		res.Message = msgRestart
	default:
		res.Message = msgCurrent
	}
	return res, nil
}

// Status: Installed when the settings directory exists, Configured (and,
// until on/off exists, Active) when settings.json names a gateway base URL.
// It never fails.
func (code) Status(_ context.Context, env target.Env, o target.Options) target.Status {
	var st target.Status
	path := settingsPath(env, o)
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || !fi.IsDir() {
		return st
	}
	st.Installed = true
	snap, err := fsx.Read(path)
	if err != nil || !snap.Exists {
		return st
	}
	current, err := jsonobj.DecodeObject(snap.Data)
	if err != nil {
		return st
	}
	envObj, _ := get(current, "env").(*jsonobj.Object)
	if envObj == nil {
		return st
	}
	base, _ := get(envObj, "ANTHROPIC_BASE_URL").(string)
	if base == "" {
		return st
	}
	st.Configured, st.Active = true, true
	if root, err := gwurl.ClaudeRoot(base); err == nil {
		st.Detail = gwurl.ClaudeDisplayName(root)
	}
	return st
}

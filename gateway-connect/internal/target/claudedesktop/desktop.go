// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package claudedesktop wires Claude Desktop (third-party inference mode) to
// the gateway: it creates or updates a gateway profile in Desktop's profile
// library, switches between gateway and normal account mode, and refreshes
// the model list. Port of the reference's setup_desktop_gateway.py and
// update_desktop_gateway_models.py.
package claudedesktop

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"op-ai-gateway-connect/internal/claudecat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	prefixSetup  = "desktop-gateway-setup-"
	prefixSwitch = "desktop-gateway-switch-"
	prefixSync   = "desktop-gateway-sync-"

	appConfigName = "claude_desktop_config.json"

	msgDesktopConfigScope = "--desktop-config ist nur bei update möglich."
	msgAuthSchemeScope    = "--auth-scheme ist nur bei der Einrichtung möglich, nicht mit on, off oder update."

	msgSetupPermission  = "Dateizugriff verweigert. Claude schließen und Dateiberechtigungen prüfen."
	msgUpdatePermission = "Dateizugriff verweigert. Berechtigungen prüfen und Claude schließen, falls eine Datei gesperrt ist."
)

// appliedIDPattern is the looser appliedId check of the model updater.
var appliedIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type desktop struct{}

// New returns the Claude Desktop target.
func New() target.Target { return desktop{} }

func (desktop) ID() string { return "claude-desktop" }

func (desktop) Title() string { return "Claude Desktop" }

func (desktop) Supports(target.Action) bool { return true }

func (desktop) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: "config-library", Usage: "Claude-Profilbibliothek (Standard: aktuelles Benutzerkonto)"},
		{Name: "desktop-config", Usage: "Nur update: explizite Desktop-Profildatei statt aktivem Profil"},
		{Name: "manifest", Usage: "Credential-freies Alias-Manifest (Standard: ~/.claude/desktop-gateway-models.json)"},
		{Name: "backup-dir", Usage: "Verzeichnis für private Sicherungen (Standard: ~/.claude/backups)"},
		{Name: "auth-scheme", Usage: "Nur setup: Gateway-Authentifizierung bearer oder x-api-key (Standard: bearer)"},
	}
}

func (desktop) NeedsCredentials(a target.Action, _ target.Options) bool {
	return a == target.ActionSetup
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
// reference's German messages; all other errors pass through unchanged.
func translate(err error, permission, generic string) error {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	if err == nil || !errors.As(err, &pathErr) && !errors.As(err, &linkErr) && !errors.As(err, &sysErr) {
		return err
	}
	if errors.Is(err, fs.ErrPermission) {
		return &wrappedError{permission, err}
	}
	return &wrappedError{generic, err}
}

func libraryDir(env target.Env, o target.Options, hint string) (string, error) {
	if dir := o.Extra["config-library"]; dir != "" {
		return absolute(env, dir), nil
	}
	dir := DefaultConfigLibrary(env)
	if dir == "" {
		return "", fail("Desktop-Bibliothek nicht automatisch erkannt; " + hint + " angeben.")
	}
	return absolute(env, dir), nil
}

func manifestPath(env target.Env, o target.Options) string {
	if p := o.Extra["manifest"]; p != "" {
		return absolute(env, p)
	}
	return filepath.Join(env.Home, ".claude", "desktop-gateway-models.json")
}

func backupRoot(env target.Env, o target.Options) string {
	if p := o.Extra["backup-dir"]; p != "" {
		return absolute(env, p)
	}
	return filepath.Join(env.Home, ".claude", "backups")
}

func applyOptions(env target.Env, o target.Options, prefix string) fsx.ApplyOptions {
	return fsx.ApplyOptions{BackupRoot: backupRoot(env, o), Prefix: prefix, DryRun: o.DryRun, Now: env.Now}
}

// existingModels returns the profile's inferenceModels (absent = none).
func existingModels(config map[string]any) ([]claudecat.Model, error) {
	v, ok := config["inferenceModels"]
	if !ok {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fail("inferenceModels muss eine Liste sein.")
	}
	out := make([]claudecat.Model, 0, len(list))
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, fail("Die vorhandene Desktop-Modellliste ist ungültig.")
		}
		out = append(out, m)
	}
	return out, nil
}

func modelList(models []claudecat.Model) []any {
	out := make([]any, len(models))
	for i, m := range models {
		out[i] = m
	}
	return out
}

func validateToken(token string) error {
	bad := strings.TrimSpace(token) == "" || token != strings.TrimSpace(token)
	ascii := true
	for _, r := range token {
		bad = bad || r < 32 || r == 127
		ascii = ascii && r < 128
	}
	if bad {
		return fail("Der Gateway-Token ist leer oder enthält ungültige Zeichen.")
	}
	if !ascii {
		return fail("Der Gateway-Token muss ASCII-Zeichen enthalten.")
	}
	return nil
}

func setupScheme(s gatewayapi.AuthScheme) (gatewayapi.AuthScheme, error) {
	switch s {
	case "":
		return gatewayapi.Bearer, nil
	case gatewayapi.Bearer, gatewayapi.XAPIKey:
		return s, nil
	}
	return "", fail("Unbekanntes Authentifizierungsschema; erwartet bearer oder x-api-key.")
}

// Setup creates or updates the gateway profile, writes the manifest and
// activates third-party mode (port of setup_desktop_gateway.py run).
func (desktop) Setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	res, err := setup(ctx, env, c, o)
	return res, translate(err, msgSetupPermission, msgSetupFailed)
}

func setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	if o.Extra["desktop-config"] != "" {
		return target.Result{}, fail(msgDesktopConfigScope)
	}
	dir, err := libraryDir(env, o, "--config-library")
	if err != nil {
		return target.Result{}, err
	}
	lib, err := readLibrary(dir, true)
	if err != nil {
		return target.Result{}, err
	}
	appPath := filepath.Join(filepath.Dir(dir), appConfigName)
	manifest := manifestPath(env, o)
	_, appSeen := lib.expected.find(appPath)
	_, manifestSeen := lib.expected.find(manifest)
	if appSeen || manifestSeen || appPath == manifest ||
		filepath.Dir(resolvePath(manifest)) == resolvePath(dir) {
		return target.Result{}, fail(msgDistinct)
	}
	appSnap, err := snapshot(appPath)
	if err != nil {
		return target.Result{}, err
	}
	manifestSnap, err := snapshot(manifest)
	if err != nil {
		return target.Result{}, err
	}
	lib.expected = append(lib.expected, appSnap, manifestSnap)
	appConfig, err := objectOf(appSnap)
	if err != nil {
		return target.Result{}, err
	}
	// Validate an existing manifest before the network, keeping corrupt data.
	if _, err := objectOf(manifestSnap); err != nil {
		return target.Result{}, err
	}
	existing, err := existingModels(lib.config)
	if err != nil {
		return target.Result{}, err
	}

	root, err := gwurl.ClaudeRoot(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	if err := validateToken(c.Token); err != nil {
		return target.Result{}, err
	}
	scheme, err := setupScheme(c.Scheme)
	if err != nil {
		return target.Result{}, err
	}
	rows, enrichment, warnings, err := claudecat.Fetch(ctx, gatewayapi.New(c.Token, scheme, o.Timeout), root)
	if err != nil {
		return target.Result{}, err
	}
	models, modelWarnings, err := claudecat.BuildModels(rows, existing)
	if err != nil {
		return target.Result{}, err
	}
	catalog, err := claudecat.BuildManifest(root, rows, enrichment, models)
	if err != nil {
		return target.Result{}, err
	}

	updated := deepCopy(lib.config).(map[string]any)
	for k, v := range map[string]any{
		"inferenceProvider": "gateway", "inferenceCredentialKind": "static",
		"inferenceGatewayBaseUrl": root, "inferenceGatewayApiKey": c.Token,
		"inferenceGatewayAuthScheme": string(scheme), "inferenceModels": modelList(models),
		"modelDiscoveryEnabled": true, "builtinBrowserEnabled": true,
	} {
		updated[k] = v
	}
	nameGateway(lib.meta, updated, lib.meta["appliedId"].(string), root)
	appConfig["deploymentMode"] = "3p"
	// Activate only after the profile and manifest are present.
	applied, err := applySetup(lib.expected, []desiredFile{
		{lib.configPath, updated}, {manifest, catalog}, {lib.metaPath(), lib.meta}, {appPath, appConfig},
	}, applyOptions(env, o, prefixSetup))
	if err != nil {
		return target.Result{}, err
	}
	res := target.Result{
		Changed: applied.Changed, BackupDir: applied.BackupDir,
		Warnings: append(warnings, modelWarnings...),
	}
	if !o.DryRun {
		res.Message = "Gateway eingerichtet. Claude vollständig neu starten."
	}
	return res, nil
}

// Switch changes Desktop's mode preference between the stored gateway
// profile (on) and the normal Claude account (off) without signing out or
// erasing profiles. It never contacts the gateway.
func (desktop) Switch(_ context.Context, env target.Env, on bool, o target.Options) (target.Result, error) {
	res, err := switchMode(env, on, o)
	return res, translate(err, msgSetupPermission, msgSetupFailed)
}

func switchMode(env target.Env, on bool, o target.Options) (target.Result, error) {
	if o.Extra["auth-scheme"] != "" {
		return target.Result{}, fail(msgAuthSchemeScope)
	}
	if o.Extra["desktop-config"] != "" {
		return target.Result{}, fail(msgDesktopConfigScope)
	}
	dir, err := libraryDir(env, o, "--config-library")
	if err != nil {
		return target.Result{}, err
	}
	lib, err := readLibrary(dir, false)
	if err != nil {
		return target.Result{}, err
	}
	appPath := filepath.Join(filepath.Dir(dir), appConfigName)
	appSnap, err := snapshot(appPath)
	if err != nil {
		return target.Result{}, err
	}
	lib.expected = append(lib.expected, appSnap)
	appConfig, err := objectOf(appSnap)
	if err != nil {
		return target.Result{}, err
	}
	config := lib.config
	if truthy(lib.meta["hybridPointer"]) || bootstrapActive(config) {
		return target.Result{}, fail("Das aktive Profil nutzt eine Bootstrap-/Organisationsverbindung. Den Modus dafür in Claude wechseln.")
	}
	if mode := config["deploymentMode"]; mode != nil && mode != "any" || config["disableDeploymentModeChooser"] == true {
		return target.Result{}, fail("Eine Modusvorgabe im aktiven Profil verhindert den freien Wechsel. Profil in Claude prüfen.")
	}
	var want []desiredFile
	mode, message := "1p", "Normaler Claude-Account ausgewählt. Claude vollständig neu starten; falls nötig dort anmelden."
	if on {
		if lib.configPath == "" || config["inferenceProvider"] != "gateway" {
			return target.Result{}, fail("Kein aktives Gateway-Profil gespeichert. Zuerst Gateway einrichten oder das gewünschte Profil in Claude wählen.")
		}
		base, _ := config["inferenceGatewayBaseUrl"].(string)
		root, err := gwurl.ClaudeRoot(base)
		if err != nil {
			return target.Result{}, err
		}
		updated := deepCopy(config).(map[string]any)
		updated["builtinBrowserEnabled"] = true
		nameGateway(lib.meta, updated, lib.meta["appliedId"].(string), root)
		want = append(want, desiredFile{lib.configPath, updated}, desiredFile{lib.metaPath(), lib.meta})
		mode, message = "3p", "Gateway aktiviert. Claude vollständig neu starten."
	}
	appConfig["deploymentMode"] = mode
	want = append(want, desiredFile{appPath, appConfig})
	applied, err := applySetup(lib.expected, want, applyOptions(env, o, prefixSwitch))
	if err != nil {
		return target.Result{}, err
	}
	res := target.Result{Changed: applied.Changed, BackupDir: applied.BackupDir}
	if !o.DryRun {
		res.Message = message
	}
	return res, nil
}

// selectedConfig returns the profile to update: the explicit
// --desktop-config, or the library's applied profile together with the
// metadata snapshot it was selected from.
func selectedConfig(env target.Env, o target.Options) (string, *fsx.Snapshot, error) {
	if explicit := o.Extra["desktop-config"]; explicit != "" {
		return absolute(env, explicit), nil, nil
	}
	dir, err := libraryDir(env, o, "--desktop-config oder --config-library")
	if err != nil {
		return "", nil, err
	}
	metaPath := filepath.Join(dir, "_meta.json")
	if !isFile(metaPath) {
		return "", nil, fail("Keine aktive Claude-Konfigurationsbibliothek gefunden. Gateway-Profil in Claude einrichten " +
			"oder --desktop-config/--config-library angeben.")
	}
	snap, err := fsx.Read(metaPath)
	if err != nil {
		return "", nil, err
	}
	v, err := readJSON(snap.Data)
	if err != nil {
		return "", nil, err
	}
	meta, _ := v.(map[string]any)
	active, ok := meta["appliedId"].(string)
	if !ok || !appliedIDPattern.MatchString(active) {
		return "", nil, fail("Keine gültige appliedId in der Claude-Konfigurationsbibliothek.")
	}
	return filepath.Join(dir, active+".json"), &snap, nil
}

// gatewayCredentials extracts the stored static gateway connection.
func gatewayCredentials(config map[string]any) (root, secret string, scheme gatewayapi.AuthScheme, err error) {
	base, _ := config["inferenceGatewayBaseUrl"].(string)
	if base == "" {
		return "", "", "", fail("inferenceGatewayBaseUrl fehlt.")
	}
	if root, err = gwurl.ClaudeRoot(base); err != nil {
		return "", "", "", err
	}
	kind, hasKind := config["inferenceCredentialKind"]
	secret, ok := config["inferenceGatewayApiKey"].(string)
	if hasKind && kind != "static" || !ok || strings.TrimSpace(secret) == "" {
		return "", "", "", fail(msgNoStaticToken)
	}
	if strings.ContainsAny(secret, "\r\n") {
		return "", "", "", fail("Ungültiger statischer Gateway-Token.")
	}
	scheme = gatewayapi.Bearer
	if v, present := config["inferenceGatewayAuthScheme"]; present {
		s, _ := v.(string)
		scheme = gatewayapi.AuthScheme(s)
	}
	if scheme != gatewayapi.Bearer && scheme != gatewayapi.XAPIKey {
		return "", "", "", fail("Unbekanntes inferenceGatewayAuthScheme; erwartet bearer oder x-api-key.")
	}
	return root, secret, scheme, nil
}

// Update refreshes the active profile's model list and the manifest with
// the stored credentials (port of update_desktop_gateway_models.py run).
func (desktop) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	res, err := update(ctx, env, o)
	return res, translate(err, msgUpdatePermission, msgUpdateFailed)
}

func update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	if o.Extra["auth-scheme"] != "" {
		return target.Result{}, fail(msgAuthSchemeScope)
	}
	configPath, selection, err := selectedConfig(env, o)
	if err != nil {
		return target.Result{}, err
	}
	snap, err := fsx.Read(configPath)
	if err != nil {
		return target.Result{}, err
	}
	if !snap.Exists {
		return target.Result{}, fail(msgConfigMissing + configPath)
	}
	config, err := objectOf(snap)
	if err != nil {
		return target.Result{}, err
	}
	if config["inferenceProvider"] != "gateway" {
		return target.Result{}, fail("Das aktive Desktop-Profil verwendet keinen Gateway-Provider.")
	}
	root, secret, scheme, err := gatewayCredentials(config)
	if err != nil {
		return target.Result{}, err
	}
	existing, err := existingModels(config)
	if err != nil {
		return target.Result{}, err
	}
	rows, enrichment, warnings, err := claudecat.Fetch(ctx, gatewayapi.New(secret, scheme, o.Timeout), root)
	if err != nil {
		return target.Result{}, err
	}
	models, modelWarnings, err := claudecat.BuildModels(rows, existing)
	if err != nil {
		return target.Result{}, err
	}
	if hadAliases(existing) && !anyGenerated(rows) {
		return target.Result{}, fail("Keine automatischen Aliase geliefert. Gateway-Schalter prüfen; bisherige Liste bleibt erhalten.")
	}
	updated := deepCopy(config).(map[string]any)
	updated["inferenceModels"] = modelList(models)
	// Desktop enriches the explicit list with /v1/models descriptions by exact ID.
	updated["modelDiscoveryEnabled"] = true
	catalog, err := claudecat.BuildManifest(root, rows, enrichment, models)
	if err != nil {
		return target.Result{}, err
	}
	if selection != nil {
		now, err := fsx.Read(selection.Path)
		if err != nil {
			return target.Result{}, err
		}
		if !now.Exists || !bytes.Equal(now.Data, selection.Data) {
			return target.Result{}, fail("Das aktive Claude-Profil wurde parallel geändert. Abgleich erneut starten.")
		}
	}
	synced, err := applySync(configPath, snap.Data, updated, manifestPath(env, o), catalog,
		applyOptions(env, o, prefixSync))
	if err != nil {
		return target.Result{}, err
	}
	res := target.Result{
		Changed: synced.Apply.Changed, BackupDir: synced.Apply.BackupDir,
		Warnings: append(warnings, modelWarnings...),
	}
	switch {
	case !synced.ConfigChanged:
		res.Message = "Die Desktop-Modellliste ist aktuell; kein Neustart erforderlich."
	case o.DryRun:
		res.Message = "Vorschau: Claude nach dem Anwenden vollständig neu starten."
	default:
		res.Message = "Claude vollständig neu starten, damit die neue Modellliste geladen wird."
	}
	return res, nil
}

func hadAliases(models []claudecat.Model) bool {
	for _, m := range models {
		if name, _ := m["name"].(string); strings.HasPrefix(name, claudecat.AliasPrefix) {
			return true
		}
	}
	return false
}

func anyGenerated(rows []gatewayapi.Row) bool {
	for _, row := range rows {
		if truthy(row["original_model_id"]) {
			return true
		}
	}
	return false
}

// Status reports whether the profile library exists, an applied gateway
// profile is stored and third-party mode is selected. It never fails.
func (desktop) Status(_ context.Context, env target.Env, o target.Options) target.Status {
	var st target.Status
	dir, err := libraryDir(env, o, "--config-library")
	if err != nil {
		return st
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return st
	}
	st.Installed = true
	if app, err := readObjectFile(filepath.Join(filepath.Dir(dir), appConfigName)); err == nil {
		st.Active = app["deploymentMode"] == "3p"
	}
	meta, err := readObjectFile(filepath.Join(dir, "_meta.json"))
	if err != nil {
		return st
	}
	active, _ := meta["appliedId"].(string)
	if !appliedIDPattern.MatchString(active) {
		return st
	}
	config, err := readObjectFile(filepath.Join(dir, active+".json"))
	if err != nil || config["inferenceProvider"] != "gateway" {
		return st
	}
	st.Configured = true
	if base, ok := config["inferenceGatewayBaseUrl"].(string); ok {
		if root, err := gwurl.ClaudeRoot(base); err == nil {
			st.Detail = gwurl.ClaudeDisplayName(root)
		}
	}
	if st.Detail == "" {
		st.Detail, _ = config["deploymentDisplayName"].(string)
	}
	return st
}

// readObjectFile reads an existing JSON object file.
func readObjectFile(path string) (map[string]any, error) {
	snap, err := fsx.Read(path)
	if err != nil {
		return nil, err
	}
	if !snap.Exists {
		return nil, fs.ErrNotExist
	}
	return objectOf(snap)
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"path/filepath"
	"slices"
	"strings"
)

// SwitchStateFile, next to settings.json, keeps the values of the managed
// keys for both modes. While the account mode is active it holds the
// gateway token, so it is written private like settings.json.
const SwitchStateFile = "gateway-switch-state.json"

const (
	prefixSwitch = "cli-gateway-switch-"

	modeGateway = "gateway"
	modeAccount = "account"

	// Managed keys read by name; "env." keys live in the env object.
	keyBaseURL   = "env.ANTHROPIC_BASE_URL"
	keyAuthToken = "env.ANTHROPIC_AUTH_TOKEN"
	keyAPIKey    = "env.ANTHROPIC_API_KEY"

	// envMarker in ModeValues records that settings.json had an env object.
	envMarker = "env"

	msgRestartOff     = "Claude Code im Terminal neu starten."
	msgAlreadyGateway = "Claude Code im Terminal nutzt bereits das Gateway."
	msgAlreadyAccount = "Claude Code im Terminal nutzt bereits den normalen Claude-Account."
	msgNoAccount      = "Keine früheren Account-Einstellungen gespeichert; Claude-Standardeinstellungen werden verwendet."
	msgNoGateway      = "Kein Gateway gespeichert. Zuerst „Gateway einrichten“ ausführen."
	msgBrokenState    = "Ungültige gateway-switch-state.json; private Sicherung wiederherstellen."
	msgSwitchChanged  = "Claude-Dateien wurden parallel geändert; Umschaltung erneut starten."
	msgSwitchFailed   = "CLI-Umschaltung fehlgeschlagen; Dateien und Berechtigungen prüfen."
	msgStoredUpdated  = "Die gespeicherte Gateway-Modellliste wurde aktualisiert; sie gilt nach dem Einschalten des Gateways."
	msgTokenKept      = "Der Gateway-Token bleibt in gateway-switch-state.json gespeichert; Datei und Sicherungen nicht weitergeben."
)

// managedKeys are exactly the settings setup writes; a switch never touches
// anything else. "env." keys live in the env object.
var managedKeys = []string{
	keyBaseURL, keyAuthToken, keyAPIKey,
	"env.ANTHROPIC_MODEL", "env.ANTHROPIC_DEFAULT_MODEL",
	"env.ANTHROPIC_DEFAULT_OPUS_MODEL", "env.ANTHROPIC_DEFAULT_SONNET_MODEL",
	"env.ANTHROPIC_DEFAULT_HAIKU_MODEL", "env.ANTHROPIC_DEFAULT_FABLE_MODEL",
	"env.ANTHROPIC_SMALL_FAST_MODEL", "model", "modelPicker",
}

// credentialKeys are the managed keys holding the gateway token.
var credentialKeys = []string{keyAuthToken, keyAPIKey}

// beforeSwitchApply is a test hook called right before the switch writes.
var beforeSwitchApply func()

// ModeValues are the managed keys of one mode with their JSON values. An
// absent key was not set; an empty string is a present value. The key
// "env" (value true) records that the env object existed.
type ModeValues map[string]json.RawMessage

// switchState is the content of SwitchStateFile; nil means not stored.
type switchState struct {
	gateway, account ModeValues
}

func encodeRaw(v any) (json.RawMessage, error) {
	raw, err := jsonobj.Encode(v)
	return bytes.TrimSuffix(raw, []byte("\n")), err
}

// managedSlot returns the object holding key and the name within it; env
// is nil when settings has no env object.
func managedSlot(settings, env *jsonobj.Object, key string) (*jsonobj.Object, string) {
	if name, ok := strings.CutPrefix(key, "env."); ok {
		return env, name
	}
	return settings, key
}

// Capture returns the managed keys of settings with their values.
func Capture(settings *jsonobj.Object) ModeValues {
	v := ModeValues{}
	if settings == nil {
		return v
	}
	env, _ := targetutil.Get(settings, "env").(*jsonobj.Object)
	if env != nil {
		v[envMarker] = json.RawMessage("true")
	}
	for _, key := range managedKeys {
		obj, name := managedSlot(settings, env, key)
		if obj == nil {
			continue
		}
		if val, ok := obj.Get(name); ok {
			if raw, err := encodeRaw(val); err == nil {
				v[key] = raw
			}
		}
	}
	return v
}

// Restore returns a copy of settings whose managed keys are exactly those
// of v (keys absent from v are removed); all other keys stay as they are.
// An env object left empty is dropped unless v records that it existed.
func Restore(settings *jsonobj.Object, v ModeValues) *jsonobj.Object {
	out := &jsonobj.Object{}
	if settings != nil {
		out = jsonobj.DeepCopy(settings).(*jsonobj.Object)
	}
	env, _ := targetutil.Get(out, "env").(*jsonobj.Object)
	if env == nil {
		env = &jsonobj.Object{}
	}
	for _, key := range managedKeys {
		obj, name := managedSlot(out, env, key)
		raw, ok := v[key]
		if !ok {
			obj.Delete(name)
			continue
		}
		if val, err := jsonobj.Decode(raw); err == nil {
			obj.Set(name, val)
		}
	}
	if _, existed := v[envMarker]; env.Len() == 0 && !existed {
		out.Delete("env")
	} else {
		out.Set("env", env)
	}
	return out
}

// CurrentMode is "gateway" when settings name a gateway base URL, else
// "account".
func CurrentMode(settings *jsonobj.Object) string {
	if settings == nil {
		return modeAccount
	}
	env, _ := targetutil.Get(settings, "env").(*jsonobj.Object)
	if env == nil {
		return modeAccount
	}
	if base, _ := targetutil.Get(env, "ANTHROPIC_BASE_URL").(string); base != "" {
		return modeGateway
	}
	return modeAccount
}

// stringValue returns v[key] when it is a JSON string.
func stringValue(v ModeValues, key string) string {
	raw, ok := v[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// withoutCredentials drops the token: while the gateway is active it is in
// settings.json, and the state file holds it only while it is not.
func withoutCredentials(v ModeValues) ModeValues {
	if v == nil {
		return nil
	}
	out := ModeValues{}
	for k, raw := range v {
		if !slices.Contains(credentialKeys, k) {
			out[k] = raw
		}
	}
	return out
}

func statePath(settings string) string {
	return filepath.Join(filepath.Dir(settings), SwitchStateFile)
}

// loadState reads the switch state; a missing file stores nothing.
func loadState(path string) (fsx.Snapshot, switchState, error) {
	snap, err := targetutil.Snapshot(path)
	if err != nil || !snap.Exists {
		return snap, switchState{}, err
	}
	st, ok := parseState(snap.Data)
	if !ok {
		return snap, switchState{}, targetutil.Fail(msgBrokenState)
	}
	return snap, st, nil
}

func parseState(data []byte) (switchState, bool) {
	o, err := jsonobj.DecodeObject(data)
	if err != nil {
		return switchState{}, false
	}
	keys := o.Keys()
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"account", "gateway", "schema"}) {
		return switchState{}, false
	}
	if n, ok := targetutil.Get(o, "schema").(json.Number); !ok || n.String() != "1" {
		return switchState{}, false
	}
	gateway, okG := parseMode(targetutil.Get(o, "gateway"), true)
	account, okA := parseMode(targetutil.Get(o, "account"), false)
	return switchState{gateway: gateway, account: account}, okG && okA
}

// parseMode validates one stored mode: only managed keys and the env
// marker, env values as strings, a gateway base URL (any non-empty string)
// for the gateway and none for the account.
func parseMode(v any, gateway bool) (ModeValues, bool) {
	if v == nil {
		return nil, true
	}
	o, ok := v.(*jsonobj.Object)
	if !ok {
		return nil, false
	}
	out := ModeValues{}
	for _, k := range o.Keys() {
		val := targetutil.Get(o, k)
		switch {
		case k == envMarker:
			if val != true {
				return nil, false
			}
		case slices.Contains(managedKeys, k):
			if _, isString := val.(string); strings.HasPrefix(k, "env.") && !isString {
				return nil, false
			}
		default:
			return nil, false
		}
		raw, err := encodeRaw(val)
		if err != nil {
			return nil, false
		}
		out[k] = raw
	}
	// The switch restores what the user had; the URL itself is checked by
	// setup and update when they contact the gateway.
	if hasBase := stringValue(out, keyBaseURL) != ""; hasBase != gateway {
		return nil, false
	}
	return out, true
}

func modeObject(v ModeValues) any {
	if v == nil {
		return nil
	}
	o := &jsonobj.Object{}
	for _, k := range append([]string{envMarker}, managedKeys...) {
		if raw, ok := v[k]; ok {
			if val, err := jsonobj.Decode(raw); err == nil {
				o.Set(k, val)
			}
		}
	}
	return o
}

func (s switchState) object() *jsonobj.Object {
	o := &jsonobj.Object{}
	o.Set("schema", json.Number("1"))
	o.Set("gateway", modeObject(s.gateway))
	o.Set("account", modeObject(s.account))
	return o
}

// jsonChange writes v to the snapshot's file, keeping its bytes when the
// JSON content is unchanged.
func jsonChange(snap fsx.Snapshot, v any) (fsx.Change, error) {
	if snap.Exists {
		if old, err := jsonobj.Decode(snap.Data); err == nil && jsonobj.Equal(old, v) {
			return fsx.Change{Expected: snap, Data: snap.Data}, nil
		}
	}
	raw, err := jsonobj.Encode(v)
	return fsx.Change{Expected: snap, Data: raw}, err
}

// applyChanges writes the changes in order with one backup next to
// settings.json; a concurrent edit becomes the German message changed.
func applyChanges(env target.Env, o target.Options, settings, prefix, changed string, changes ...fsx.Change) (fsx.ApplyResult, error) {
	applied, err := fsx.Apply(changes, fsx.ApplyOptions{
		BackupRoot: backupRoot(env, o, settings), Prefix: prefix, StateName: stateName,
		DryRun: o.DryRun, Now: env.Now,
	})
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		err = targetutil.Fail(changed)
	}
	return applied, err
}

// readSettings reads settings.json as a JSON object whose env, if present,
// is an object of strings.
func readSettings(path string) (fsx.Snapshot, *jsonobj.Object, error) {
	snap, err := targetutil.Snapshot(path)
	if err != nil {
		return fsx.Snapshot{}, nil, err
	}
	current, err := targetutil.ObjectOf(snap)
	if err != nil {
		return fsx.Snapshot{}, nil, err
	}
	if _, err := envObject(current); err != nil {
		return fsx.Snapshot{}, nil, err
	}
	return snap, current, nil
}

// Switch moves the Claude Code CLI between the gateway (on) and the normal
// Claude account (off) by exchanging the managed keys of settings.json with
// the values stored for the other mode. It never contacts the gateway.
func (code) Switch(_ context.Context, env target.Env, on bool, o target.Options) (target.Result, error) {
	res, err := switchMode(env, on, o)
	return res, targetutil.Translate(err, msgSwitchFailed, msgSwitchFailed)
}

func switchMode(env target.Env, on bool, o target.Options) (target.Result, error) {
	if err := checkNonSetupFlags(o); err != nil {
		return target.Result{}, err
	}
	path := settingsPath(env, o)
	snap, current, err := readSettings(path)
	if err != nil {
		return target.Result{}, err
	}
	stateSnap, saved, err := loadState(statePath(path))
	if err != nil {
		return target.Result{}, err
	}
	if on == (CurrentMode(current) == modeGateway) {
		return alreadyInMode(on, o.DryRun), nil
	}
	var res target.Result
	updated, err := exchangeModes(&saved, current, on, &res)
	if err != nil {
		return target.Result{}, err
	}
	stateChange, err := jsonChange(stateSnap, saved.object())
	if err != nil {
		return target.Result{}, err
	}
	settingsChange, err := jsonChange(snap, updated)
	if err != nil {
		return target.Result{}, err
	}
	if beforeSwitchApply != nil {
		beforeSwitchApply()
	}
	applied, err := applyChanges(env, o, path, prefixSwitch, msgSwitchChanged, stateChange, settingsChange)
	if err != nil {
		return target.Result{}, err
	}
	res.Changed, res.BackupDir = applied.Changed, applied.BackupDir
	if !o.DryRun {
		finishSwitch(&res, on)
	}
	return res, nil
}

// alreadyInMode is the result of switching to the active mode.
func alreadyInMode(on, dryRun bool) target.Result {
	var res target.Result
	if !dryRun {
		res.Message = msgAlreadyAccount
		if on {
			res.Message = msgAlreadyGateway
		}
	}
	return res
}

// exchangeModes stores the current managed values for the mode being left
// and returns the settings with the values of the mode being entered.
func exchangeModes(saved *switchState, current *jsonobj.Object, on bool, res *target.Result) (*jsonobj.Object, error) {
	if on {
		if stringValue(saved.gateway, keyAuthToken) == "" && stringValue(saved.gateway, keyAPIKey) == "" {
			return nil, targetutil.Fail(msgNoGateway)
		}
		saved.account = Capture(current)
		updated := Restore(current, saved.gateway)
		saved.gateway = withoutCredentials(saved.gateway)
		return updated, nil
	}
	saved.gateway = Capture(current)
	if saved.account == nil {
		res.Warnings = append(res.Warnings, msgNoAccount)
	}
	return Restore(current, saved.account), nil
}

// finishSwitch sets the restart hint; after off the token lives on in the
// switch state only.
func finishSwitch(res *target.Result, on bool) {
	if on {
		res.Message = msgRestart
		return
	}
	res.Message = msgRestartOff
	res.Warnings = append(res.Warnings, msgTokenKept)
}

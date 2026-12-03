// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	"bytes"
	"context"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const (
	msgNoAccountWant = "Keine früheren Account-Einstellungen gespeichert; Claude-Standardeinstellungen werden verwendet."
	msgTokenKeptWant = "Der Gateway-Token bleibt in gateway-switch-state.json gespeichert; Datei und Sicherungen nicht weitergeben."
	msgNoGatewayWant = "Kein Gateway gespeichert. Zuerst „Gateway einrichten“ ausführen."
	msgBrokenWant    = "Ungültige gateway-switch-state.json; private Sicherung wiederherstellen."
	aliasC           = "anthropic-local-333333333333"
)

// accountSettings is a normal-account settings.json: managed keys with a
// value, one present but empty, others absent, plus unrelated settings.
const accountSettings = `{
   "theme": "dark",
   "model": "opus",
   "env": {
      "KEEP": "yes",
      "ANTHROPIC_MODEL": "claude-opus-4-7",
      "ANTHROPIC_SMALL_FAST_MODEL": ""
   },
   "permissions": {
      "deny": [
         "Bash(rm *)"
      ]
   },
   "plugins": {
      "enabledPlugins": {
         "tool@market": true
      }
   }
}
`

func (r *rig) statePath() string { return filepath.Join(r.root, SwitchStateFile) }

func (r *rig) setupWith(t *testing.T, c *catalog) target.Result {
	t.Helper()
	res, err := New().Setup(context.Background(), r.env, target.Connection{Root: c.url, Token: token}, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *rig) switchTo(t *testing.T, on bool) target.Result {
	t.Helper()
	res, err := New().Switch(context.Background(), r.env, on, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *rig) state(t *testing.T) map[string]any {
	t.Helper()
	return parse(t, readFile(t, r.statePath()))
}

// valueBytes is the key-order-preserving encoding of settings[key].
func valueBytes(t *testing.T, raw []byte, key string) string {
	t.Helper()
	o, err := jsonobj.DecodeObject(raw)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := o.Get(key)
	if !ok {
		return "<absent>"
	}
	out, err := jsonobj.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	x, errA := jsonobj.Decode(a)
	y, errB := jsonobj.Decode(b)
	if errA != nil || errB != nil {
		t.Fatalf("decode: %v / %v", errA, errB)
	}
	return jsonobj.Equal(x, y)
}

func backupDirs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// assertAccountRestored checks the managed keys of accountSettings.
func assertAccountRestored(t *testing.T, raw []byte) {
	t.Helper()
	got := parse(t, raw)
	want := parse(t, []byte(accountSettings))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("settings %v want %v", got, want)
	}
	for _, key := range []string{"theme", "permissions", "plugins"} {
		if valueBytes(t, raw, key) != valueBytes(t, []byte(accountSettings), key) {
			t.Fatalf("%s changed: %s", key, valueBytes(t, raw, key))
		}
	}
}

func TestFirstSetupRecordsAccountValues(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	res := r.setupWith(t, c)
	if !reflect.DeepEqual(res.Changed, []string{r.statePath(), r.settings}) {
		t.Fatalf("changed %v", res.Changed)
	}
	st := r.state(t)
	if st["schema"] != float64(1) {
		t.Fatalf("schema %v", st["schema"])
	}
	wantAccount := map[string]any{
		"env": true, "env.ANTHROPIC_MODEL": "claude-opus-4-7", "env.ANTHROPIC_SMALL_FAST_MODEL": "", "model": "opus",
	}
	if !reflect.DeepEqual(st["account"], wantAccount) {
		t.Fatalf("account %v", st["account"])
	}
	gw, _ := st["gateway"].(map[string]any)
	settings := parse(t, readFile(t, r.settings))
	if gw["env.ANTHROPIC_BASE_URL"] != c.url || gw["model"] != settings["model"] ||
		!reflect.DeepEqual(gw["modelPicker"], settings["modelPicker"]) {
		t.Fatalf("gateway %v", gw)
	}
	if envOf(settings)["ANTHROPIC_BASE_URL"] != c.url {
		t.Fatal("gateway not active")
	}
	if st := New().Status(context.Background(), r.env, r.opts()); !st.Configured || !st.Active || st.Detail == "" {
		t.Fatalf("status %+v", st)
	}
}

func TestSwitchOffRestoresAccountValuesAndKeepsOtherSettings(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	r.setupWith(t, c)
	c.fail = true
	res := r.switchTo(t, false)
	if res.Message != "Claude Code im Terminal neu starten." || !reflect.DeepEqual(res.Warnings, []string{msgTokenKeptWant}) {
		t.Fatalf("result %+v", res)
	}
	if !reflect.DeepEqual(res.Changed, []string{r.statePath(), r.settings}) ||
		!strings.HasPrefix(filepath.Base(res.BackupDir), "cli-gateway-switch-") {
		t.Fatalf("result %+v", res)
	}
	assertAccountRestored(t, readFile(t, r.settings))
	st := New().Status(context.Background(), r.env, r.opts())
	if !st.Installed || !st.Configured || st.Active || st.Detail == "" {
		t.Fatalf("status %+v", st)
	}
	// on → off again restores the same account values.
	r.switchTo(t, true)
	r.switchTo(t, false)
	assertAccountRestored(t, readFile(t, r.settings))
}

func TestSwitchOnRestoresGatewayValuesWithoutRequests(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	r.setupWith(t, c)
	gateway := readFile(t, r.settings)
	c.clear()
	c.fail = true
	r.switchTo(t, false)
	res := r.switchTo(t, true)
	if res.Message != "Claude Code im Terminal neu starten und /model öffnen." || len(res.Warnings) != 0 {
		t.Fatalf("result %+v", res)
	}
	if !sameJSON(t, readFile(t, r.settings), gateway) {
		t.Fatalf("gateway values not restored:\n%s\nwant\n%s", readFile(t, r.settings), gateway)
	}
	if len(c.reqs()) != 0 {
		t.Fatalf("requests %v", c.reqs())
	}
}

func TestSwitchRoundTripIsLossless(t *testing.T) {
	for name, account := range map[string]string{
		"managed and other keys": accountSettings,
		"no env object":          "{\n   \"theme\": \"light\"\n}\n",
		"empty env object":       "{\n   \"env\": {},\n   \"model\": \"sonnet\"\n}\n",
		"no settings file":       "",
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			c := newCatalog(t)
			if account != "" {
				writeFile(t, r.settings, account)
			}
			r.setupWith(t, c)
			c.fail = true
			r.switchTo(t, false)
			first := readFile(t, r.settings)
			if account != "" && !sameJSON(t, first, []byte(account)) {
				t.Fatalf("off: %s want %s", first, account)
			}
			if account == "" && !sameJSON(t, first, []byte("{}")) {
				t.Fatalf("off: %s", first)
			}
			r.switchTo(t, true)
			r.switchTo(t, false)
			if second := readFile(t, r.settings); !bytes.Equal(second, first) {
				t.Fatalf("second off:\n%s\nfirst off:\n%s", second, first)
			}
		})
	}
}

func TestLegacyGatewayOffWithoutStateRemovesManagedKeysAndWarns(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	r.writeSettings(t, c.url)
	// A full gateway configuration as written before the switch existed.
	if _, err := New().Update(context.Background(), r.env, r.opts()); err != nil {
		t.Fatal(err)
	}
	if exists(r.statePath()) {
		t.Fatal("update created the switch state")
	}
	gateway := readFile(t, r.settings)
	c.fail = true
	res := r.switchTo(t, false)
	if !reflect.DeepEqual(res.Warnings, []string{msgNoAccountWant, msgTokenKeptWant}) || res.Message != "Claude Code im Terminal neu starten." {
		t.Fatalf("result %+v", res)
	}
	want := map[string]any{"env": map[string]any{"KEEP": "yes"}, "permissions": map[string]any{"deny": []any{"Bash(rm *)"}}}
	if got := parse(t, readFile(t, r.settings)); !reflect.DeepEqual(got, want) {
		t.Fatalf("settings %v", got)
	}
	st := r.state(t)
	if st["account"] != nil {
		t.Fatalf("account %v", st["account"])
	}
	if gw, _ := st["gateway"].(map[string]any); gw["env.ANTHROPIC_AUTH_TOKEN"] != token {
		t.Fatalf("gateway %v", gw)
	}
	r.switchTo(t, true)
	if !sameJSON(t, readFile(t, r.settings), gateway) {
		t.Fatalf("on after legacy off: %s", readFile(t, r.settings))
	}
}

func TestOnWithoutSavedGatewayFails(t *testing.T) {
	for name, state := range map[string]string{
		"no state file":         "",
		"no gateway stored":     `{"schema": 1, "gateway": null, "account": {"model": "opus"}}`,
		"gateway without token": `{"schema": 1, "gateway": {"env.ANTHROPIC_BASE_URL": "https://ai.example.com"}, "account": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			writeFile(t, r.settings, accountSettings)
			if state != "" {
				writeFile(t, r.statePath(), state)
			}
			_, err := New().Switch(context.Background(), r.env, true, r.opts())
			if err == nil || err.Error() != msgNoGatewayWant {
				t.Fatalf("err %v", err)
			}
			if string(readFile(t, r.settings)) != accountSettings || exists(r.backups) {
				t.Fatal("written")
			}
			if state == "" && exists(r.statePath()) || state != "" && string(readFile(t, r.statePath())) != state {
				t.Fatal("state written")
			}
		})
	}
}

func TestSwitchIsIdempotentWithoutBackup(t *testing.T) {
	r := newRig(t)
	writeFile(t, r.settings, accountSettings)
	// Account mode without any state: off changes nothing, creates nothing.
	res := r.switchTo(t, false)
	if len(res.Changed) != 0 || res.BackupDir != "" || exists(r.statePath()) || exists(r.backups) {
		t.Fatalf("off in account mode: %+v", res)
	}
	c := newCatalog(t)
	r.setupWith(t, c)
	c.fail = true
	noop := func(on bool) {
		t.Helper()
		before := tree(t, r.root)
		res := r.switchTo(t, on)
		if len(res.Changed) != 0 || res.BackupDir != "" || res.Message == "" {
			t.Fatalf("no-op %v: %+v", on, res)
		}
		if !reflect.DeepEqual(tree(t, r.root), before) {
			t.Fatalf("no-op %v changed files", on)
		}
	}
	noop(true) // already on after setup
	if res := r.switchTo(t, false); len(res.Changed) == 0 {
		t.Fatal("off did not switch")
	}
	noop(false)
	if n := len(backupDirs(t, r.backups)); n != 2 {
		t.Fatalf("backups %v", backupDirs(t, r.backups))
	}
}

func TestSwitchDryRunWritesNothing(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	r.setupWith(t, c)
	c.fail = true
	before := tree(t, r.root)
	o := r.opts()
	o.DryRun = true
	for _, on := range []bool{false, true} {
		res, err := New().Switch(context.Background(), r.env, on, o)
		if err != nil {
			t.Fatal(err)
		}
		if res.BackupDir != "" || res.Message != "" {
			t.Fatalf("result %+v", res)
		}
		if !on && !reflect.DeepEqual(res.Changed, []string{r.statePath(), r.settings}) {
			t.Fatalf("changed %v", res.Changed)
		}
		if !reflect.DeepEqual(tree(t, r.root), before) {
			t.Fatal("dry run wrote")
		}
	}
}

func TestSwitchConcurrentEditAborts(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	r.setupWith(t, c)
	state := readFile(t, r.statePath())
	backups := backupDirs(t, r.backups)
	edited := `{"edited": "elsewhere"}`
	beforeSwitchApply = func() { writeFile(t, r.settings, edited) }
	t.Cleanup(func() { beforeSwitchApply = nil })
	_, err := New().Switch(context.Background(), r.env, false, r.opts())
	if err == nil || !strings.Contains(err.Error(), "parallel geändert") {
		t.Fatalf("err %v", err)
	}
	if string(readFile(t, r.settings)) != edited || !bytes.Equal(readFile(t, r.statePath()), state) {
		t.Fatal("files overwritten")
	}
	if !reflect.DeepEqual(backupDirs(t, r.backups), backups) {
		t.Fatal("backup written")
	}
}

func TestSwitchStateFileIsPrivateAndHoldsTokenOnlyAfterOff(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	check := func(step string, wantToken bool) {
		t.Helper()
		raw := string(readFile(t, r.statePath()))
		if strings.Contains(raw, token) != wantToken {
			t.Fatalf("%s: token in state file = %v", step, !wantToken)
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(r.statePath()); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("%s: mode %v %v", step, fi.Mode(), err)
			}
		}
	}
	r.setupWith(t, c)
	check("setup", false)
	c.fail = true
	r.switchTo(t, false)
	check("off", true)
	if strings.Contains(string(readFile(t, r.settings)), token) {
		t.Fatal("token left in settings after off")
	}
	r.switchTo(t, true)
	check("on", false)
	if !strings.Contains(string(readFile(t, r.settings)), token) {
		t.Fatal("token not restored")
	}
}

func TestUpdateWhileOffRefreshesStoredGatewayValuesOnly(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	r.setupWith(t, c)
	r.switchTo(t, false)
	account := readFile(t, r.settings)
	c.clear()
	c.primary = append(rows(),
		gatewayapi.Row{"id": aliasC, "original_model_id": "qwen-extra", "display_name": "Qwen Extra"},
		gatewayapi.Row{"id": "qwen-extra"})
	res, err := New().Update(context.Background(), r.env, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogRequests(t, c)
	if !reflect.DeepEqual(res.Changed, []string{r.statePath()}) ||
		!strings.HasPrefix(filepath.Base(res.BackupDir), "cli-gateway-sync-") || res.Message == "" {
		t.Fatalf("result %+v", res)
	}
	if !bytes.Equal(readFile(t, r.settings), account) {
		t.Fatal("settings.json changed")
	}
	st := r.state(t)
	gw, _ := st["gateway"].(map[string]any)
	if byModel(t, gw)[aliasC] == nil {
		t.Fatalf("stored gateway lacks new model: %v", gw["modelPicker"])
	}
	if gw["env.ANTHROPIC_AUTH_TOKEN"] != token {
		t.Fatal("stored token lost")
	}
	// Unchanged catalog: nothing written.
	before := tree(t, r.root)
	if res, err := New().Update(context.Background(), r.env, r.opts()); err != nil || len(res.Changed) != 0 {
		t.Fatalf("second update %+v %v", res, err)
	}
	if !reflect.DeepEqual(tree(t, r.root), before) {
		t.Fatal("second update wrote")
	}
	c.fail = true
	r.switchTo(t, true)
	if byModel(t, parse(t, readFile(t, r.settings)))[aliasC] == nil {
		t.Fatal("on does not use refreshed gateway values")
	}
}

func TestSetupWhileOffActivatesGatewayAndKeepsAccountSnapshot(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, accountSettings)
	r.setupWith(t, c)
	r.switchTo(t, false)
	// Hand edits of managed keys while off: one value changed, one removed.
	edited, err := jsonobj.DecodeObject(readFile(t, r.settings))
	if err != nil {
		t.Fatal(err)
	}
	edited.Set("model", "haiku")
	editedEnv, _ := edited.Get("env")
	editedEnv.(*jsonobj.Object).Delete("ANTHROPIC_MODEL")
	raw, err := jsonobj.Encode(edited)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.settings, string(raw))
	r.setupWith(t, c)
	if envOf(parse(t, readFile(t, r.settings)))["ANTHROPIC_BASE_URL"] != c.url {
		t.Fatal("setup did not activate the gateway")
	}
	if strings.Contains(string(readFile(t, r.statePath())), token) {
		t.Fatal("token stored while the gateway is active")
	}
	wantAccount := map[string]any{"env": true, "env.ANTHROPIC_SMALL_FAST_MODEL": "", "model": "haiku"}
	if got := r.state(t)["account"]; !reflect.DeepEqual(got, wantAccount) {
		t.Fatalf("account %v want %v", got, wantAccount)
	}
	c.fail = true
	r.switchTo(t, false)
	if !bytes.Equal(readFile(t, r.settings), raw) {
		t.Fatalf("off after second setup:\n%s\nwant the hand-edited account values\n%s", readFile(t, r.settings), raw)
	}
}

func TestBrokenStateFileFailsWithoutChangingSettings(t *testing.T) {
	gateway := `{"env.ANTHROPIC_BASE_URL": "https://ai.example.com", "env.ANTHROPIC_AUTH_TOKEN": "x"}`
	for name, state := range map[string]string{
		"not json":             "{",
		"bom":                  "\xef\xbb\xbf{}",
		"not an object":        "[]",
		"wrong schema":         `{"schema": 2, "gateway": null, "account": null}`,
		"missing schema":       `{"gateway": null, "account": null}`,
		"unknown top key":      `{"schema": 1, "gateway": null, "account": null, "x": 1}`,
		"unknown mode key":     `{"schema": 1, "gateway": null, "account": {"theme": "dark"}}`,
		"mode not object":      `{"schema": 1, "gateway": [], "account": null}`,
		"env marker not true":  `{"schema": 1, "gateway": null, "account": {"env": false}}`,
		"env value not string": `{"schema": 1, "gateway": null, "account": {"env.ANTHROPIC_MODEL": 1}}`,
		"account with base":    `{"schema": 1, "gateway": null, "account": {"env.ANTHROPIC_BASE_URL": "https://ai.example.com"}}`,
		"gateway without base": `{"schema": 1, "gateway": {"model": "x"}, "account": null}`,
		"gateway empty base":   `{"schema": 1, "gateway": {"env.ANTHROPIC_BASE_URL": "", "env.ANTHROPIC_AUTH_TOKEN": "x"}, "account": null}`,
		"gateway ok, bad acct": `{"schema": 1, "gateway": ` + gateway + `, "account": {"model": "opus", "x": 1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			c := newCatalog(t)
			writeFile(t, r.settings, accountSettings)
			r.setupWith(t, c)
			writeFile(t, r.statePath(), state)
			c.clear()
			settings := readFile(t, r.settings)
			backups := backupDirs(t, r.backups)
			runs := map[string]func() error{
				"off": func() error { _, err := New().Switch(context.Background(), r.env, false, r.opts()); return err },
				"on":  func() error { _, err := New().Switch(context.Background(), r.env, true, r.opts()); return err },
				"setup": func() error {
					_, err := New().Setup(context.Background(), r.env, target.Connection{Root: c.url, Token: token}, r.opts())
					return err
				},
			}
			for action, run := range runs {
				if err := run(); err == nil || err.Error() != msgBrokenWant {
					t.Fatalf("%s: err %v", action, err)
				}
			}
			if !bytes.Equal(readFile(t, r.settings), settings) || string(readFile(t, r.statePath())) != state ||
				!reflect.DeepEqual(backupDirs(t, r.backups), backups) {
				t.Fatal("files changed")
			}
			if len(c.reqs()) != 0 {
				t.Fatalf("requests before failing: %v", c.reqs())
			}
		})
	}
}

func TestSwitchRejectsSetupOnlyOptions(t *testing.T) {
	for _, kv := range [][]string{{"auth-scheme", "bearer"}, {"from-desktop", "true"}, {"desktop-config", "x"}, {"config-library", "y"}} {
		r := newRig(t)
		writeFile(t, r.settings, accountSettings)
		_, err := New().Switch(context.Background(), r.env, false, r.opts(kv...))
		if err == nil || !strings.Contains(err.Error(), "nur bei der Einrichtung möglich") {
			t.Fatalf("%v: err %v", kv, err)
		}
	}
}

func TestCaptureAndRestoreKeepAbsentAndEmptyApart(t *testing.T) {
	settings := obj(t, `{"a": 1, "env": {"X": "1", "ANTHROPIC_MODEL": "", "ANTHROPIC_BASE_URL": "https://g.example"}, "model": "m"}`)
	v := Capture(settings)
	if _, ok := v["env.ANTHROPIC_MODEL"]; !ok {
		t.Fatal("empty value not captured")
	}
	if _, ok := v["env.ANTHROPIC_API_KEY"]; ok {
		t.Fatal("absent value captured")
	}
	if CurrentMode(settings) != "gateway" {
		t.Fatal("mode")
	}
	cleared := Restore(settings, ModeValues{})
	if got := plain(t, cleared); !reflect.DeepEqual(got, map[string]any{"a": float64(1), "env": map[string]any{"X": "1"}}) {
		t.Fatalf("cleared %v", got)
	}
	if CurrentMode(cleared) != "account" {
		t.Fatal("mode after clear")
	}
	back := Restore(cleared, v)
	if !jsonobj.Equal(back, settings) {
		t.Fatalf("restored %v", plain(t, back))
	}
	if !jsonobj.Equal(settings, obj(t, `{"a": 1, "env": {"X": "1", "ANTHROPIC_MODEL": "", "ANTHROPIC_BASE_URL": "https://g.example"}, "model": "m"}`)) {
		t.Fatal("Restore modified its input")
	}
}

// foreignBases are gateway base URLs setup would refuse but a user may have
// configured by hand: the switch stores and restores them as they are.
func foreignBases(c *catalog) map[string]string {
	return map[string]string{
		"http non-loopback":     "http://proxy.example:8080",
		"loopback with a query": c.url + "/anthropic/v1?via=proxy",
	}
}

func foreignSettings(base string) string {
	return `{
  "env": {
    "ANTHROPIC_BASE_URL": "` + base + `",
    "ANTHROPIC_AUTH_TOKEN": "` + token + `",
    "KEEP": "yes"
  },
  "model": "custom-model",
  "theme": "dark"
}
`
}

func TestOffAndOnWithForeignBaseURLRoundTrip(t *testing.T) {
	c := newCatalog(t)
	c.fail = true
	for name, base := range foreignBases(c) {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			original := foreignSettings(base)
			writeFile(t, r.settings, original)
			res := r.switchTo(t, false)
			if !reflect.DeepEqual(res.Warnings, []string{msgNoAccountWant, msgTokenKeptWant}) {
				t.Fatalf("off: %+v", res)
			}
			firstOff := readFile(t, r.settings)
			if want := map[string]any{"env": map[string]any{"KEEP": "yes"}, "theme": "dark"}; !reflect.DeepEqual(parse(t, firstOff), want) {
				t.Fatalf("off: %s", firstOff)
			}
			if gw, _ := r.state(t)["gateway"].(map[string]any); gw["env.ANTHROPIC_BASE_URL"] != base {
				t.Fatalf("stored gateway %v", gw)
			}
			r.switchTo(t, true)
			if !sameJSON(t, readFile(t, r.settings), []byte(original)) {
				t.Fatalf("on: %s", readFile(t, r.settings))
			}
			if st := New().Status(context.Background(), r.env, r.opts()); !st.Configured || !st.Active {
				t.Fatalf("status %+v", st)
			}
			res = r.switchTo(t, false)
			if !reflect.DeepEqual(res.Warnings, []string{msgTokenKeptWant}) {
				t.Fatalf("second off: %+v", res)
			}
			if !bytes.Equal(readFile(t, r.settings), firstOff) {
				t.Fatalf("second off:\n%s\nwant\n%s", readFile(t, r.settings), firstOff)
			}
		})
	}
	if len(c.reqs()) != 0 {
		t.Fatalf("requests %v", c.reqs())
	}
}

func TestUpdateWhileOffWithForeignBaseURLFailsWithURLError(t *testing.T) {
	c := newCatalog(t)
	c.fail = true
	for name, base := range foreignBases(c) {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			writeFile(t, r.settings, foreignSettings(base))
			r.switchTo(t, false)
			before := tree(t, r.root)
			_, err := New().Update(context.Background(), r.env, r.opts())
			if err == nil || err.Error() == msgBrokenWant || !strings.Contains(err.Error(), "Gateway-URL") &&
				!strings.Contains(err.Error(), "HTTPS erforderlich") {
				t.Fatalf("err %v", err)
			}
			if !reflect.DeepEqual(tree(t, r.root), before) {
				t.Fatal("update wrote files")
			}
		})
	}
	if len(c.reqs()) != 0 {
		t.Fatalf("requests %v", c.reqs())
	}
}

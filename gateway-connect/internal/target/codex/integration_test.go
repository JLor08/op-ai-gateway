// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"bytes"
	"context"
	"errors"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// requireCodex returns the native Codex CLI or skips the test, like the
// reference's native tests. CODEX_CLI_PATH selects a specific CLI.
func requireCodex(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	bin, err := Locator{Env: target.Env{Home: home, Getenv: os.Getenv, GOOS: runtime.GOOS}}.Find(context.Background(), "")
	if err != nil {
		t.Skip("Codex CLI not found: " + err.Error())
	}
	return bin
}

// newCodexRig is a rig on the real Codex with a temporary CODEX_HOME; the
// tests never touch the user's own Codex configuration.
func newCodexRig(t *testing.T) *rig {
	t.Helper()
	return newRig(t, requireCodex(t))
}

func (r *rig) text(name string) string { return string(r.read(name)) }

func (r *rig) mustContain(name string, parts ...string) {
	r.t.Helper()
	content := r.text(name)
	for _, p := range parts {
		if !strings.Contains(content, p) {
			r.t.Errorf("%s lacks %q:\n%s", name, p, content)
		}
	}
}

func (r *rig) mustNotContain(name string, parts ...string) {
	r.t.Helper()
	content := r.text(name)
	for _, p := range parts {
		if strings.Contains(content, p) {
			r.t.Errorf("%s contains %q:\n%s", name, p, content)
		}
	}
}

func (r *rig) model(res target.Result) string {
	r.t.Helper()
	_, model := summary(r.t, res)
	return model
}

func (r *rig) requestsAre(want [][2]string) {
	r.t.Helper()
	if got := r.gw.requests(); !reflect.DeepEqual(got, want) {
		r.t.Errorf("requests %v want %v", got, want)
	}
}

// wrapAppServer lets a test change Codex's config/read answers.
func wrapAppServer(t *testing.T, change func(result *jsonobj.Object)) {
	t.Helper()
	original := appServer
	appServer = func(ctx context.Context, binary, bootstrap, method string, params any,
		timeout time.Duration, env []string,
	) (*jsonobj.Object, error) {
		result, err := original(ctx, binary, bootstrap, method, params, timeout, env)
		if err == nil && method == "config/read" {
			change(result)
		}
		return result, err
	}
	t.Cleanup(func() { appServer = original })
}

func TestIntegrationDryRunValidatesWithoutCreatingTargetHome(t *testing.T) {
	r := newCodexRig(t)
	res, err := r.setup(true)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.model(res); got != "qwen3.8-27b-loaded" {
		t.Fatalf("model %s", got)
	}
	if r.exists("") {
		t.Fatal("CODEX_HOME created")
	}
	r.requestsAre(modelsRequest())
}

func TestIntegrationFreshSetupPrefersQwen38BestLoadedOverQwen36(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "qwen3.6-best-loaded", "context_length": 64000},
		map[string]any{"id": "qwen3.8-best-loaded", "context_length": 64000})
	res, err := r.setup(true)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.model(res); got != "qwen3.8-best-loaded" {
		t.Fatalf("model %s", got)
	}
}

func TestIntegrationFirstGatewaySetupDoesNotReuseOpenAIAccountModel(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "gpt-current", "context_length": 64000},
		map[string]any{"id": "qwen3.8-best-loaded", "context_length": 64000})
	r.write("config.toml", []byte("model = \"gpt-current\"\n"))
	res, err := r.setup(true)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.model(res); got != "qwen3.8-best-loaded" {
		t.Fatalf("model %s", got)
	}
}

func TestIntegrationConfiguresCatalogPreservesTOMLAndCreatesPrivateBackup(t *testing.T) {
	r := newCodexRig(t)
	original := []byte("# Keep this comment\napproval_policy = \"on-request\"\n[features]\nmulti_agent = true\n")
	r.write("config.toml", original)
	res := r.mustSetup()
	r.mustContain("config.toml", "# Keep this comment", `approval_policy = "on-request"`, "multi_agent = true",
		`experimental_bearer_token = "fake-test-token"`, `model_provider = "gateway_127_0_0_1"`,
		`name = "gateway_127_0_0_1"`, `model = "qwen3.8-27b-loaded"`)
	catalog := mustObj(t, r.text("model_catalog-local.json"))
	var local *jsonobj.Object
	for _, m := range targetutilList(catalog) {
		if slug, _ := m.Get("slug"); slug == "qwen3.8-27b-loaded" {
			local = m
		}
	}
	if local == nil {
		t.Fatal("model missing in catalog")
	}
	if name, _ := local.Get("display_name"); !strings.Contains(name.(string), "Loaded") {
		t.Errorf("display_name %v", name)
	}
	if v, _ := local.Get("context_window"); !jsonobj.Equal(v, 64000) {
		t.Errorf("context_window %v", v)
	}
	if v, _ := local.Get("default_reasoning_level"); v != "xhigh" {
		t.Errorf("default_reasoning_level %v", v)
	}
	if v, _ := local.Get("input_modalities"); !slices.Contains(v.([]any), any("image")) {
		t.Errorf("input_modalities %v", v)
	}
	if got, _ := os.ReadFile(filepath.Join(res.BackupDir, "config.toml")); !bytes.Equal(got, original) {
		t.Errorf("backup %q", got)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(r.path("config.toml")); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("config mode %v %v", fi.Mode(), err)
		}
	}
	effective, err := AppServerRequest(context.Background(), r.bin, r.path("model_catalog-local.json"),
		"config/read", map[string]any{"includeLayers": false}, 30*time.Second, codexEnv(r.home))
	if err != nil {
		t.Fatal(err)
	}
	cfg := effective["config"].(map[string]any)
	if cfg["model_provider"] != "gateway_127_0_0_1" || cfg["model_reasoning_effort"] != "xhigh" {
		t.Fatalf("effective %v %v", cfg["model_provider"], cfg["model_reasoning_effort"])
	}
}

func TestIntegrationReusesExistingGatewayClearsOldAuthAndPreservesOptions(t *testing.T) {
	r := newCodexRig(t)
	r.write("config.toml", []byte("model_provider = \"my_gateway\"\nmodel = \"qwen3.8-27b-loaded\"\n"+
		"[model_providers.my_gateway]\nname = \"Existing\"\n"+
		"base_url = \""+r.gw.url()+"\"\nenv_key = \"UNSET_OLD_KEY\"\n"+
		"wire_api = \"responses\"\nrequest_max_retries = 9\n"+
		"[model_providers.my_gateway.http_headers]\n"+
		"Authorization = \"old-fake-token\"\nX-Trace = \"test\"\n"))
	res := r.mustSetup()
	if provider, _ := summary(t, res); provider != "my_gateway" {
		t.Fatalf("provider %s", provider)
	}
	r.mustContain("config.toml", `name = "gateway_127_0_0_1"`, "request_max_retries = 9", `X-Trace = "test"`)
	r.mustNotContain("config.toml", "UNSET_OLD_KEY", "old-fake-token")
	r.requestsAre(modelsRequest())
}

// TestIntegrationCodexAcceptsEveryGatewayReasoningLevel installs a catalog
// with all canonical levels ("off" as "none") and checks that Codex loads it
// and applies the gateway's default as the effective effort.
func TestIntegrationCodexAcceptsEveryGatewayReasoningLevel(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "local-reasoning", "context_length": 8192, "reasoning": map[string]any{
		"levels":  []any{"off", "minimal", "low", "medium", "high", "xhigh", "max"},
		"default": "max",
	}})
	r.mustSetup()
	r.mustContain("config.toml", `model = "local-reasoning"`, `model_reasoning_effort = "max"`)
	effective, err := AppServerRequest(context.Background(), r.bin, r.path("model_catalog-local.json"),
		"config/read", map[string]any{"includeLayers": false}, 30*time.Second, codexEnv(r.home))
	if err != nil {
		t.Fatal(err)
	}
	if cfg := effective["config"].(map[string]any); cfg["model_reasoning_effort"] != "max" {
		t.Fatalf("effective effort %v", cfg["model_reasoning_effort"])
	}
}

// TestIntegrationCodexAcceptsLevelsWithoutDefault installs a catalog entry
// with reasoning levels and default_reasoning_level null (the gateway
// publishes no default) and checks that Codex loads it, and that setup
// leaves no effort configured, so Codex sends none and the backend's own
// default applies.
func TestIntegrationCodexAcceptsLevelsWithoutDefault(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "local-nodefault", "context_length": 8192, "reasoning": map[string]any{
		"levels": []any{"off", "low", "high", "xhigh"},
	}})
	r.mustSetup()
	r.mustContain("config.toml", `model = "local-nodefault"`)
	r.mustNotContain("config.toml", "model_reasoning_effort")
	r.mustContain("model_catalog-local.json", `"default_reasoning_level": null`)
	effective, err := AppServerRequest(context.Background(), r.bin, r.path("model_catalog-local.json"),
		"config/read", map[string]any{"includeLayers": false}, 30*time.Second, codexEnv(r.home))
	if err != nil {
		t.Fatal(err)
	}
	if cfg := effective["config"].(map[string]any); cfg["model"] != "local-nodefault" || cfg["model_reasoning_effort"] != nil {
		t.Fatalf("effective model %v effort %v, want local-nodefault and no effort", cfg["model"], cfg["model_reasoning_effort"])
	}
}

func TestIntegrationNonreasoningModelRemovesIncompatibleOldEffort(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "local-direct", "context_length": 8192})
	r.write("config.toml", []byte("model_reasoning_effort = \"high\"\n"))
	r.mustSetup()
	r.mustNotContain("config.toml", "model_reasoning_effort")
}

func TestIntegrationEmptyGatewayDoesNotChangeExistingFiles(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows()
	original := []byte("# stays as-is\napproval_policy = \"on-request\"\n")
	r.write("config.toml", original)
	if _, err := r.setup(false); err == nil || !strings.Contains(err.Error(), "leer") {
		t.Fatalf("err %v", err)
	}
	if !bytes.Equal(r.read("config.toml"), original) || r.exists("model_catalog-local.json") || r.exists("backups") {
		t.Fatal("files changed")
	}
}

func TestIntegrationInvalidModelSelectionDoesNotInstall(t *testing.T) {
	r := newCodexRig(t)
	if _, err := r.setup(false, "model", "absent"); err == nil || !strings.Contains(err.Error(), "Standardmodell") {
		t.Fatalf("err %v", err)
	}
	if r.exists("") {
		t.Fatal("CODEX_HOME created")
	}
}

func TestIntegrationActiveProfileCannotSilentlyOverrideCatalog(t *testing.T) {
	r := newCodexRig(t)
	original := []byte("profile = \"custom\"\n[profiles.custom]\nmodel_catalog_json = \"" +
		filepath.ToSlash(r.path("profile-models.json")) + "\"\n")
	r.write("config.toml", original)
	if _, err := r.setup(false); err == nil {
		t.Fatal("want error")
	}
	if !bytes.Equal(r.read("config.toml"), original) || r.exists("model_catalog-local.json") {
		t.Fatal("files changed")
	}
}

func TestIntegrationActiveProfileCannotSilentlyOverrideReasoning(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "local-direct", "context_length": 8192})
	original := []byte("profile = \"custom\"\n[profiles.custom]\nmodel_reasoning_effort = \"high\"\n")
	r.write("config.toml", original)
	if _, err := r.setup(false); err == nil {
		t.Fatal("want error")
	}
	if !bytes.Equal(r.read("config.toml"), original) {
		t.Fatal("config changed")
	}
}

func TestIntegrationHiddenHigherPriorityCatalogOverridePreventsInstall(t *testing.T) {
	r := newCodexRig(t)
	wrapAppServer(t, func(result *jsonobj.Object) {
		layers, _ := result.Get("layers")
		list := layers.([]any)
		layer := mustObj(t, `{"name": {"type": "user", "profile": "selected"}, "version": "test",
			"config": {"model_catalog_json": "/other/catalog.json"}}`)
		list = slices.Insert(list, max(len(list)-1, 0), any(layer))
		result.Set("layers", list)
	})
	if _, err := r.setup(false); err == nil || !strings.Contains(err.Error(), "Profil") {
		t.Fatalf("err %v", err)
	}
	if r.exists("") {
		t.Fatal("CODEX_HOME created")
	}
}

func TestIntegrationEffectiveReasoningOverridePreventsInstall(t *testing.T) {
	r := newCodexRig(t)
	r.gw.setRows(map[string]any{"id": "local-direct", "context_length": 8192})
	wrapAppServer(t, func(result *jsonobj.Object) {
		cfg, _ := result.Get("config")
		cfg.(*jsonobj.Object).Set("model_reasoning_effort", "high")
	})
	if _, err := r.setup(false); err == nil || !strings.Contains(err.Error(), "Profil") {
		t.Fatalf("err %v", err)
	}
	if r.exists("") {
		t.Fatal("CODEX_HOME created")
	}
}

func TestIntegrationGatewaySwitchRestoresAccountChoicesAndKeepsLoginAndToken(t *testing.T) {
	r := newCodexRig(t)
	r.write("config.toml", []byte("# Keep me\nmodel = \"gpt-account-original\"\n"+
		"model_reasoning_effort = \"high\"\nmodel_context_window = 200000\n"+
		"model_auto_compact_token_limit = 180000\nreview_model = \"gpt-review\"\n"+
		"approval_policy = \"on-request\"\n"))
	auth := []byte(`{"synthetic_login":"never change me"}`)
	r.write("auth.json", auth)
	r.mustSetup()
	gatewayCatalog := r.read("model_catalog-local.json")
	r.gw.clear()
	r.mustSwitch(false)
	r.mustContain("config.toml", `model = "gpt-account-original"`, `model_reasoning_effort = "high"`,
		"model_context_window = 200000", `review_model = "gpt-review"`, "fake-test-token")
	r.mustNotContain("config.toml", "model_catalog_json", "model_provider =")
	if res := r.mustSwitch(false); res.BackupDir != "" {
		t.Errorf("repeated off took a backup: %s", res.BackupDir)
	}
	// Choices made in account mode survive the next round trip too.
	r.write("config.toml", []byte(strings.ReplaceAll(r.text("config.toml"), "gpt-account-original", "gpt-account-new")))
	r.mustSwitch(true)
	r.mustContain("config.toml", `model_provider = "gateway_127_0_0_1"`, `model = "qwen3.8-27b-loaded"`)
	r.mustNotContain("config.toml", "model_context_window", "review_model")
	if res := r.mustSwitch(true); res.BackupDir != "" {
		t.Errorf("repeated on took a backup: %s", res.BackupDir)
	}
	r.mustSwitch(false)
	r.mustContain("config.toml", "gpt-account-new", "# Keep me", `approval_policy = "on-request"`)
	if !bytes.Equal(r.read("auth.json"), auth) {
		t.Error("auth.json changed")
	}
	if !bytes.Equal(r.read("model_catalog-local.json"), gatewayCatalog) {
		t.Error("catalog changed by switching")
	}
	r.mustNotContain("gateway-switch-state.json", testToken)
	r.requestsAre(nil)
}

func TestIntegrationSwitchDryRunPreservesAllFiles(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	before, backups := r.files(), r.backups()
	r.gw.clear()
	if _, err := r.switchTo(false, true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.files(), before) || !reflect.DeepEqual(r.backups(), backups) {
		t.Fatal("dry run changed files")
	}
	r.requestsAre(nil)
}

func TestIntegrationLegacyGatewayCanBeDisabledAndEnabledWithoutOldAccountSnapshot(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	if err := os.Remove(r.path("gateway-switch-state.json")); err != nil {
		t.Fatal(err)
	}
	res := r.mustSwitch(false)
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "OpenAI-Standardeinstellungen") {
		t.Errorf("warnings %q", res.Warnings)
	}
	r.mustNotContain("config.toml", "model_catalog_json", `model = "qwen`)
	r.mustContain("config.toml", "fake-test-token")
	r.mustSwitch(true)
	r.mustContain("config.toml", `model = "qwen3.8-27b-loaded"`)
}

func TestIntegrationMissingGatewayCatalogDoesNotBlockDisableButBlocksEnable(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	if err := os.Remove(r.path("model_catalog-local.json")); err != nil {
		t.Fatal(err)
	}
	r.mustSwitch(false)
	before := r.read("config.toml")
	if _, err := r.switchTo(true, false); err == nil {
		t.Fatal("enabled without catalog")
	}
	if !bytes.Equal(r.read("config.toml"), before) {
		t.Fatal("config changed")
	}
}

func TestIntegrationSwitchRollsBackSavedStateWhenConfigWriteFails(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	before := strings.ReplaceAll(r.text("config.toml"), `model_reasoning_effort = "xhigh"`, `model_reasoning_effort = "low"`)
	// Force the outgoing gateway snapshot to differ from the stored one.
	r.write("config.toml", []byte(before))
	beforeState := r.read("gateway-switch-state.json")
	config := r.path("config.toml")
	setInstallHook(t, func(path string) error {
		if filepath.Base(path) == filepath.Base(config) {
			return errors.New("simulated config replacement failure")
		}
		return nil
	})
	if _, err := r.switchTo(false, false); err == nil {
		t.Fatal("want error")
	}
	if r.text("config.toml") != before || !bytes.Equal(r.read("gateway-switch-state.json"), beforeState) {
		t.Fatal("not rolled back")
	}
}

func TestIntegrationActiveProfileCannotSilentlyKeepGatewayEnabled(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	r.write("config.toml", []byte("profile = \"pinned\"\n"+r.text("config.toml")+
		"\n[profiles.pinned]\nmodel_provider = \"gateway_127_0_0_1\"\n"))
	beforeConfig, beforeState := r.read("config.toml"), r.read("gateway-switch-state.json")
	if _, err := r.switchTo(false, false); err == nil {
		t.Fatal("want error")
	}
	if !bytes.Equal(r.read("config.toml"), beforeConfig) || !bytes.Equal(r.read("gateway-switch-state.json"), beforeState) {
		t.Fatal("files changed")
	}
}

func TestIntegrationBrokenSavedStateFailsWithoutChangingConfigOrSendingRequests(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	r.write("gateway-switch-state.json", []byte(`{"version":1,"openai":{"model_provider":"other"},"gateway":null}`))
	before := r.read("config.toml")
	r.gw.clear()
	if _, err := r.switchTo(false, false); err == nil || !strings.Contains(err.Error(), "switch-state") {
		t.Fatalf("err %v", err)
	}
	if !bytes.Equal(r.read("config.toml"), before) {
		t.Fatal("config changed")
	}
	r.requestsAre(nil)
}

func TestIntegrationReconfiguringWhileDisabledPreservesTheAccountSnapshot(t *testing.T) {
	r := newCodexRig(t)
	r.write("config.toml", []byte("model = \"account-model\"\n"))
	first := r.mustSetup()
	r.mustSwitch(false)
	second := r.mustSetup()
	p1, _ := summary(t, first)
	p2, _ := summary(t, second)
	if p1 != p2 {
		t.Fatalf("provider %s then %s", p1, p2)
	}
	r.mustSwitch(false)
	r.mustContain("config.toml", `model = "account-model"`)
}

func TestIntegrationGatewayOnOffNeedNoCredentials(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	for _, a := range []target.Action{target.ActionOn, target.ActionOff, target.ActionUpdate} {
		if New().NeedsCredentials(a, r.opts(false)) {
			t.Fatalf("%s asks for credentials", a)
		}
	}
	r.mustSwitch(false)
	r.mustSwitch(true)
	r.mustContain("config.toml", `model_provider = "gateway_127_0_0_1"`)
}

func TestIntegrationMenuUpdatesSavedGatewayCatalogWithoutLeavingAccountMode(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	r.mustSwitch(false)
	beforeConfig, beforeState := r.read("config.toml"), r.read("gateway-switch-state.json")
	r.gw.addRow(map[string]any{"id": "new-local-model", "context_length": 131072})
	r.gw.clear()
	if _, err := r.update(false); err != nil {
		t.Fatal(err)
	}
	var visible []string
	for _, m := range targetutilList(mustObj(t, r.text("model_catalog-local.json"))) {
		if v, _ := m.Get("visibility"); v == "list" {
			slug, _ := m.Get("slug")
			visible = append(visible, slug.(string))
		}
	}
	if !slices.Contains(visible, "new-local-model") {
		t.Fatalf("visible %v", visible)
	}
	if !bytes.Equal(r.read("config.toml"), beforeConfig) || !bytes.Equal(r.read("gateway-switch-state.json"), beforeState) {
		t.Fatal("config or switch state changed")
	}
	r.requestsAre(modelsRequest())
}

func TestIntegrationUpdateActionDryRunPreservesCatalogAndConfiguration(t *testing.T) {
	r := newCodexRig(t)
	r.mustSetup()
	before := r.files()
	r.gw.addRow(map[string]any{"id": "new-local-model", "context_length": 131072})
	if _, err := r.update(true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.files(), before) {
		t.Fatal("dry run changed files")
	}
}

func TestIntegrationStatusReflectsSetupAndSwitch(t *testing.T) {
	r := newCodexRig(t)
	cx := New()
	version := versionDetail(context.Background(), r.bin)
	if !strings.HasPrefix(version, "Codex-CLI ") {
		t.Fatalf("real Codex CLI reports no version: %q", version)
	}
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != (target.Status{Installed: true, Detail: version}) {
		t.Fatalf("fresh %+v", st)
	}
	r.mustSetup()
	want := target.Status{Installed: true, Configured: true, Active: true, Detail: "gateway_127_0_0_1, " + version}
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != want {
		t.Fatalf("after setup %+v", st)
	}
	r.mustSwitch(false)
	want.Active = false
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != want {
		t.Fatalf("after off %+v", st)
	}
}

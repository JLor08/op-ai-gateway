// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "fake-test-token"

// testGateway serves /v1/models and records (path, Authorization).
type testGateway struct {
	srv    *httptest.Server
	mu     sync.Mutex
	rows   []map[string]any
	reqs   [][2]string
	status int
}

func newTestGateway(t *testing.T) *testGateway {
	t.Helper()
	g := &testGateway{rows: []map[string]any{
		{
			"id": "qwen3.8-27b-loaded", "context_length": 64000, "capabilities": map[string]any{"vision": true},
			"reasoning": map[string]any{"levels": []any{"off", "low", "high", "xhigh"}, "default": "xhigh"},
		},
	}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.reqs = append(g.reqs, [2]string{r.URL.Path, r.Header.Get("Authorization")})
		if g.status != 0 {
			w.WriteHeader(g.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": g.rows})
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *testGateway) url() string { return g.srv.URL + "/v1" }

func (g *testGateway) setRows(rows ...map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rows = append([]map[string]any{}, rows...)
}

func (g *testGateway) addRow(row map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rows = append(g.rows, row)
}

func (g *testGateway) setStatus(code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status = code
}

func (g *testGateway) requests() [][2]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.reqs)
}

func (g *testGateway) clear() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reqs = nil
}

func modelsRequest() [][2]string { return [][2]string{{"/v1/models", "Bearer " + testToken}} }

// rig runs the Codex target against a temporary CODEX_HOME.
type rig struct {
	t    *testing.T
	home string
	bin  string
	env  target.Env
	gw   *testGateway
}

func newRig(t *testing.T, bin string) *rig {
	t.Helper()
	return &rig{
		t:    t,
		home: filepath.Join(t.TempDir(), "home with ünicode"),
		bin:  bin,
		env: target.Env{
			Home: t.TempDir(), Getenv: func(string) string { return "" },
			GOOS: runtime.GOOS, Out: io.Discard, Now: time.Now,
		},
		gw: newTestGateway(t),
	}
}

// newFakeRig uses the fake Codex with its JSON configuration simulation.
func newFakeRig(t *testing.T) *rig {
	t.Helper()
	t.Setenv("FAKECODEX_MODE", "config")
	return newRig(t, fakeBinary)
}

func (r *rig) opts(dryRun bool, extra ...string) target.Options {
	o := target.Options{
		DryRun: dryRun, Timeout: 5 * time.Second,
		Extra: map[string]string{"codex": r.bin, "codex-home": r.home},
	}
	for i := 0; i+1 < len(extra); i += 2 {
		o.Extra[extra[i]] = extra[i+1]
	}
	return o
}

func (r *rig) setup(dryRun bool, extra ...string) (target.Result, error) {
	r.t.Helper()
	return New().Setup(context.Background(), r.env,
		target.Connection{Root: r.gw.url(), Token: testToken, Scheme: gatewayapi.Bearer}, r.opts(dryRun, extra...))
}

func (r *rig) mustSetup(extra ...string) target.Result {
	r.t.Helper()
	res, err := r.setup(false, extra...)
	if err != nil {
		r.t.Fatalf("setup: %v", err)
	}
	return res
}

func (r *rig) switchTo(on, dryRun bool) (target.Result, error) {
	r.t.Helper()
	return New().Switch(context.Background(), r.env, on, r.opts(dryRun))
}

func (r *rig) mustSwitch(on bool) target.Result {
	r.t.Helper()
	res, err := r.switchTo(on, false)
	if err != nil {
		r.t.Fatalf("switch %v: %v", on, err)
	}
	return res
}

func (r *rig) update(dryRun bool, extra ...string) (target.Result, error) {
	r.t.Helper()
	return New().Update(context.Background(), r.env, r.opts(dryRun, extra...))
}

func (r *rig) path(name string) string { return filepath.Join(r.home, name) }

func (r *rig) read(name string) []byte {
	r.t.Helper()
	data, err := os.ReadFile(r.path(name))
	if err != nil {
		r.t.Fatal(err)
	}
	return data
}

func (r *rig) write(name string, data []byte) {
	r.t.Helper()
	if err := os.MkdirAll(r.home, 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(r.path(name), data, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) exists(name string) bool {
	_, err := os.Lstat(r.path(name))
	return err == nil
}

// files returns the regular files directly in CODEX_HOME.
func (r *rig) files() map[string]string {
	r.t.Helper()
	entries, err := os.ReadDir(r.home)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		if e.Type().IsRegular() {
			out[e.Name()] = string(r.read(e.Name()))
		}
	}
	return out
}

func (r *rig) backups() []string {
	r.t.Helper()
	entries, _ := os.ReadDir(r.path("backups"))
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// fakeConfig decodes the fake Codex's JSON config.toml.
func (r *rig) fakeConfig() map[string]any {
	r.t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal(r.read("config.toml"), &cfg); err != nil {
		r.t.Fatal(err)
	}
	return cfg
}

var reSummary = regexp.MustCompile(`Provider (\S+), Standardmodell (\S+)\.`)

// summary returns provider and default model from a setup result.
func summary(t *testing.T, res target.Result) (provider, model string) {
	t.Helper()
	m := reSummary.FindStringSubmatch(res.Message)
	if m == nil {
		t.Fatalf("no setup summary in %q", res.Message)
	}
	return m[1], m[2]
}

func mustObj(t *testing.T, raw string) *jsonobj.Object {
	t.Helper()
	o, err := jsonobj.DecodeObject([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestProviderRemovesCompetingAuthPreservesOtherOptions(t *testing.T) {
	got := gatewayProvider(mustObj(t, `{
		"name": "My Gateway", "env_key": "OLD", "auth": {"command": "helper"},
		"base_url": "https://gateway.example/v1",
		"gateway_oauth": {}, "requires_openai_auth": true,
		"http_headers": {"AUTHORIZATION": "old", "X-API-Key": "old-key", "X-Trace": "yes"},
		"env_http_headers": {"Authorization": "OLD", "API-key": "OLD_KEY", "X-Region": "REGION"},
		"request_max_retries": 7, "stream_max_retries": null}`),
		"https://gateway.example/v1", "fake-new-token")
	want := mustObj(t, `{
		"name": "gateway_example", "base_url": "https://gateway.example/v1",
		"requires_openai_auth": false, "http_headers": {"X-Trace": "yes"},
		"env_http_headers": {"X-Region": "REGION"}, "request_max_retries": 7,
		"experimental_bearer_token": "fake-new-token", "wire_api": "responses"}`)
	if !jsonobj.Equal(got, want) {
		t.Fatalf("got %s", encodeForTest(t, got))
	}
	// Existing options keep their position; new ones follow in the
	// reference's order (TOML is written in this order).
	wantKeys := []string{
		"name", "base_url", "requires_openai_auth", "http_headers", "env_http_headers",
		"request_max_retries", "experimental_bearer_token", "wire_api",
	}
	if !reflect.DeepEqual(got.Keys(), wantKeys) {
		t.Fatalf("keys %v", got.Keys())
	}
}

func encodeForTest(t *testing.T, v any) string {
	t.Helper()
	raw, err := jsonobj.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestProviderNameIsACompatibleDomainInsteadOfAGenericOrStaleLabel(t *testing.T) {
	for url, want := range map[string]string{
		"https://op.ai-gw.net/v1":                "op_ai_gw_net",
		"https://API.Example.COM:8443/proxy/v1":  "api_example_com",
		"https://bücher.example/v1":              "xn_bcher_kva_example",
		"http://127.0.0.1:8080/v1":               "gateway_127_0_0_1",
		"http://[::1]:8080/v1":                   "gateway_1",
		"https://openai/v1":                      "gateway_openai",
		"https://gateway.example/v1":             "gateway_example",
		"https://Gateway.Example./custom/v1/":    "gateway_example",
		"https://xn--bcher-kva.example/proxy/v1": "xn_bcher_kva_example",
	} {
		got := gatewayProvider(mustObj(t, `{"name": "OpenAI-compatible Gateway"}`), url, "fake")
		if name, _ := got.Get("name"); name != want {
			t.Errorf("%s: got %v want %s", url, name, want)
		}
	}
}

func TestDomainProviderDoesNotOverwriteAnUnrelatedExistingProvider(t *testing.T) {
	config := mustObj(t, `{"model_provider": "openai", "model_providers": {
		"op_ai_gw_net": {"base_url": "https://another.example/v1"},
		"op_ai_gw_net_2": {"base_url": "https://third.example/v1"}}}`)
	if got, err := chooseProvider(config, "", "https://op.ai-gw.net/v1"); err != nil || got != "op_ai_gw_net_3" {
		t.Fatalf("got %q %v", got, err)
	}
	config = mustObj(t, `{"model_provider": "openai", "model_providers": {
		"op_ai_gw_net": {"base_url": "https://op.ai-gw.net/v1/"},
		"op_ai_gw_net_2": {"base_url": "https://third.example/v1"}}}`)
	if got, err := chooseProvider(config, "", "https://op.ai-gw.net/v1"); err != nil || got != "op_ai_gw_net" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestExistingAndExplicitProviderIDsSurviveDomainNaming(t *testing.T) {
	config := mustObj(t, `{"model_provider": "legacy_gateway", "model_providers": {
		"legacy_gateway": {"base_url": "https://old.example/v1", "wire_api": "responses"}}}`)
	if got, err := chooseProvider(config, "", "https://new.example/v1"); err != nil || got != "legacy_gateway" {
		t.Fatalf("got %q %v", got, err)
	}
	if got, err := chooseProvider(config, "chosen_id", "https://new.example/v1"); err != nil || got != "chosen_id" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestDomainCollisionWithUnconfiguredProviderGetsANewID(t *testing.T) {
	config := mustObj(t, `{"model_providers": {"gateway_example": {"base_url": null}}}`)
	if got, err := chooseProvider(config, "", "https://gateway.example/v1"); err != nil || got != "gateway_example_2" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestActiveNonGatewayProvidersAreNotReused(t *testing.T) {
	for _, raw := range []string{
		`{"model_provider": "ollama", "model_providers": {"ollama": {"base_url": "http://localhost:11434/v1"}}}`,
		`{"model_provider": "chat", "model_providers": {"chat": {"base_url": "https://x.example/v1", "wire_api": "chat"}}}`,
		`{"model_provider": "nourl", "model_providers": {"nourl": {"base_url": ""}}}`,
		`{"model_provider": "bad.id", "model_providers": {"bad.id": {"base_url": "https://x.example/v1"}}}`,
	} {
		if got, err := chooseProvider(mustObj(t, raw), "", "https://gateway.example/v1"); err != nil || got != "gateway_example" {
			t.Errorf("%s: got %q %v", raw, got, err)
		}
	}
}

func TestInvalidOrReservedExplicitProviderIsRejected(t *testing.T) {
	for _, id := range []string{"openai", "ollama", "lmstudio", "1abc", "bad.id", "with space", "ä"} {
		_, err := chooseProvider(&jsonobj.Object{}, id, "https://gateway.example/v1")
		if err == nil || !strings.Contains(err.Error(), "Eigene Provider-ID") {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestChangedGatewayOriginDoesNotReceiveOldHeaderOrQueryCredentials(t *testing.T) {
	old := `{"base_url": "https://old.example/v1", "query_params": {"api_key": "old-secret"},
		"http_headers": {"X-Gateway-Token": "old-secret"},
		"env_http_headers": {"X-Credential": "OLD_SECRET"}, "request_max_retries": 5}`
	got := gatewayProvider(mustObj(t, old), "https://new.example/v1", "fake-new-token")
	for _, key := range []string{"http_headers", "env_http_headers", "query_params"} {
		if _, present := got.Get(key); present {
			t.Errorf("%s kept", key)
		}
	}
	if v, _ := got.Get("request_max_retries"); !jsonobj.Equal(v, 5) {
		t.Errorf("request_max_retries %v", v)
	}
	// Same origin (default port spelled out, other path): routing data stays.
	got = gatewayProvider(mustObj(t, old), "https://OLD.example:443/proxy/v1", "fake-new-token")
	for _, key := range []string{"http_headers", "env_http_headers", "query_params"} {
		if _, present := got.Get(key); !present {
			t.Errorf("same origin: %s dropped", key)
		}
	}
}

// installRig is a CODEX_HOME with an existing config and catalog.
func installRig(t *testing.T) (home, config, catalog string) {
	t.Helper()
	home = t.TempDir()
	config, catalog = filepath.Join(home, "config.toml"), filepath.Join(home, "model_catalog-local.json")
	writeFile(t, config, "old config")
	writeFile(t, catalog, "old catalog")
	return home, config, catalog
}

func writeFile(t *testing.T, p, data string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readString(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func snap(t *testing.T, p string) fsx.Snapshot {
	t.Helper()
	s, err := fsx.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func setInstallHook(t *testing.T, hook func(path string) error) {
	t.Helper()
	beforeInstallWrite = hook
	t.Cleanup(func() { beforeInstallWrite = nil })
}

func TestInstallAbortsIfEitherFileChanged(t *testing.T) {
	home, config, catalog := installRig(t)
	expectedConfig, expectedCatalog := snap(t, config), snap(t, catalog)
	expectedConfig.Data = []byte("old")
	writeFile(t, config, "edited elsewhere")
	_, err := install(home, []fsx.Change{
		{Expected: expectedConfig, Data: []byte("new")}, {Expected: expectedCatalog, Data: []byte("new catalog")},
	}, false, time.Now)
	if err == nil || !strings.Contains(err.Error(), "geändert") {
		t.Fatalf("err %v", err)
	}
	if readString(t, catalog) != "old catalog" || readString(t, config) != "edited elsewhere" {
		t.Fatal("files changed")
	}
	// An unchanged file that was edited also aborts the run.
	unchanged := snap(t, catalog)
	unchanged.Data = []byte("observed earlier")
	_, err = install(home, []fsx.Change{
		{Expected: unchanged, Data: []byte("observed earlier")}, {Expected: snap(t, config), Data: []byte("new")},
	}, false, time.Now)
	if err == nil || !strings.Contains(err.Error(), "geändert") || readString(t, config) != "edited elsewhere" {
		t.Fatalf("unchanged-but-edited file: %v", err)
	}
}

func TestInstallRollsBackCatalogIfConfigReplaceFails(t *testing.T) {
	home, config, catalog := installRig(t)
	setInstallHook(t, func(path string) error {
		if path == config {
			return errors.New("simulated config write failure")
		}
		return nil
	})
	_, err := install(home, []fsx.Change{
		{Expected: snap(t, catalog), Data: []byte("new catalog")}, {Expected: snap(t, config), Data: []byte("new config")},
	}, false, time.Now)
	if err == nil {
		t.Fatal("want error")
	}
	if readString(t, catalog) != "old catalog" || readString(t, config) != "old config" {
		t.Fatal("not rolled back")
	}
	backups, _ := filepath.Glob(filepath.Join(home, "backups", "gateway-setup-*"))
	if len(backups) != 1 {
		t.Fatalf("backups %v", backups)
	}
	if readString(t, filepath.Join(backups[0], "config.toml")) != "old config" {
		t.Fatal("backup content")
	}
	if _, err := os.Stat(filepath.Join(backups[0], "restore-info.json")); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentEditOfInstalledCatalogPreventsConfigCommit(t *testing.T) {
	home, config, catalog := installRig(t)
	setInstallHook(t, func(path string) error {
		if path == config {
			writeFile(t, catalog, "changed by another process")
		}
		return nil
	})
	if _, err := install(home, []fsx.Change{
		{Expected: snap(t, catalog), Data: []byte("new catalog")}, {Expected: snap(t, config), Data: []byte("new config")},
	}, false, time.Now); err == nil {
		t.Fatal("want error")
	}
	if readString(t, config) != "old config" || readString(t, catalog) != "changed by another process" {
		t.Fatalf("config %q catalog %q", readString(t, config), readString(t, catalog))
	}
}

func TestInstallDryRunAndUnchangedFilesWriteNothing(t *testing.T) {
	home, config, catalog := installRig(t)
	res, err := install(home, []fsx.Change{
		{Expected: snap(t, catalog), Data: []byte("new catalog")}, {Expected: snap(t, config), Data: []byte("old config")},
	}, true, time.Now)
	if err != nil || res.BackupDir != "" || readString(t, catalog) != "old catalog" {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	res, err = install(home, []fsx.Change{{Expected: snap(t, config), Data: []byte("old config")}}, false, time.Now)
	if err != nil || res.BackupDir != "" || len(res.Changed) != 0 {
		t.Fatalf("unchanged: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(home, "backups")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("backup created")
	}
}

func TestSwitchStateValidation(t *testing.T) {
	valid := []string{
		`{"version": 1, "openai": {"model_provider": "openai"}, "gateway": null}`,
		`{"version": 1, "openai": {}, "gateway": {"model_provider": "my-gw_1", "model": "m",
			"model_context_window": 200000, "model_auto_compact_token_limit": -1}, "extra": true}`,
	}
	for _, raw := range valid {
		if _, err := loadSwitchState(fsx.Snapshot{Exists: true, Data: []byte(raw)}); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	invalid := []string{
		`[]`, `{}`, `not json`,
		`{"version": 2, "openai": {}, "gateway": null}`,
		`{"version": 1, "gateway": null}`,
		`{"version": 1, "openai": {}}`,
		`{"version": 1, "openai": null, "gateway": null}`,
		`{"version": 1, "openai": {"model_provider": "other"}, "gateway": null}`,
		`{"version": 1, "openai": {"unknown": "x"}, "gateway": null}`,
		`{"version": 1, "openai": {"model": " "}, "gateway": null}`,
		`{"version": 1, "openai": {"model": 3}, "gateway": null}`,
		`{"version": 1, "openai": {"model_context_window": 2.5}, "gateway": null}`,
		`{"version": 1, "openai": {"model_context_window": 2e5}, "gateway": null}`,
		`{"version": 1, "openai": {"model_context_window": "1"}, "gateway": null}`,
		`{"version": 1, "openai": {}, "gateway": {}}`,
		`{"version": 1, "openai": {}, "gateway": {"model_provider": "openai"}}`,
		`{"version": 1, "openai": {}, "gateway": {"model_provider": "lmstudio"}}`,
		`{"version": 1, "openai": {}, "gateway": {"model_provider": "bad.id"}}`,
	}
	for _, raw := range invalid {
		_, err := loadSwitchState(fsx.Snapshot{Exists: true, Data: []byte(raw)})
		if err == nil || !strings.Contains(err.Error(), "gateway-switch-state.json") {
			t.Errorf("%s: %v", raw, err)
		}
	}
	saved, err := loadSwitchState(fsx.Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if got := encodeForTest(t, sortedJSON(saved)); got != "{\n  \"gateway\": null,\n  \"openai\": {\n    \"model_provider\": \"openai\"\n  },\n  \"version\": 1\n}\n" {
		t.Fatalf("default state %q", got)
	}
}

func TestTokenIsNotAcceptedAsFlag(t *testing.T) {
	var names []string
	for _, f := range New().Flags() {
		names = append(names, f.Name)
		if f.Bool {
			t.Errorf("%s is a bool flag", f.Name)
		}
	}
	if !reflect.DeepEqual(names, []string{"codex-home", "codex", "provider", "model", "output"}) {
		t.Fatalf("flags %v", names)
	}
}

func TestTargetMetadata(t *testing.T) {
	cx := New()
	if cx.ID() != "codex" || cx.Title() != "Codex (App und CLI)" {
		t.Fatalf("%s %s", cx.ID(), cx.Title())
	}
	for _, a := range []target.Action{target.ActionSetup, target.ActionOn, target.ActionOff, target.ActionUpdate} {
		if !cx.Supports(a) {
			t.Errorf("does not support %s", a)
		}
		if got := cx.NeedsCredentials(a, target.Options{}); got != (a == target.ActionSetup) {
			t.Errorf("NeedsCredentials(%s) = %v", a, got)
		}
	}
	if cx.Supports("other") {
		t.Error("supports unknown action")
	}
}

func TestCodexHomeResolution(t *testing.T) {
	base := t.TempDir()
	vars := map[string]string{}
	env := target.Env{
		Home: filepath.Join(base, "user"), GOOS: runtime.GOOS,
		Getenv: func(k string) string { return vars[k] },
	}
	resolved, _ := filepath.EvalSymlinks(base)
	if got := codexHome(env, target.Options{}); got != filepath.Join(resolved, "user", ".codex") {
		t.Errorf("default %s", got)
	}
	vars["CODEX_HOME"] = filepath.Join(base, "env-home")
	if got := codexHome(env, target.Options{}); got != filepath.Join(resolved, "env-home") {
		t.Errorf("CODEX_HOME %s", got)
	}
	o := target.Options{Extra: map[string]string{"codex-home": "~/flag home"}}
	if got := codexHome(env, o); got != filepath.Join(resolved, "user", "flag home") {
		t.Errorf("flag %s", got)
	}
	// Existing symlinks resolve like Python's Path.resolve().
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "target"), link); err == nil {
		if err := os.Mkdir(filepath.Join(base, "target"), 0o700); err != nil {
			t.Fatal(err)
		}
		o.Extra["codex-home"] = filepath.Join(link, "sub")
		if got := codexHome(env, o); got != filepath.Join(resolved, "target", "sub") {
			t.Errorf("symlink %s", got)
		}
	}
}

func TestFlagScopesAreCheckedBeforeCodexRuns(t *testing.T) {
	r := newFakeRig(t)
	missing := filepath.Join(t.TempDir(), "no-codex")
	cases := []struct {
		name string
		run  func(o target.Options) error
		flag string
	}{
		{"on with provider", func(o target.Options) error { _, err := New().Switch(context.Background(), r.env, true, o); return err }, "provider"},
		{"off with model", func(o target.Options) error {
			_, err := New().Switch(context.Background(), r.env, false, o)
			return err
		}, "model"},
		{"off with output", func(o target.Options) error {
			_, err := New().Switch(context.Background(), r.env, false, o)
			return err
		}, "output"},
		{"update with model", func(o target.Options) error { _, err := New().Update(context.Background(), r.env, o); return err }, "model"},
		{"setup with output", func(o target.Options) error {
			_, err := New().Setup(context.Background(), r.env, target.Connection{Root: r.gw.url(), Token: testToken}, o)
			return err
		}, "output"},
	}
	for _, c := range cases {
		o := r.opts(false, "codex", missing, c.flag, "x")
		err := c.run(o)
		if err == nil || !strings.Contains(err.Error(), "--"+c.flag) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if r.exists("") || len(r.gw.requests()) != 0 {
		t.Fatal("something was written or requested")
	}
}

func TestMissingExplicitCodexIsAnError(t *testing.T) {
	r := newFakeRig(t)
	_, err := r.setup(false, "codex", filepath.Join(t.TempDir(), "no-codex"))
	if err == nil || !strings.Contains(err.Error(), "--codex") {
		t.Fatalf("err %v", err)
	}
	if r.exists("") || len(r.gw.requests()) != 0 {
		t.Fatal("something was written or requested")
	}
}

func TestInvalidTokenIsRejectedBeforeAnything(t *testing.T) {
	r := newFakeRig(t)
	for _, token := range []string{"", "two words", "tab\there", "line\nbreak", "nul\x00", "nbsp x"} {
		_, err := New().Setup(context.Background(), r.env,
			target.Connection{Root: r.gw.url(), Token: token}, r.opts(false))
		if err == nil || !strings.Contains(err.Error(), "Ungültiger Gateway-Token.") {
			t.Errorf("%q: %v", token, err)
		}
	}
	if r.exists("") || len(r.gw.requests()) != 0 {
		t.Fatal("something was written or requested")
	}
}

func recordFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "record.jsonl")
	t.Setenv("FAKECODEX_RECORD", p)
	return p
}

func recorded(t *testing.T, p string) []map[string]any {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestSetupWritesCatalogStateAndConfigInOrderPrivately(t *testing.T) {
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{"approval_policy": "on-request", "model": "gpt-account"}`))
	original := r.read("config.toml")
	var order []string
	setInstallHook(t, func(path string) error { order = append(order, filepath.Base(path)); return nil })
	res := r.mustSetup()
	if want := []string{"model_catalog-local.json", "gateway-switch-state.json", "config.toml"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("write order %v", order)
	}
	provider, model := summary(t, res)
	if provider != "gateway_127_0_0_1" || model != "qwen3.8-27b-loaded" {
		t.Fatalf("summary %q", res.Message)
	}
	if !strings.HasSuffix(res.Message, "Codex vollständig neu starten und einen neuen Chat öffnen.") {
		t.Errorf("message %q", res.Message)
	}
	cfg := r.fakeConfig()
	catalogPath := filepath.Join(codexHome(r.env, r.opts(false)), "model_catalog-local.json")
	if cfg["model_provider"] != provider || cfg["model"] != model || cfg["model_catalog_json"] != catalogPath ||
		cfg["model_reasoning_effort"] != "xhigh" || cfg["approval_policy"] != "on-request" {
		t.Fatalf("config %v", cfg)
	}
	gw := cfg["model_providers"].(map[string]any)[provider].(map[string]any)
	if gw["experimental_bearer_token"] != testToken || gw["base_url"] != r.gw.url() ||
		gw["wire_api"] != "responses" || gw["requires_openai_auth"] != false || gw["name"] != provider {
		t.Fatalf("provider %v", gw)
	}
	state := string(r.read("gateway-switch-state.json"))
	if strings.Contains(state, testToken) {
		t.Fatal("token in switch state")
	}
	var saved map[string]any
	if err := json.Unmarshal([]byte(state), &saved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved["openai"], map[string]any{"model": "gpt-account"}) {
		t.Errorf("account snapshot %v", saved["openai"])
	}
	if g := saved["gateway"].(map[string]any); g["model_provider"] != provider || g["model"] != model ||
		g["model_catalog_json"] != catalogPath || g["model_reasoning_effort"] != "xhigh" {
		t.Errorf("gateway snapshot %v", g)
	}
	if res.BackupDir == "" || !strings.HasPrefix(filepath.Base(res.BackupDir), "gateway-setup-") ||
		filepath.Dir(res.BackupDir) != filepath.Join(codexHome(r.env, r.opts(false)), "backups") {
		t.Fatalf("backup %q", res.BackupDir)
	}
	if got, _ := os.ReadFile(filepath.Join(res.BackupDir, "config.toml")); !bytes.Equal(got, original) {
		t.Errorf("backup config %q", got)
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(readString(t, filepath.Join(res.BackupDir, "restore-info.json"))), &info); err != nil {
		t.Fatal(err)
	}
	if files, _ := info["files"].([]any); len(files) != 3 {
		t.Errorf("restore info %v", info)
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"config.toml", "gateway-switch-state.json", "model_catalog-local.json"} {
			if fi, err := os.Stat(r.path(name)); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %v %v", name, fi.Mode(), err)
			}
		}
	}
	if !reflect.DeepEqual(r.gw.requests(), modelsRequest()) {
		t.Errorf("requests %v", r.gw.requests())
	}
	// A second identical run changes nothing and takes no backup.
	res = r.mustSetup()
	if res.BackupDir != "" || len(res.Changed) != 0 || len(r.backups()) != 1 {
		t.Fatalf("second run %+v backups %v", res, r.backups())
	}
}

func TestTokenNeverAppearsInArgvResultOrSwitchState(t *testing.T) {
	r := newFakeRig(t)
	rec := recordFile(t)
	res := r.mustSetup()
	for _, rec := range recorded(t, rec) {
		if args, ok := rec["args"]; ok && strings.Contains(encodeForTest(t, args), testToken) {
			t.Fatalf("token in argv %v", args)
		}
	}
	all := res.Message + strings.Join(res.Warnings, "") + strings.Join(res.Changed, "") + res.BackupDir
	if strings.Contains(all, testToken) {
		t.Fatal("token in result")
	}
	if strings.Contains(string(r.read("gateway-switch-state.json")), testToken) {
		t.Fatal("token in switch state")
	}
}

func TestCodexRunsOnlyInAPrivateStagingHome(t *testing.T) {
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{}`))
	rec := recordFile(t)
	r.mustSetup()
	if _, err := r.update(false); err != nil {
		t.Fatal(err)
	}
	r.mustSwitch(false)
	home := codexHome(r.env, r.opts(false))
	runs := 0
	for _, entry := range recorded(t, rec) {
		if _, ok := entry["args"]; !ok {
			continue
		}
		runs++
		staged, _ := entry["codex_home"].(string)
		if staged == "" || staged == home || strings.HasPrefix(staged, home+string(filepath.Separator)) {
			t.Fatalf("Codex ran with CODEX_HOME %q", staged)
		}
		if cwd, _ := entry["cwd"].(string); cwd != staged {
			t.Fatalf("Codex ran in %q, not its staging home %q", cwd, staged)
		}
		if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging home %q left behind", staged)
		}
	}
	if runs == 0 {
		t.Fatal("nothing recorded")
	}
}

func TestSetupDryRunCreatesNothing(t *testing.T) {
	r := newFakeRig(t)
	res, err := r.setup(true)
	if err != nil {
		t.Fatal(err)
	}
	if _, model := summary(t, res); model != "qwen3.8-27b-loaded" || !strings.HasPrefix(res.Message, "Vorschau geprüft") {
		t.Fatalf("message %q", res.Message)
	}
	if r.exists("") {
		t.Fatal("CODEX_HOME created")
	}
	if !reflect.DeepEqual(r.gw.requests(), modelsRequest()) {
		t.Errorf("requests %v", r.gw.requests())
	}
}

func TestUnauthorizedTokenIsReportedUnchangedAndNothingIsWritten(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		r := newFakeRig(t)
		r.write("config.toml", []byte(`{"model": "x"}`))
		r.gw.setStatus(status)
		_, err := r.setup(false)
		if !errors.Is(err, gatewayapi.ErrUnauthorized) {
			t.Fatalf("%d: %v", status, err)
		}
		if got := r.files(); !reflect.DeepEqual(got, map[string]string{"config.toml": `{"model": "x"}`}) || r.exists("backups") {
			t.Fatalf("%d: files %v", status, got)
		}
	}
}

func TestManagedOverridesAbortSetupWithoutWriting(t *testing.T) {
	for name, env := range map[string][2]string{
		"effective model":     {"FAKECODEX_EFFECTIVE", `{"model": "managed"}`},
		"effective effort":    {"FAKECODEX_EFFECTIVE", `{"model_reasoning_effort": "high"}`},
		"masked catalog":      {"FAKECODEX_LAYERS", `[{"name": {"type": "user", "profile": "p"}, "version": "v", "config": {"model_catalog_json": "/other.json"}}]`},
		"provider auth":       {"FAKECODEX_EFFECTIVE", `{"model_providers": {"gateway_127_0_0_1": {"env_key": "MANAGED"}}}`},
		"write not accepted":  {"FAKECODEX_WRITE_STATUS", "okOverridden"},
		"write status absent": {"FAKECODEX_WRITE_STATUS", "error"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFakeRig(t)
			r.write("config.toml", []byte(`{}`))
			t.Setenv(env[0], env[1])
			_, err := r.setup(false)
			if err == nil || !strings.Contains(err.Error(), "verwaltete Vorgaben") {
				t.Fatalf("err %v", err)
			}
			if got := r.files(); !reflect.DeepEqual(got, map[string]string{"config.toml": `{}`}) || r.exists("backups") {
				t.Fatalf("files %v", got)
			}
		})
	}
}

func TestSwitchRoundTripKeepsTokenAndMakesNoRequests(t *testing.T) {
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{"model": "gpt-account", "model_reasoning_effort": "high", "review_model": "gpt-review"}`))
	r.mustSetup()
	catalog := r.read("model_catalog-local.json")
	r.gw.clear()
	off := r.mustSwitch(false)
	cfg := r.fakeConfig()
	if cfg["model"] != "gpt-account" || cfg["model_reasoning_effort"] != "high" || cfg["review_model"] != "gpt-review" {
		t.Fatalf("account config %v", cfg)
	}
	for _, key := range []string{"model_provider", "model_catalog_json"} {
		if _, present := cfg[key]; present {
			t.Errorf("%s kept in account mode", key)
		}
	}
	if !strings.Contains(string(r.read("config.toml")), testToken) {
		t.Error("stored gateway token removed")
	}
	if !strings.Contains(off.Message, "Normaler OpenAI-Account aktiv.") || !strings.Contains(off.Message, "anmelden") ||
		!strings.Contains(off.Message, "Codex vollständig neu starten und einen neuen Chat öffnen.") || off.BackupDir == "" {
		t.Errorf("off result %+v", off)
	}
	if res := r.mustSwitch(false); res.BackupDir != "" || len(res.Changed) != 0 {
		t.Errorf("repeated off %+v", res)
	}
	on := r.mustSwitch(true)
	cfg = r.fakeConfig()
	if cfg["model_provider"] != "gateway_127_0_0_1" || cfg["model"] != "qwen3.8-27b-loaded" || cfg["review_model"] != nil {
		t.Fatalf("gateway config %v", cfg)
	}
	if !strings.HasPrefix(on.Message, "Gateway aktiv.") {
		t.Errorf("on message %q", on.Message)
	}
	if !bytes.Equal(r.read("model_catalog-local.json"), catalog) {
		t.Error("catalog changed by switching")
	}
	if len(r.gw.requests()) != 0 {
		t.Errorf("switching contacted the gateway: %v", r.gw.requests())
	}
	for _, b := range r.backups() {
		if !strings.HasPrefix(b, "gateway-setup-") {
			t.Errorf("backup %s", b)
		}
	}
}

func TestSwitchWithoutStoredGatewayFails(t *testing.T) {
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{"model": "gpt-account"}`))
	_, err := r.switchTo(true, false)
	if err == nil || !strings.Contains(err.Error(), "Kein Gateway gespeichert") {
		t.Fatalf("err %v", err)
	}
	r.write("config.toml", []byte(`{"model_provider": "ollama"}`))
	_, err = r.switchTo(false, false)
	if err == nil || !strings.Contains(err.Error(), "kein eingerichtetes Gateway") {
		t.Fatalf("err %v", err)
	}
	if got := r.files(); len(got) != 1 {
		t.Fatalf("files %v", got)
	}
}

func TestUpdateInAccountModeRefreshesStoredGatewayCatalogOnly(t *testing.T) {
	r := newFakeRig(t)
	r.mustSetup()
	r.mustSwitch(false)
	beforeConfig, beforeState := r.read("config.toml"), r.read("gateway-switch-state.json")
	r.gw.addRow(map[string]any{"id": "new-local-model", "context_length": 131072})
	r.gw.clear()
	res, err := r.update(false)
	if err != nil {
		t.Fatal(err)
	}
	catalog := mustObj(t, string(r.read("model_catalog-local.json")))
	var visible []string
	for _, m := range targetutilList(catalog) {
		if v, _ := m.Get("visibility"); v == "list" {
			s, _ := m.Get("slug")
			visible = append(visible, s.(string))
		}
	}
	if !slices.Contains(visible, "new-local-model") {
		t.Fatalf("visible %v", visible)
	}
	if !bytes.Equal(r.read("config.toml"), beforeConfig) || !bytes.Equal(r.read("gateway-switch-state.json"), beforeState) {
		t.Fatal("config or switch state changed")
	}
	if !reflect.DeepEqual(r.gw.requests(), modelsRequest()) {
		t.Fatalf("requests %v", r.gw.requests())
	}
	if res.BackupDir == "" || !strings.HasPrefix(filepath.Base(res.BackupDir), "model-catalog-sync-") ||
		!strings.Contains(res.Message, "2 sichtbare Modelle") ||
		!strings.HasSuffix(res.Message, "Codex vollständig neu starten und einen neuen Chat öffnen.") {
		t.Fatalf("result %+v", res)
	}
}

func targetutilList(catalog *jsonobj.Object) []*jsonobj.Object {
	list, _ := catalog.Get("models")
	var out []*jsonobj.Object
	for _, m := range list.([]any) {
		out = append(out, m.(*jsonobj.Object))
	}
	return out
}

func TestUpdateRules(t *testing.T) {
	r := newFakeRig(t)
	if _, err := r.update(false); err == nil || !strings.Contains(err.Error(), "Zuerst Gateway einrichten") {
		t.Fatalf("missing home: %v", err)
	}
	r.write("config.toml", []byte(`{}`))
	if _, err := r.update(false); err == nil || !strings.Contains(err.Error(), "Kein model_provider") {
		t.Fatalf("no provider: %v", err)
	}
	if _, err := r.update(false, "provider", "absent"); err == nil || !strings.Contains(err.Error(), "Provider nicht gefunden: absent") {
		t.Fatalf("unknown provider: %v", err)
	}
	r.mustSetup()
	before := r.files()
	r.gw.addRow(map[string]any{"id": "new-local-model", "context_length": 131072})
	if _, err := r.update(true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.files(), before) {
		t.Fatal("dry run changed files")
	}
	// --output writes an alternative catalog and leaves the active one.
	out := filepath.Join(t.TempDir(), "alt.json")
	res, err := r.update(false, "output", out, "provider", "gateway_127_0_0_1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); err != nil || !reflect.DeepEqual(r.files(), before) ||
		res.BackupDir != "" && filepath.Dir(filepath.Dir(res.BackupDir)) != filepath.Dir(resolvePath(out)) {
		t.Fatalf("output run: %+v %v", res, err)
	}
	r.gw.setStatus(http.StatusUnauthorized)
	if _, err := r.update(false); !errors.Is(err, gatewayapi.ErrUnauthorized) {
		t.Fatalf("401: %v", err)
	}
}

func TestStatus(t *testing.T) {
	r := newFakeRig(t)
	cx := New()
	missing := r.opts(false, "codex", filepath.Join(t.TempDir(), "no-codex"))
	if st := cx.Status(context.Background(), r.env, missing); st != (target.Status{}) {
		t.Fatalf("without codex %+v", st)
	}
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != (target.Status{Installed: true}) {
		t.Fatalf("fresh %+v", st)
	}
	r.mustSetup()
	want := target.Status{Installed: true, Configured: true, Active: true, Detail: "gateway_127_0_0_1"}
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != want {
		t.Fatalf("after setup %+v", st)
	}
	r.mustSwitch(false)
	want.Active = false
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != want {
		t.Fatalf("after off %+v", st)
	}
	if len(r.gw.requests()) != 1 {
		t.Fatalf("status contacted the gateway: %v", r.gw.requests())
	}
}

func TestMalformedExistingCatalogStopsSetupBeforeCodexRuns(t *testing.T) {
	for _, raw := range []string{`[]`, `{"models": {}}`, `{}`} {
		r := newFakeRig(t)
		r.write("model_catalog-local.json", []byte(raw))
		rec := recordFile(t)
		_, err := r.setup(false)
		if err == nil || !strings.Contains(err.Error(), "kein models-Array") {
			t.Fatalf("%s: %v", raw, err)
		}
		if _, statErr := os.Stat(rec); !errors.Is(statErr, os.ErrNotExist) || len(r.gw.requests()) != 0 {
			t.Fatalf("%s: Codex ran or gateway contacted", raw)
		}
	}
}

// bundledRuns returns the recorded `debug models --bundled` invocations.
func bundledRuns(t *testing.T, rec string) []map[string]any {
	t.Helper()
	var runs []map[string]any
	for _, entry := range recorded(t, rec) {
		args, _ := entry["args"].([]any)
		if len(args) == 3 && args[0] == "debug" && args[1] == "models" && args[2] == "--bundled" {
			runs = append(runs, entry)
		}
	}
	return runs
}

func TestBundledCatalogRunsBeforeTheConfigIsStaged(t *testing.T) {
	// The copied config may name a catalog that does not exist yet, so
	// setup, switch and status read the bundled metadata in an empty stage
	// (reference setup_gateway.py run_setup / switch_gateway).
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{}`))
	for name, run := range map[string]func(){
		"setup":  func() { r.mustSetup() },
		"switch": func() { r.mustSwitch(false) },
		"status": func() { New().Status(context.Background(), r.env, r.opts(false)) },
	} {
		rec := recordFile(t)
		run()
		runs := bundledRuns(t, rec)
		if len(runs) == 0 {
			t.Fatalf("%s: no bundled run recorded", name)
		}
		for _, entry := range runs {
			if entry["config_present"] != false {
				t.Errorf("%s: bundled catalog read with config.toml already staged", name)
			}
		}
	}
}

func TestFailedSetupLeavesNoStagingHome(t *testing.T) {
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{}`))
	r.gw.setStatus(http.StatusInternalServerError)
	rec := recordFile(t)
	if _, err := r.setup(false); err == nil {
		t.Fatal("setup succeeded against a failing gateway")
	}
	runs := 0
	for _, entry := range recorded(t, rec) {
		staged, _ := entry["codex_home"].(string)
		if staged == "" {
			continue
		}
		runs++
		if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging home %q left behind after a failed FetchModels", staged)
		}
	}
	if runs == 0 {
		t.Fatal("Codex never ran before FetchModels")
	}
}

// failRemoval makes staging-home removal fail and cleans up afterwards.
func failRemoval(t *testing.T) *[]string {
	t.Helper()
	var dirs []string
	prev := removeAll
	removeAll = func(dir string) error {
		dirs = append(dirs, dir)
		return errors.New("busy")
	}
	t.Cleanup(func() {
		removeAll = prev
		for _, d := range dirs {
			_ = os.RemoveAll(d)
		}
	})
	return &dirs
}

//nolint:misspell // German text
func leftoverWarning(dir string) string {
	return "Temporäres Verzeichnis konnte nicht entfernt werden: " + dir +
		" (enthält eine Kopie der Codex-Konfiguration mit Token); bitte löschen."
}

func TestStagingLeftoverIsReported(t *testing.T) {
	r := newFakeRig(t)
	r.write("config.toml", []byte(`{}`))
	dirs := failRemoval(t)
	check := func(name string, res target.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(*dirs) != 1 {
			t.Fatalf("%s: %d stages removed, want 1", name, len(*dirs))
		}
		if !slices.Contains(res.Warnings, leftoverWarning((*dirs)[0])) {
			t.Fatalf("%s: warnings %q lack the leftover %q", name, res.Warnings, (*dirs)[0])
		}
		*dirs = (*dirs)[:0]
	}
	res, err := r.setup(false)
	check("setup", res, err)
	res, err = r.update(false)
	check("update", res, err)
	res, err = r.switchTo(false, false)
	check("switch", res, err)

	var out bytes.Buffer
	r.env.Out = &out
	New().Status(context.Background(), r.env, r.opts(false))
	if len(*dirs) != 1 || !strings.Contains(out.String(), "Warnung: "+leftoverWarning((*dirs)[0])) {
		t.Fatalf("status output %q, stages %q", out.String(), *dirs)
	}
	*dirs = (*dirs)[:0]

	out.Reset()
	r.gw.setStatus(http.StatusInternalServerError)
	if _, err := r.setup(false); err == nil {
		t.Fatal("setup succeeded against a failing gateway")
	}
	if len(*dirs) != 1 || !strings.Contains(out.String(), "Warnung: "+leftoverWarning((*dirs)[0])) {
		t.Fatalf("failed setup output %q, stages %q", out.String(), *dirs)
	}
}

func TestPreflightSetupChecksScopeURLAndCodex(t *testing.T) {
	r := newFakeRig(t)
	p, ok := New().(target.Preflighter)
	if !ok {
		t.Fatal("target does not preflight setup")
	}
	ctx := context.Background()
	if err := p.PreflightSetup(ctx, r.env, r.gw.url(), r.opts(false)); err != nil {
		t.Fatalf("valid: %v", err)
	}
	if err := p.PreflightSetup(ctx, r.env, "http://gw.example.test", r.opts(false)); err == nil {
		t.Error("remote http URL accepted")
	}
	missing := r.opts(false, "codex", filepath.Join(t.TempDir(), "no-codex"))
	if err := p.PreflightSetup(ctx, r.env, r.gw.url(), missing); err == nil || !strings.Contains(err.Error(), "--codex") {
		t.Errorf("missing Codex: %v", err)
	}
	if err := p.PreflightSetup(ctx, r.env, r.gw.url(), r.opts(false, "output", "x.json")); err == nil || err.Error() != msgOutputScope {
		t.Errorf("--output: %v", err)
	}
	if len(r.gw.requests()) != 0 || r.exists("") {
		t.Fatal("preflight contacted the gateway or created CODEX_HOME")
	}
}

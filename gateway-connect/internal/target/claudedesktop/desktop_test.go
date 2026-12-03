// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/cli"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/prompt"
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

const (
	token   = "synthetic-test-token-never-real"
	oldID   = "11111111-1111-4111-8111-111111111111"
	otherID = "22222222-2222-4222-8222-222222222222"
	aliasA  = "anthropic-local-111111111111"
)

// catalogRows is the reference's ROWS fixture.
func catalogRows() []any {
	return []any{
		map[string]any{"id": "claude-sonnet-4-5"},
		map[string]any{
			"id": "anthropic-local-aa", "original_model_id": "local/model-loaded",
			"display_name": "Local Model Loaded",
		},
	}
}

func data(rows ...any) map[string]any { return map[string]any{"data": rows} }

type request struct {
	method, path string
	header       http.Header
}

// gateway is a loopback fake of the two model-catalog endpoints. Every path
// answers with payload unless routes has an entry for it.
type gateway struct {
	mu       sync.Mutex
	payload  any // a JSON value or raw []byte
	routes   map[string]any
	status   int
	hook     func(path string)
	requests []request
	url      string
}

func newGateway(t *testing.T, payload any) *gateway {
	t.Helper()
	g := &gateway{payload: payload, status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.requests = append(g.requests, request{r.Method, r.URL.Path, r.Header.Clone()})
		hook, status, body := g.hook, g.status, g.payload
		if v, ok := g.routes[r.URL.Path]; ok {
			body = v
		}
		g.mu.Unlock()
		if hook != nil {
			hook(r.URL.Path)
		}
		raw, ok := body.([]byte)
		if !ok {
			raw, _ = json.Marshal(body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL + "/prefix"
	return g
}

func (g *gateway) set(payload any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.payload = payload
}

func (g *gateway) reqs() []request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.requests)
}

func (g *gateway) clear() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = nil
}

// counts reports the number of requests per HTTP method.
func (g *gateway) counts() map[string]int {
	out := map[string]int{}
	for _, r := range g.reqs() {
		out[r.method]++
	}
	return out
}

func (g *gateway) paths() []string {
	var out []string
	for _, r := range g.reqs() {
		out = append(out, r.method+" "+r.path)
	}
	return out
}

// rig mirrors the reference's SetupTests fixture.
type rig struct {
	root, library, manifest, backups, app string
	env                                   target.Env
}

func newRig(t *testing.T) *rig {
	t.Helper()
	root := filepath.Join(t.TempDir(), "Claude setup ü ")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &rig{
		root:     root,
		library:  filepath.Join(root, "app", "configLibrary"),
		manifest: filepath.Join(root, "home", ".claude", "desktop-gateway-models.json"),
		backups:  filepath.Join(root, "home", ".claude", "backups"),
		app:      filepath.Join(root, "app", "claude_desktop_config.json"),
	}
	r.env = target.Env{
		Home: filepath.Join(root, "home"), GOOS: runtime.GOOS, Out: &bytes.Buffer{}, Now: time.Now,
		Getenv: func(string) string { return "" },
	}
	return r
}

func (r *rig) opts(kv ...string) target.Options {
	extra := map[string]string{"config-library": r.library, "manifest": r.manifest, "backup-dir": r.backups}
	for i := 0; i+1 < len(kv); i += 2 {
		extra[kv[i]] = kv[i+1]
	}
	return target.Options{Timeout: 5 * time.Second, Extra: extra}
}

func dryRun(o target.Options) target.Options {
	o.DryRun = true
	return o
}

func noSecret(t *testing.T, res target.Result, err error) {
	t.Helper()
	text := strings.Join(append(append(slices.Clone(res.Changed), res.Warnings...), res.BackupDir, res.Message), "\n")
	if err != nil {
		text += err.Error()
	}
	if strings.Contains(text, token) || strings.Contains(text, fakeSecret) {
		t.Fatalf("output contains the token: %q", text)
	}
}

func (r *rig) setupWith(t *testing.T, url string, o target.Options, scheme gatewayapi.AuthScheme, secret string) (target.Result, error) {
	t.Helper()
	res, err := New().Setup(context.Background(), r.env, target.Connection{Root: url, Token: secret, Scheme: scheme}, o)
	noSecret(t, res, err)
	return res, err
}

func (r *rig) setup(t *testing.T, url string, o target.Options) (target.Result, error) {
	t.Helper()
	return r.setupWith(t, url, o, gatewayapi.Bearer, token)
}

func (r *rig) mustSetup(t *testing.T, url string) target.Result {
	t.Helper()
	res, err := r.setup(t, url, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *rig) switchTo(t *testing.T, on bool, o target.Options) (target.Result, error) {
	t.Helper()
	res, err := New().Switch(context.Background(), r.env, on, o)
	noSecret(t, res, err)
	return res, err
}

func (r *rig) update(t *testing.T, o target.Options) (target.Result, error) {
	t.Helper()
	res, err := New().Update(context.Background(), r.env, o)
	noSecret(t, res, err)
	return res, err
}

// snapshot maps every file below root (relative path) to its content.
func (r *rig) snapshot(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.Walk(r.root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			rel, _ := filepath.Rel(r.root, p)
			out[filepath.ToSlash(rel)] = string(readFile(t, p))
		}
		return nil
	})
	return out
}

func withoutBackups(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if !strings.HasPrefix(k, "home/.claude/backups/") {
			out[k] = v
		}
	}
	return out
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(raw))
}

func readObject(t *testing.T, path string) map[string]any {
	t.Helper()
	return mustObject(t, readFile(t, path))
}

func (r *rig) profile(id string) string { return filepath.Join(r.library, id+".json") }

func (r *rig) meta() string { return filepath.Join(r.library, "_meta.json") }

func (r *rig) existing(t *testing.T, gatewayProvider bool) {
	t.Helper()
	provider := "anthropic"
	if gatewayProvider {
		provider = "gateway"
	}
	writeJSON(t, r.meta(), map[string]any{
		"appliedId": oldID,
		"entries": []any{
			map[string]any{"id": oldID, "name": "Own profile"},
			map[string]any{"id": otherID, "name": "Other profile", "extra": true},
		},
		"future": map[string]any{"keep": 7},
	})
	writeJSON(t, r.profile(oldID), map[string]any{
		"inferenceProvider": provider,
		"inferenceModels":   []any{map[string]any{"name": "claude-sonnet-4-5", "labelOverride": "My Sonnet"}},
		"customSetting":     map[string]any{"enabled": true},
	})
	writeJSON(t, r.profile(otherID), map[string]any{"untouched": true})
	writeJSON(t, r.app, map[string]any{"deploymentMode": "1p", "mcpServers": map[string]any{"keep": map[string]any{}}})
}

func modelNames(t *testing.T, config map[string]any) []string {
	t.Helper()
	list, _ := config["inferenceModels"].([]any)
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, m.(map[string]any)["name"].(string))
	}
	return out
}

func (r *rig) applied(t *testing.T) string {
	t.Helper()
	id, _ := readObject(t, r.meta())["appliedId"].(string)
	return id
}

// readOnlyDir makes dir unwritable so a write into it fails, simulating a
// failing replacement of the files in it.
func readOnlyDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions as a non-root user")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

func TestTargetDescribesItself(t *testing.T) {
	d := New()
	if d.ID() != "claude-desktop" || d.Title() != "Claude Desktop" {
		t.Fatalf("id %q title %q", d.ID(), d.Title())
	}
	for _, a := range []target.Action{target.ActionSetup, target.ActionOn, target.ActionOff, target.ActionUpdate} {
		if !d.Supports(a) {
			t.Fatalf("does not support %s", a)
		}
		if d.NeedsCredentials(a, target.Options{}) != (a == target.ActionSetup) {
			t.Fatalf("NeedsCredentials(%s)", a)
		}
	}
	var flags []string
	for _, f := range d.Flags() {
		if f.Bool || f.Usage == "" {
			t.Fatalf("flag %+v", f)
		}
		flags = append(flags, f.Name)
	}
	want := []string{"config-library", "desktop-config", "manifest", "backup-dir", "auth-scheme"}
	if !reflect.DeepEqual(flags, want) {
		t.Fatalf("flags %v, want %v", flags, want)
	}
}

func TestFreshProfileCreatedActivatedAndCatalogFetchedOnly(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	res, err := r.setup(t, g.url+"/anthropic/v1/models", r.opts())
	if err != nil {
		t.Fatal(err)
	}
	meta := readObject(t, r.meta())
	id, _ := meta["appliedId"].(string)
	if !regexp.MustCompile(`^[a-f0-9-]{36}$`).MatchString(id) {
		t.Fatalf("appliedId %q", id)
	}
	if !sameValue(meta["entries"], []any{map[string]any{"id": id, "name": "gateway_127_0_0_1"}}) {
		t.Fatalf("entries %v", meta["entries"])
	}
	config := readObject(t, r.profile(id))
	for key, want := range map[string]any{
		"inferenceGatewayBaseUrl": g.url, "inferenceGatewayApiKey": token, "inferenceCredentialKind": "static",
		"inferenceGatewayAuthScheme": "bearer", "modelDiscoveryEnabled": true, "builtinBrowserEnabled": true,
		"deploymentDisplayName": "gateway_127_0_0_1", "inferenceProvider": "gateway",
	} {
		if config[key] != want {
			t.Fatalf("%s = %v, want %v", key, config[key], want)
		}
	}
	if got := modelNames(t, config); !reflect.DeepEqual(got, []string{"claude-sonnet-4-5", "anthropic-local-aa"}) {
		t.Fatalf("models %v", got)
	}
	if !sameValue(readObject(t, r.app), map[string]any{"deploymentMode": "3p"}) {
		t.Fatalf("app config %s", readFile(t, r.app))
	}
	if got := g.paths(); !reflect.DeepEqual(got, []string{"GET /prefix/anthropic/v1/models", "GET /prefix/v1/models"}) {
		t.Fatalf("requests %v", got)
	}
	if c := g.counts(); len(c) != 1 || c["GET"] != 2 {
		t.Fatalf("methods %v", c)
	}
	for _, q := range g.reqs() {
		if q.header.Get("Authorization") != "Bearer "+token {
			t.Fatalf("auth header %q", q.header.Get("Authorization"))
		}
	}
	if strings.Contains(string(readFile(t, r.manifest)), token) {
		t.Fatal("manifest contains the token")
	}
	if len(res.Changed) != 4 || res.BackupDir == "" || res.Message == "" {
		t.Fatalf("result %+v", res)
	}
	if !strings.HasPrefix(filepath.Base(res.BackupDir), "desktop-gateway-setup-") ||
		filepath.Dir(res.BackupDir) != r.backups || !exists(filepath.Join(res.BackupDir, "state.json")) {
		t.Fatalf("backup %q", res.BackupDir)
	}
}

func TestFreshProfileListsAnthropicModelsBeforeLocalAliases(t *testing.T) {
	r := newRig(t)
	preferred := map[string]any{
		"id": "anthropic-local-best", "original_model_id": "qwen3.8-best-loaded", "display_name": "Qwen 3.8 Best Loaded",
	}
	older := map[string]any{
		"id": "anthropic-local-old", "original_model_id": "qwen3.6-best-loaded", "display_name": "Qwen 3.6 Best Loaded",
	}
	g := newGateway(t, data(append(catalogRows(), older, preferred)...))
	r.mustSetup(t, g.url)
	names := modelNames(t, readObject(t, r.profile(r.applied(t))))
	if names[0] != "claude-sonnet-4-5" || !slices.Contains(names, "anthropic-local-best") {
		t.Fatalf("models %v", names)
	}
}

func TestExistingGatewayPreservesSettingsOtherProfilesAndBackups(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	before := r.snapshot(t)
	g := newGateway(t, data(catalogRows()...))
	if _, err := r.setupWith(t, g.url, r.opts(), gatewayapi.XAPIKey, token); err != nil {
		t.Fatal(err)
	}
	meta := readObject(t, r.meta())
	if meta["appliedId"] != oldID || !sameValue(meta["future"], map[string]any{"keep": json.Number("7")}) {
		t.Fatalf("meta %v", meta)
	}
	if string(readFile(t, r.profile(otherID))) != before["app/configLibrary/"+otherID+".json"] {
		t.Fatal("other profile changed")
	}
	config := readObject(t, r.profile(oldID))
	if !sameValue(config["customSetting"], map[string]any{"enabled": true}) {
		t.Fatalf("customSetting %v", config["customSetting"])
	}
	if first := config["inferenceModels"].([]any)[0].(map[string]any); first["labelOverride"] != "My Sonnet" {
		t.Fatalf("first model %v", first)
	}
	if config["inferenceGatewayAuthScheme"] != "x-api-key" {
		t.Fatalf("scheme %v", config["inferenceGatewayAuthScheme"])
	}
	if !sameValue(readObject(t, r.app)["mcpServers"], map[string]any{"keep": map[string]any{}}) {
		t.Fatal("mcpServers lost")
	}
	found := false
	_ = filepath.Walk(r.backups, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() && string(readFile(t, p)) == before["app/configLibrary/"+oldID+".json"] {
			found = true
		}
		return nil
	})
	if !found {
		t.Fatal("previous profile not backed up")
	}
	for _, q := range g.reqs() {
		if q.header.Get("X-Api-Key") != token || q.header.Get("Authorization") != "" {
			t.Fatalf("headers %v", q.header)
		}
	}
}

func TestNonGatewayProfileRetainedAndNewProfileSelected(t *testing.T) {
	r := newRig(t)
	r.existing(t, false)
	before := string(readFile(t, r.profile(oldID)))
	meta := readObject(t, r.meta())
	meta["hybridPointer"] = map[string]any{"bootstrapUrl": "https://org.example/bootstrap"}
	writeJSON(t, r.meta(), meta)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	updated := readObject(t, r.meta())
	if updated["appliedId"] == oldID || len(updated["entries"].([]any)) != 3 {
		t.Fatalf("meta %v", updated)
	}
	if _, ok := updated["hybridPointer"]; ok {
		t.Fatal("hybridPointer kept")
	}
	if string(readFile(t, r.profile(oldID))) != before {
		t.Fatal("old profile changed")
	}
}

func TestDryRunAndInvalidCatalogNeverWriteFiles(t *testing.T) {
	r := newRig(t)
	cases := []struct {
		payload any
		dry     bool
	}{
		{data(catalogRows()...), true},
		{data(), false},
		{map[string]any{"data": "broken"}, false},
		{[]byte("{invalid"), false},
		{map[string]any{"data": catalogRows(), "has_more": true}, false},
	}
	for i, c := range cases {
		before := r.snapshot(t)
		g := newGateway(t, c.payload)
		o := r.opts()
		o.DryRun = c.dry
		res, err := r.setup(t, g.url, o)
		if (err == nil) != c.dry {
			t.Fatalf("case %d: err %v", i, err)
		}
		if c.dry && (len(res.Changed) != 4 || res.BackupDir != "") {
			t.Fatalf("case %d: dry-run result %+v", i, res)
		}
		if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
			t.Fatalf("case %d: files changed: %v", i, got)
		}
	}
}

func TestHTTPErrorHasNoRemoteBodyOrTokenAndNoChanges(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, []byte(token+" denied"))
	g.status = http.StatusUnauthorized
	_, err := r.setup(t, g.url, r.opts())
	if !errors.Is(err, gatewayapi.ErrUnauthorized) {
		t.Fatalf("err %v, want ErrUnauthorized", err)
	}
	if strings.Contains(err.Error(), "denied") {
		t.Fatalf("remote body in error: %v", err)
	}
	if got := r.snapshot(t); len(got) != 0 {
		t.Fatalf("files written: %v", got)
	}
}

func TestUnaliasedLocalModelsReportActionableWarning(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(map[string]any{"id": "claude-sonnet-4-5"}, map[string]any{"id": "qwen-3-local"}))
	res := r.mustSetup(t, g.url)
	text := strings.Join(res.Warnings, "\n")
	if !strings.Contains(text, "automatische Claude-Aliase") || !strings.Contains(text, "für diesen Token") {
		t.Fatalf("warnings %q", res.Warnings)
	}
}

func TestOnlyUnaliasedModelsReportHowToEnableAliases(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(map[string]any{"id": "qwen-3-local"}))
	_, err := r.setup(t, g.url, r.opts())
	if err == nil || !strings.Contains(err.Error(), "automatische Claude-Aliase") {
		t.Fatalf("err %v", err)
	}
	if got := r.snapshot(t); len(got) != 0 {
		t.Fatalf("files written: %v", got)
	}
}

func TestExistingBootstrapGatewayIsPreservedAsSeparateProfile(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	config := readObject(t, r.profile(oldID))
	config["bootstrapUrl"] = "https://org.example/bootstrap"
	writeJSON(t, r.profile(oldID), config)
	before := string(readFile(t, r.profile(oldID)))
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	if string(readFile(t, r.profile(oldID))) != before {
		t.Fatal("bootstrap profile changed")
	}
	if r.applied(t) == oldID {
		t.Fatal("bootstrap profile still applied")
	}
}

func TestManifestMustNotOverwriteAnInactiveProfile(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	before := r.snapshot(t)
	g := newGateway(t, data(catalogRows()...))
	if _, err := r.setup(t, g.url, r.opts("manifest", r.profile(otherID))); err == nil {
		t.Fatal("want error")
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
	if len(g.reqs()) != 0 {
		t.Fatal("gateway contacted")
	}
}

func TestInvalidMetadataAbortsWithoutChangingFiles(t *testing.T) {
	r := newRig(t)
	writeJSON(t, r.meta(), map[string]any{"appliedId": "../outside", "entries": []any{}})
	before := r.snapshot(t)
	if _, err := r.setup(t, "https://gateway.example", r.opts()); err == nil {
		t.Fatal("want error")
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
}

func TestRepeatedSetupHasNoFileChangesOrNewBackup(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	before := r.snapshot(t)
	res := r.mustSetup(t, g.url)
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
	if len(res.Changed) != 0 || res.BackupDir != "" {
		t.Fatalf("result %+v", res)
	}
}

func TestInvalidTokenIsNeverSaved(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	for _, secret := range []string{"", " token ", "token\r\nheader", "token\x00", "token\x7f", "tökén"} {
		res, err := New().Setup(context.Background(), r.env,
			target.Connection{Root: g.url, Token: secret, Scheme: gatewayapi.Bearer}, r.opts())
		if err == nil {
			t.Fatalf("token of length %d accepted", len(secret))
		}
		if secret != "" && strings.Contains(err.Error()+strings.Join(res.Warnings, ""), secret) {
			t.Fatalf("token echoed: %v", err)
		}
		if got := r.snapshot(t); len(got) != 0 {
			t.Fatalf("files written: %v", got)
		}
	}
	if len(g.reqs()) != 0 {
		t.Fatal("invalid token sent to the gateway")
	}
}

func TestPreviouslyAvailableAliasRemovalIsVisible(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	g.set(data(map[string]any{"id": "claude-sonnet-4-5"}))
	res := r.mustSetup(t, g.url)
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "bisherige lokale Aliase") {
		t.Fatalf("warnings %q", res.Warnings)
	}
}

// assertBackupTaken proves the transaction got as far as writing (the
// backup is taken right before the first write), so the failure was a
// mid-transaction one and the rollback was exercised.
func assertBackupTaken(t *testing.T, r *rig) {
	t.Helper()
	states, _ := filepath.Glob(filepath.Join(r.backups, "*", "state.json"))
	if len(states) != 1 {
		t.Fatalf("backup states %v", states)
	}
}

func TestFreshSetupFailureRemovesNewFiles(t *testing.T) {
	r := newRig(t)
	// The library exists but is empty; the activation write into app/ fails.
	if err := os.MkdirAll(r.library, 0o700); err != nil {
		t.Fatal(err)
	}
	readOnlyDir(t, filepath.Dir(r.app))
	g := newGateway(t, data(catalogRows()...))
	if _, err := r.setup(t, g.url, r.opts()); err == nil {
		t.Fatal("want error")
	}
	if got := withoutBackups(r.snapshot(t)); len(got) != 0 {
		t.Fatalf("files left behind: %v", got)
	}
	assertBackupTaken(t, r)
}

func TestConcurrentMetaChangeAbortsBeforeWrites(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	profileBefore := string(readFile(t, r.profile(oldID)))
	g := newGateway(t, data(catalogRows()...))
	g.hook = func(path string) {
		if strings.HasSuffix(path, "/anthropic/v1/models") {
			meta := readObject(t, r.meta())
			meta["externalChange"] = true
			writeJSON(t, r.meta(), meta)
		}
	}
	if _, err := r.setup(t, g.url, r.opts()); err == nil {
		t.Fatal("want error")
	}
	if string(readFile(t, r.profile(oldID))) != profileBefore {
		t.Fatal("profile changed")
	}
	if exists(r.manifest) || exists(r.backups) {
		t.Fatal("manifest or backup written")
	}
}

func TestPartialWriteFailureRollsBackExistingFiles(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	before := r.snapshot(t)
	readOnlyDir(t, filepath.Dir(r.app))
	g := newGateway(t, data(catalogRows()...))
	_, err := r.setup(t, g.url, r.opts())
	if err == nil {
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "Dateizugriff verweigert") {
		t.Fatalf("err %q", err)
	}
	if got := withoutBackups(r.snapshot(t)); !reflect.DeepEqual(got, before) {
		t.Fatalf("not rolled back: %v", got)
	}
	assertBackupTaken(t, r)
}

// cliDeps wires the real target into the CLI with the given prompt input.
func (r *rig) cliDeps(t *testing.T, input string) (cli.Deps, *bytes.Buffer) {
	t.Helper()
	out := &bytes.Buffer{}
	env := r.env
	env.Out = out
	// Lets the menu (which passes no flags) find the test library.
	env.Getenv = func(k string) string {
		if k == "CLAUDE_USER_DATA_DIR" {
			return filepath.Dir(r.library)
		}
		return ""
	}
	return cli.Deps{
		Targets: []target.Target{New()},
		Prompt: prompt.Prompter{
			In:      bufio.NewReader(strings.NewReader(input)),
			Out:     out,
			MakeRaw: func() (func() error, error) { return func() error { return nil }, nil },
		},
		Env:     env,
		ExePath: filepath.Join(t.TempDir(), "gateway-connect"),
		Cwd:     t.TempDir(),
		Err:     out,
	}, out
}

func (r *rig) flags() []string {
	return []string{"--config-library", r.library, "--manifest", r.manifest, "--backup-dir", r.backups}
}

func TestCancelledHiddenTokenDoesNotWrite(t *testing.T) {
	r := newRig(t)
	for _, input := range []string{"", "\x03"} {
		d, out := r.cliDeps(t, input)
		args := append([]string{"claude-desktop", "setup", "--url", "https://gateway.example"}, r.flags()...)
		if code := cli.Run(context.Background(), args, d); code != 130 {
			t.Fatalf("code %d: %s", code, out)
		}
		if got := r.snapshot(t); len(got) != 0 {
			t.Fatalf("files written: %v", got)
		}
	}
}

func TestSwitchPreservesGatewayCredentialsModelsAndNormalAccountData(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	login := filepath.Join(r.root, "normal-Claude", "auth.json")
	writeJSON(t, login, map[string]any{"session": "synthetic-login-never-change"})
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	g.clear()
	originalProfile := string(readFile(t, r.profile(oldID)))
	originalMeta := string(readFile(t, r.meta()))
	originalLogin := string(readFile(t, login))
	for _, step := range []struct {
		on   bool
		mode string
	}{{false, "1p"}, {true, "3p"}, {false, "1p"}} {
		res, err := r.switchTo(t, step.on, r.opts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Message == "" {
			t.Fatal("no restart hint")
		}
		app := readObject(t, r.app)
		if app["deploymentMode"] != step.mode || !sameValue(app["mcpServers"], map[string]any{"keep": map[string]any{}}) {
			t.Fatalf("app %v", app)
		}
		if string(readFile(t, r.profile(oldID))) != originalProfile || string(readFile(t, r.meta())) != originalMeta ||
			string(readFile(t, login)) != originalLogin {
			t.Fatal("profile, metadata or login changed")
		}
		before := r.snapshot(t)
		if _, err := r.switchTo(t, step.on, r.opts()); err != nil {
			t.Fatal(err)
		}
		if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
			t.Fatal("repeated switch changed files")
		}
	}
	if len(g.reqs()) != 0 {
		t.Fatal("switching contacted the gateway")
	}
}

func TestSwitchUsesItsOwnBackupPrefix(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	res, err := r.switchTo(t, false, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(res.BackupDir), "desktop-gateway-switch-") ||
		!strings.Contains(res.Message, "Normaler Claude-Account") {
		t.Fatalf("result %+v", res)
	}
}

func TestSwitchDryRunDoesNotWriteOrCreateBackups(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	before := r.snapshot(t)
	res, err := r.switchTo(t, false, dryRun(r.opts()))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
	if len(res.Changed) != 1 || res.BackupDir != "" {
		t.Fatalf("result %+v", res)
	}
}

func TestExistingGatewayGetsDomainNameWhenEnabledWithoutSetup(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	config := readObject(t, r.profile(oldID))
	config["inferenceGatewayBaseUrl"] = "https://op.ai-gw.net"
	config["inferenceGatewayApiKey"] = token
	writeJSON(t, r.profile(oldID), config)
	if _, err := r.switchTo(t, true, r.opts()); err != nil {
		t.Fatal(err)
	}
	updated := readObject(t, r.profile(oldID))
	if updated["deploymentDisplayName"] != "op_ai_gw_net" || updated["builtinBrowserEnabled"] != true {
		t.Fatalf("profile %v", updated)
	}
	entries := readObject(t, r.meta())["entries"].([]any)
	if entries[0].(map[string]any)["name"] != "op_ai_gw_net" || entries[1].(map[string]any)["name"] != "Other profile" {
		t.Fatalf("entries %v", entries)
	}
	if readObject(t, r.app)["deploymentMode"] != "3p" {
		t.Fatal("not activated")
	}
}

func TestEnablingWithoutGatewayDoesNotCreateAProfile(t *testing.T) {
	r := newRig(t)
	before := r.snapshot(t)
	if _, err := r.switchTo(t, true, r.opts()); err == nil {
		t.Fatal("want error")
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
}

func TestForcedOrBootstrappedProfileIsNotSilentlyOverridden(t *testing.T) {
	for _, change := range []map[string]any{
		{"deploymentMode": "3p"}, {"bootstrapUrl": "https://org.example/bootstrap"}, {"disableDeploymentModeChooser": true},
	} {
		r := newRig(t)
		r.existing(t, true)
		config := readObject(t, r.profile(oldID))
		for k, v := range change {
			config[k] = v
		}
		writeJSON(t, r.profile(oldID), config)
		before := r.snapshot(t)
		if _, err := r.switchTo(t, false, r.opts()); err == nil {
			t.Fatalf("%v: want error", change)
		}
		if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
			t.Fatalf("%v: files changed", change)
		}
	}
}

func TestSwitchFailureRollsBackProfileRename(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	config := readObject(t, r.profile(oldID))
	config["inferenceGatewayBaseUrl"] = "https://gateway.example"
	writeJSON(t, r.profile(oldID), config)
	before := r.snapshot(t)
	readOnlyDir(t, filepath.Dir(r.app))
	if _, err := r.switchTo(t, true, r.opts()); err == nil {
		t.Fatal("want error")
	}
	if got := withoutBackups(r.snapshot(t)); !reflect.DeepEqual(got, before) {
		t.Fatalf("not rolled back: %v", got)
	}
	assertBackupTaken(t, r)
}

func TestMenuSwitchesToNormalAccountWithoutTokenPrompt(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	// Target 1, action 3 (off), Enter at the closing pause. A token prompt
	// would consume the pause line and fail the switch.
	d, out := r.cliDeps(t, "1\n3\n\n")
	if code := cli.Run(context.Background(), nil, d); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if strings.Contains(out.String(), "Gateway-Token") {
		t.Fatalf("token requested: %s", out)
	}
	if readObject(t, r.app)["deploymentMode"] != "1p" {
		t.Fatal("not switched off")
	}
}

func TestMenuUpdatesGatewayCatalogWithoutSwitchingAccountMode(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	if _, err := r.switchTo(t, false, r.opts()); err != nil {
		t.Fatal(err)
	}
	beforeApp, beforeMeta := string(readFile(t, r.app)), string(readFile(t, r.meta()))
	g.set(data(append(catalogRows(), map[string]any{"id": "claude-extra-model"})...))
	g.clear()
	d, out := r.cliDeps(t, "1\n4\n\n")
	if code := cli.Run(context.Background(), nil, d); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if strings.Contains(out.String(), "Gateway-Token") || strings.Contains(out.String(), token) {
		t.Fatalf("token requested or printed: %s", out)
	}
	if names := modelNames(t, readObject(t, r.profile(r.applied(t)))); !slices.Contains(names, "claude-extra-model") {
		t.Fatalf("models %v", names)
	}
	if string(readFile(t, r.app)) != beforeApp || string(readFile(t, r.meta())) != beforeMeta {
		t.Fatal("account mode or metadata changed")
	}
	for _, q := range g.reqs() {
		if q.header.Get("Authorization") != "Bearer "+token {
			t.Fatalf("auth %q", q.header.Get("Authorization"))
		}
	}
	if got := g.paths(); !reflect.DeepEqual(got, []string{"GET /prefix/anthropic/v1/models", "GET /prefix/v1/models"}) {
		t.Fatalf("requests %v", got)
	}
}

func TestUpdateActionDryRunKeepsAllFiles(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	before := r.snapshot(t)
	g.set(data(append(catalogRows(), map[string]any{"id": "claude-extra-model"})...))
	res, err := r.update(t, dryRun(r.opts()))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
	if len(res.Changed) == 0 || res.BackupDir != "" {
		t.Fatalf("result %+v", res)
	}
}

// activeLibrary writes the reference CLI test's library: an active profile
// selected by a loose appliedId and an inactive one.
func activeLibrary(t *testing.T, root, base string) (library, active, inactive string) {
	t.Helper()
	library = filepath.Join(root, "library")
	writeFile(t, filepath.Join(library, "_meta.json"), `{"appliedId":"active-profile"}`)
	inactive = filepath.Join(library, "inactive-profile.json")
	writeFile(t, inactive, "{\"must\":\"stay untouched\"}\n")
	active = filepath.Join(library, "active-profile.json")
	writeJSON(t, active, map[string]any{
		"inferenceProvider": "gateway", "inferenceCredentialKind": "static",
		"inferenceGatewayBaseUrl": base, "inferenceGatewayApiKey": fakeSecret,
		"inferenceGatewayAuthScheme": "x-api-key", "inferenceModels": []any{}, "modelDiscoveryEnabled": false,
		"otherSetting": map[string]any{"preserved": true},
	})
	return library, active, inactive
}

func discoveryGateway(t *testing.T) *gateway {
	t.Helper()
	g := newGateway(t, data())
	g.routes = map[string]any{
		"/anthropic/v1/models": data(map[string]any{"id": "claude-opus-4-7"},
			map[string]any{"id": aliasA, "original_model_id": "qwen-local", "display_name": "Qwen Local"}),
		"/v1/models": data(map[string]any{
			"id": aliasA, "context_length": 131072, "capabilities": map[string]any{"vision": true},
		}),
	}
	g.url = strings.TrimSuffix(g.url, "/prefix")
	return g
}

func TestCLIUpdatesOnlyActiveProfileAndOnlyUsesDiscoveryGets(t *testing.T) {
	r := newRig(t)
	g := discoveryGateway(t)
	root := filepath.Join(r.root, "claude-sync-cli-test-ü space")
	library, active, inactive := activeLibrary(t, root, g.url)
	manifest := filepath.Join(root, "manifest.json")
	d, out := r.cliDeps(t, "")
	args := []string{
		"claude-desktop", "update", "--config-library", library, "--manifest", manifest,
		"--backup-dir", filepath.Join(root, "backups"),
	}
	if code := cli.Run(context.Background(), args, d); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if strings.Contains(out.String(), fakeSecret) {
		t.Fatal("secret printed")
	}
	updated := readObject(t, active)
	if updated["inferenceGatewayApiKey"] != fakeSecret || updated["modelDiscoveryEnabled"] != true ||
		!sameValue(updated["otherSetting"], map[string]any{"preserved": true}) {
		t.Fatalf("profile %v", updated)
	}
	if got := modelNames(t, updated); !reflect.DeepEqual(got, []string{"claude-opus-4-7", aliasA}) {
		t.Fatalf("models %v", got)
	}
	if string(readFile(t, inactive)) != "{\"must\":\"stay untouched\"}\n" {
		t.Fatal("inactive profile changed")
	}
	manifestRaw := readFile(t, manifest)
	if strings.Contains(string(manifestRaw), fakeSecret) {
		t.Fatal("manifest contains the secret")
	}
	if !strings.Contains(string(manifestRaw), `"context_length": 131072`) {
		t.Fatalf("manifest not enriched: %s", manifestRaw)
	}
	if got := g.paths(); !reflect.DeepEqual(got, []string{"GET /anthropic/v1/models", "GET /v1/models"}) {
		t.Fatalf("requests %v", got)
	}
	for _, q := range g.reqs() {
		if q.header.Get("Authorization") != "" || q.header.Get("X-Api-Key") != fakeSecret {
			t.Fatalf("headers %v", q.header)
		}
	}
}

func TestUpdateWithExplicitDesktopConfigIgnoresLibrary(t *testing.T) {
	r := newRig(t)
	g := discoveryGateway(t)
	_, active, _ := activeLibrary(t, filepath.Join(r.root, "elsewhere"), g.url)
	d, out := r.cliDeps(t, "")
	args := []string{
		"claude-desktop", "update", "--desktop-config", active, "--config-library",
		filepath.Join(r.root, "missing"), "--manifest", r.manifest, "--backup-dir", r.backups,
	}
	if code := cli.Run(context.Background(), args, d); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if got := modelNames(t, readObject(t, active)); !reflect.DeepEqual(got, []string{"claude-opus-4-7", aliasA}) {
		t.Fatalf("models %v", got)
	}
	entries, _ := os.ReadDir(r.backups)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "desktop-gateway-sync-") {
		t.Fatalf("backups %v", entries)
	}
}

func TestUpdateRejectsNonObjectOrBOMSettingsWithoutWriting(t *testing.T) {
	cases := map[string]struct{ profile, meta, want string }{
		"BOM profile":     {"\xef\xbb\xbf{\"inferenceProvider\":\"gateway\"}", `{"appliedId":"active-profile"}`, "Ungültiges JSON"},
		"comment profile": {"// c\n{\"inferenceProvider\":\"gateway\"}", `{"appliedId":"active-profile"}`, "Ungültiges JSON"},
		"array profile":   {`[{"inferenceProvider":"gateway"}]`, `{"appliedId":"active-profile"}`, "kein JSON-Objekt"},
		"BOM metadata":    {`{"inferenceProvider":"gateway"}`, "\xef\xbb\xbf{\"appliedId\":\"active-profile\"}", "Ungültiges JSON"},
		"array metadata":  {`{"inferenceProvider":"gateway"}`, `["active-profile"]`, "appliedId"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			g := newGateway(t, data(catalogRows()...))
			writeFile(t, r.meta(), c.meta)
			writeFile(t, filepath.Join(r.library, "active-profile.json"), c.profile)
			before := r.snapshot(t)
			_, err := r.update(t, r.opts())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
			if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
				t.Fatal("files changed")
			}
			if exists(r.backups) || len(g.reqs()) != 0 {
				t.Fatal("backup written or gateway contacted")
			}
		})
	}
}

func TestSetupAndSwitchRejectNonObjectOrBOMFilesWithoutWriting(t *testing.T) {
	for name, body := range map[string]string{
		"BOM": "\xef\xbb\xbf{\"inferenceProvider\":\"gateway\"}", "array": `[1]`,
	} {
		for _, file := range []string{"profile", "app"} {
			t.Run(name+" "+file, func(t *testing.T) {
				r := newRig(t)
				r.existing(t, true)
				path := r.profile(oldID)
				if file == "app" {
					path = r.app
				}
				writeFile(t, path, body)
				before := r.snapshot(t)
				g := newGateway(t, data(catalogRows()...))
				if _, err := r.setup(t, g.url, r.opts()); err == nil {
					t.Fatal("setup: want error")
				}
				if _, err := r.switchTo(t, false, r.opts()); err == nil {
					t.Fatal("switch: want error")
				}
				if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
					t.Fatal("files changed")
				}
				if len(g.reqs()) != 0 {
					t.Fatal("gateway contacted")
				}
			})
		}
	}
}

func TestUpdateKeepsListWhenAutomaticAliasesDisappear(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	before := r.snapshot(t)
	g.set(data(map[string]any{"id": "claude-sonnet-4-5"}))
	_, err := r.update(t, r.opts())
	if err == nil || !strings.Contains(err.Error(), "Keine automatischen Aliase geliefert") {
		t.Fatalf("err %v", err)
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
}

func TestUpdateReportsRestartOnlyWhenConfigChanged(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	res, err := r.update(t, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changed) != 0 || !strings.Contains(res.Message, "kein Neustart") {
		t.Fatalf("result %+v", res)
	}
	g.set(data(append(catalogRows(), map[string]any{"id": "claude-extra-model"})...))
	res, err = r.update(t, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changed) == 0 || !strings.HasPrefix(filepath.Base(res.BackupDir), "desktop-gateway-sync-") ||
		!strings.Contains(res.Message, "neu starten") {
		t.Fatalf("result %+v", res)
	}
}

func TestOptionsOutsideTheirActionAreRejected(t *testing.T) {
	r := newRig(t)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	before := r.snapshot(t)
	if _, err := r.setup(t, g.url, r.opts("desktop-config", r.profile(oldID))); err == nil ||
		!strings.Contains(err.Error(), "--desktop-config") {
		t.Fatalf("setup with --desktop-config: %v", err)
	}
	for _, on := range []bool{true, false} {
		if _, err := r.switchTo(t, on, r.opts("auth-scheme", "bearer")); err == nil ||
			!strings.Contains(err.Error(), "--auth-scheme") {
			t.Fatalf("switch with --auth-scheme: %v", err)
		}
		if _, err := r.switchTo(t, on, r.opts("desktop-config", r.profile(oldID))); err == nil {
			t.Fatal("switch with --desktop-config accepted")
		}
	}
	if _, err := r.update(t, r.opts("auth-scheme", "bearer")); err == nil ||
		!strings.Contains(err.Error(), "--auth-scheme") {
		t.Fatalf("update with --auth-scheme: %v", err)
	}
	if _, err := r.setupWith(t, g.url, r.opts(), gatewayapi.None, token); err == nil {
		t.Fatal("auth scheme none accepted")
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
}

func TestStatusReflectsLibraryProfileAndMode(t *testing.T) {
	r := newRig(t)
	d := New()
	if st := d.Status(context.Background(), r.env, r.opts()); st != (target.Status{}) {
		t.Fatalf("fresh status %+v", st)
	}
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	want := target.Status{Installed: true, Configured: true, Active: true, Detail: "gateway_127_0_0_1"}
	if st := d.Status(context.Background(), r.env, r.opts()); st != want {
		t.Fatalf("status %+v, want %+v", st, want)
	}
	if _, err := r.switchTo(t, false, r.opts()); err != nil {
		t.Fatal(err)
	}
	want.Active = false
	if st := d.Status(context.Background(), r.env, r.opts()); st != want {
		t.Fatalf("status %+v, want %+v", st, want)
	}
	r.existing(t, false)
	if st := d.Status(context.Background(), r.env, r.opts()); st != (target.Status{Installed: true}) {
		t.Fatalf("non-gateway status %+v", st)
	}
}

func TestSetupRefusesSymlinkedTargetFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	r := newRig(t)
	r.existing(t, true)
	real := filepath.Join(r.root, "real-app.json")
	writeFile(t, real, `{"deploymentMode":"1p"}`)
	if err := os.Remove(r.app); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, r.app); err != nil {
		t.Fatal(err)
	}
	before := r.snapshot(t)
	g := newGateway(t, data(catalogRows()...))
	if _, err := r.setup(t, g.url, r.opts()); err == nil || !strings.Contains(err.Error(), "symbolische") {
		t.Fatalf("err %v", err)
	}
	if got := r.snapshot(t); !reflect.DeepEqual(got, before) {
		t.Fatal("files changed")
	}
}

func TestSwitchLeavesSemanticallyUnchangedFilesByteForByte(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	config := readObject(t, r.profile(oldID))
	config["inferenceGatewayBaseUrl"] = "https://op.ai-gw.net"
	config["deploymentDisplayName"] = "op_ai_gw_net"
	config["builtinBrowserEnabled"] = true
	writeJSON(t, r.profile(oldID), config) // compact, unlike encodeJSON
	meta := readObject(t, r.meta())
	meta["entries"].([]any)[0].(map[string]any)["name"] = "op_ai_gw_net"
	writeJSON(t, r.meta(), meta)
	profileBefore, metaBefore := string(readFile(t, r.profile(oldID))), string(readFile(t, r.meta()))
	res, err := r.switchTo(t, true, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Changed, []string{r.app}) {
		t.Fatalf("changed %v", res.Changed)
	}
	if string(readFile(t, r.profile(oldID))) != profileBefore || string(readFile(t, r.meta())) != metaBefore {
		t.Fatal("unchanged profile or metadata rewritten")
	}
}

func keysOf(t *testing.T, path string) []string {
	t.Helper()
	obj, err := jsonobj.DecodeObject(readFile(t, path))
	if err != nil {
		t.Fatal(err)
	}
	return obj.Keys()
}

func TestSwitchKeepsKeyOrderOfDesktopConfig(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	writeFile(t, r.app, `{"zeta":1,"mcpServers":{"zz":{"command":"x","args":["b","a"]},"aa":{}},`+
		`"deploymentMode":"3p","alpha":true}`)
	if _, err := r.switchTo(t, false, r.opts()); err != nil {
		t.Fatal(err)
	}
	// Byte-identical to the reference's encode_json of the same document.
	want := "{\n  \"zeta\": 1,\n  \"mcpServers\": {\n    \"zz\": {\n      \"command\": \"x\",\n      \"args\": [\n" +
		"        \"b\",\n        \"a\"\n      ]\n    },\n    \"aa\": {}\n  },\n  \"deploymentMode\": \"1p\",\n  \"alpha\": true\n}\n"
	if got := string(readFile(t, r.app)); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	// A config without the key gets it appended.
	writeFile(t, r.app, `{"zeta":1,"mcpServers":{"zz":{},"aa":{}}}`)
	config := readObject(t, r.profile(oldID))
	config["inferenceGatewayBaseUrl"] = "https://gateway.example"
	writeJSON(t, r.profile(oldID), config)
	if _, err := r.switchTo(t, true, r.opts()); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(t, r.app); !reflect.DeepEqual(got, []string{"zeta", "mcpServers", "deploymentMode"}) {
		t.Fatalf("keys %v", got)
	}
	servers, _ := jsonobj.DecodeObject(readFile(t, r.app))
	inner, _ := servers.Get("mcpServers")
	if got := inner.(*jsonobj.Object).Keys(); !reflect.DeepEqual(got, []string{"zz", "aa"}) {
		t.Fatalf("mcpServers order %v", got)
	}
}

func TestSetupKeepsProfileAndModelKeyOrder(t *testing.T) {
	r := newRig(t)
	r.existing(t, true)
	writeFile(t, r.profile(oldID), `{"zCustom":{"z":1,"a":2},"inferenceModels":[{"name":"claude-sonnet-4-5",`+
		`"labelOverride":"My Sonnet","zExtra":1,"aExtra":2}],"inferenceProvider":"gateway"}`)
	g := newGateway(t, data(catalogRows()...))
	r.mustSetup(t, g.url)
	want := []string{
		"zCustom", "inferenceModels", "inferenceProvider", "inferenceCredentialKind", "inferenceGatewayBaseUrl",
		"inferenceGatewayApiKey", "inferenceGatewayAuthScheme", "modelDiscoveryEnabled", "builtinBrowserEnabled",
		"deploymentDisplayName",
	}
	if got := keysOf(t, r.profile(oldID)); !reflect.DeepEqual(got, want) {
		t.Fatalf("profile keys %v", got)
	}
	profile, _ := jsonobj.DecodeObject(readFile(t, r.profile(oldID)))
	custom, _ := profile.Get("zCustom")
	if got := custom.(*jsonobj.Object).Keys(); !reflect.DeepEqual(got, []string{"z", "a"}) {
		t.Fatalf("nested keys %v", got)
	}
	list, _ := profile.Get("inferenceModels")
	models := list.([]any)
	if got := models[0].(*jsonobj.Object).Keys(); !reflect.DeepEqual(got, []string{"name", "labelOverride", "zExtra", "aExtra"}) {
		t.Fatalf("kept model keys %v", got)
	}
	if got := models[1].(*jsonobj.Object).Keys(); !reflect.DeepEqual(got, []string{"name", "labelOverride"}) {
		t.Fatalf("new model keys %v", got)
	}
}

func TestPreflightSetupChecksTheGatewayURL(t *testing.T) {
	p, ok := New().(target.Preflighter)
	if !ok {
		t.Fatal("target does not preflight setup")
	}
	if err := p.PreflightSetup(context.Background(), target.Env{}, "https://gw.example.test/v1", target.Options{}); err != nil {
		t.Fatalf("valid URL: %v", err)
	}
	for _, raw := range []string{"", "ftp://gw.example.test", "http://gw.example.test", "https://gw.example.test/a/../b"} {
		if err := p.PreflightSetup(context.Background(), target.Env{}, raw, target.Options{}); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

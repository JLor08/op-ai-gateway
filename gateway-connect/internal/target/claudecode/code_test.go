// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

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
	"op-ai-gateway-connect/internal/prompt"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type request struct {
	method, path string
	header       http.Header
}

// catalog is the reference's CatalogServer: a loopback fake of the two
// model-catalog endpoints that records every request.
type catalog struct {
	mu             sync.Mutex
	primary, extra any
	status         int
	fail           bool // report any request as a test failure
	requests       []request
	url            string
}

func newCatalog(t *testing.T) *catalog {
	t.Helper()
	c := &catalog{primary: rows(), extra: enrichment(), status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.requests = append(c.requests, request{r.Method, r.URL.Path, r.Header.Clone()})
		allowed := r.Method == http.MethodGet && (r.URL.Path == "/anthropic/v1/models" || r.URL.Path == "/v1/models")
		status, payload := c.status, c.extra
		if c.fail {
			t.Errorf("unexpected gateway request %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/anthropic/v1/models" {
			payload = c.primary
		}
		c.mu.Unlock()
		if !allowed {
			status = http.StatusMethodNotAllowed
		}
		body := []byte(token)
		if status == http.StatusOK {
			body, _ = json.Marshal(map[string]any{"data": payload})
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

func (c *catalog) reqs() []request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

func (c *catalog) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = nil
}

// assertCatalogRequests checks that exactly the two catalog GETs were sent
// with the bearer token.
func assertCatalogRequests(t *testing.T, c *catalog) {
	t.Helper()
	var got []string
	for _, r := range c.reqs() {
		got = append(got, r.method+" "+r.path)
		if r.header.Get("Authorization") != "Bearer "+token || r.header.Get("X-Api-Key") != "" {
			t.Fatalf("auth headers %v", r.header)
		}
	}
	if want := []string{"GET /anthropic/v1/models", "GET /v1/models"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %v want %v", got, want)
	}
}

// rig mirrors the reference's CLIIntegrationTests fixture.
type rig struct {
	root, settings, backups string
	env                     target.Env
	getenv                  map[string]string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	root := filepath.Join(t.TempDir(), "claude-cli-test-ü-")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &rig{
		root: root, settings: filepath.Join(root, "settings.json"), backups: filepath.Join(root, "backups"),
		getenv: map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(root, "isolated-config")},
	}
	r.env = target.Env{
		Home: filepath.Join(root, "home"), GOOS: runtime.GOOS, Out: &bytes.Buffer{}, Now: time.Now,
		Getenv: func(k string) string { return r.getenv[k] },
	}
	return r
}

func (r *rig) opts(kv ...string) target.Options {
	extra := map[string]string{"settings": r.settings, "backup-dir": r.backups}
	for i := 0; i+1 < len(kv); i += 2 {
		extra[kv[i]] = kv[i+1]
	}
	return target.Options{Timeout: 5 * time.Second, Extra: extra}
}

// writeSettings is the reference's write_settings: indent 3, so any rewrite
// is visible as a byte change.
func (r *rig) writeSettings(t *testing.T, url string) []byte {
	t.Helper()
	value := map[string]any{
		"env":         map[string]any{"ANTHROPIC_BASE_URL": url, "ANTHROPIC_AUTH_TOKEN": token, "KEEP": "yes"},
		"permissions": map[string]any{"deny": []any{"Bash(rm *)"}},
	}
	raw, _ := json.MarshalIndent(value, "", "   ")
	raw = append(raw, '\n')
	writeFile(t, r.settings, string(raw))
	return raw
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// tree returns every file below dir with its content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out[rel] = string(readFile(t, p))
		}
		return nil
	})
	return out
}

func noSecret(t *testing.T, text string) {
	t.Helper()
	if strings.Contains(text, token) {
		t.Fatalf("output contains the token: %q", text)
	}
}

// run invokes the real CLI with this target, like the reference's
// run_script; input feeds the prompts.
func (r *rig) run(t *testing.T, input string, args ...string) (int, string) {
	t.Helper()
	out := &bytes.Buffer{}
	env := r.env
	env.Out = out
	d := cli.Deps{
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
	}
	args = append(args, "--settings", r.settings, "--backup-dir", r.backups)
	code := cli.Run(context.Background(), args, d)
	noSecret(t, out.String())
	return code, out.String()
}

func parse(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTargetDescribesItself(t *testing.T) {
	tg := New()
	if tg.ID() != "claude-code" || tg.Title() != "Claude Code (Terminal)" {
		t.Fatalf("%s / %s", tg.ID(), tg.Title())
	}
	for a, want := range map[target.Action]bool{
		target.ActionSetup: true, target.ActionUpdate: true, target.ActionOn: true, target.ActionOff: true,
	} {
		if tg.Supports(a) != want {
			t.Fatalf("Supports(%s) != %v", a, want)
		}
	}
	var names []string
	for _, f := range tg.Flags() {
		names = append(names, f.Name)
		if f.Bool != (f.Name == "from-desktop") {
			t.Fatalf("flag %s Bool=%v", f.Name, f.Bool)
		}
	}
	if want := []string{"settings", "backup-dir", "auth-scheme", "from-desktop", "desktop-config", "config-library"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("flags %v", names)
	}
	if !tg.NeedsCredentials(target.ActionSetup, target.Options{}) ||
		tg.NeedsCredentials(target.ActionSetup, target.Options{Extra: map[string]string{"from-desktop": "true"}}) ||
		tg.NeedsCredentials(target.ActionUpdate, target.Options{}) {
		t.Fatal("NeedsCredentials")
	}
}

func TestUpdaterDryRunReadsOnlyCatalogsAndLeavesFilesUntouched(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	before := r.writeSettings(t, c.url)
	if code, out := r.run(t, "", "claude-code", "update", "--dry-run"); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	assertCatalogRequests(t, c)
	if !bytes.Equal(readFile(t, r.settings), before) || exists(r.backups) {
		t.Fatal("dry run wrote files")
	}
}

func TestUpdaterBacksUpExactBytesThenBecomesAnIdempotentNoop(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	before := r.writeSettings(t, c.url)
	code, out := r.run(t, "", "claude-code", "update")
	if code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if !strings.Contains(out, "Claude Code im Terminal neu starten und /model öffnen.") {
		t.Fatalf("restart hint missing: %s", out)
	}
	assertCatalogRequests(t, c)
	after := readFile(t, r.settings)
	parsed := parse(t, after)
	if !reflect.DeepEqual(parsed["permissions"], map[string]any{"deny": []any{"Bash(rm *)"}}) {
		t.Fatal("permissions lost")
	}
	var models []string
	for _, o := range options(t, parsed) {
		models = append(models, o["model"].(string))
	}
	slices.Sort(models)
	if !reflect.DeepEqual(models, []string{aliasA, aliasB}) {
		t.Fatalf("models %v", models)
	}
	files := tree(t, r.backups)
	found := false
	for name, content := range files {
		found = found || content == string(before)
		if !strings.HasPrefix(name, "cli-gateway-sync-") {
			t.Fatalf("backup %s without sync prefix", name)
		}
	}
	if !found {
		t.Fatalf("backup of the exact bytes missing: %v", files)
	}
	if _, ok := files[filepath.Join(filepath.Dir(firstKey(files)), "state.json")]; !ok {
		t.Fatalf("state.json missing: %v", files)
	}
	fi, _ := os.Stat(r.settings)
	c.clear()
	code, out = r.run(t, "", "claude-code", "update")
	if code != 0 || !strings.Contains(out, "Die CLI-Modellliste ist aktuell.") {
		t.Fatalf("code %d: %s", code, out)
	}
	assertCatalogRequests(t, c)
	fi2, _ := os.Stat(r.settings)
	if !bytes.Equal(readFile(t, r.settings), after) || !fi2.ModTime().Equal(fi.ModTime()) {
		t.Fatal("no-op rewrote settings")
	}
	if !reflect.DeepEqual(tree(t, r.backups), files) {
		t.Fatal("no-op created a backup")
	}
}

func firstKey(m map[string]string) string {
	for k := range m {
		return k
	}
	return ""
}

func TestRemoteErrorOrInvalidPickerNeverReplacesSettings(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	c.status = http.StatusUnauthorized
	before := r.writeSettings(t, c.url)
	if code, out := r.run(t, "", "claude-code", "update"); code == 0 {
		t.Fatalf("401 accepted: %s", out)
	}
	if !bytes.Equal(readFile(t, r.settings), before) {
		t.Fatal("settings replaced after 401")
	}
	c.status = http.StatusOK
	c.clear()
	value := parse(t, r.writeSettings(t, c.url))
	value["modelPicker"] = map[string]any{"options": []any{map[string]any{"model": aliasA}, map[string]any{"model": aliasA}}}
	raw, _ := json.Marshal(value)
	writeFile(t, r.settings, string(raw))
	if code, out := r.run(t, "", "claude-code", "update"); code == 0 {
		t.Fatalf("duplicate picker accepted: %s", out)
	}
	if !bytes.Equal(readFile(t, r.settings), raw) || exists(r.backups) || len(c.reqs()) != 0 {
		t.Fatal("settings replaced, backed up or gateway contacted")
	}
}

// desktopLibrary writes a Desktop profile library with an applied gateway
// profile pointing at url.
func desktopLibrary(t *testing.T, root, url string) string {
	t.Helper()
	library := filepath.Join(root, "Desktop", "configLibrary")
	meta, _ := json.Marshal(map[string]any{"appliedId": profile, "entries": []any{map[string]any{"id": profile, "name": "Gateway"}}})
	writeFile(t, filepath.Join(library, "_meta.json"), string(meta))
	p, _ := json.Marshal(map[string]any{
		"inferenceProvider": "gateway", "inferenceCredentialKind": "static",
		"inferenceGatewayBaseUrl": url, "inferenceGatewayApiKey": token,
		"inferenceGatewayAuthScheme": "bearer", "inferenceModels": []any{
			map[string]any{"name": aliasA, "labelOverride": "My Loaded Model"},
			map[string]any{"name": aliasB, "labelOverride": "My Other Model"},
		},
	})
	writeFile(t, filepath.Join(library, profile+".json"), string(p))
	return library
}

func TestSetupReusesDesktopCredentialsWithoutPromptOrProfileChanges(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, `{"env": {"KEEP": "yes"}, "custom": [1, 2]}`)
	library := desktopLibrary(t, r.root, c.url)
	before := tree(t, library)
	code, out := r.run(t, "", "claude-code", "setup", "--from-desktop", "--config-library", library)
	if code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if strings.Contains(out, "Gateway-Token") || strings.Contains(out, "Gateway-URL") {
		t.Fatalf("prompted: %s", out)
	}
	assertCatalogRequests(t, c)
	result := parse(t, readFile(t, r.settings))
	env := envOf(result)
	if env["ANTHROPIC_AUTH_TOKEN"] != token || env["ANTHROPIC_BASE_URL"] != c.url || env["KEEP"] != "yes" {
		t.Fatalf("env %v", env)
	}
	if !reflect.DeepEqual(result["custom"], []any{1.0, 2.0}) {
		t.Fatal("custom lost")
	}
	var labels []string
	for _, o := range options(t, result) {
		labels = append(labels, o["label"].(string))
	}
	if !reflect.DeepEqual(labels, []string{"My Loaded Model", "My Other Model"}) {
		t.Fatalf("labels %v", labels)
	}
	if !reflect.DeepEqual(tree(t, library), before) {
		t.Fatal("desktop library changed")
	}
	for name := range tree(t, r.backups) {
		if !strings.HasPrefix(name, "cli-gateway-setup-") {
			t.Fatalf("backup %s without setup prefix", name)
		}
	}
}

func TestSetupFromDesktopWithExplicitProfileFile(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	library := desktopLibrary(t, r.root, c.url)
	explicit := filepath.Join(library, profile+".json")
	if code, out := r.run(t, "", "claude-code", "setup", "--from-desktop", "--desktop-config", explicit); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	if envOf(parse(t, readFile(t, r.settings)))["ANTHROPIC_BASE_URL"] != c.url {
		t.Fatal("settings not written")
	}
}

func TestSetupFromDesktopRejectsUnusableProfilesWithoutWriting(t *testing.T) {
	cases := map[string]struct {
		mutate func(p map[string]any)
		want   string
	}{
		"other provider": {func(p map[string]any) { p["inferenceProvider"] = "bedrock" }, "Gateway mit statischem Token"},
		"oauth":          {func(p map[string]any) { p["inferenceCredentialKind"] = "oauth" }, "Gateway mit statischem Token"},
		"no token":       {func(p map[string]any) { delete(p, "inferenceGatewayApiKey") }, "statischer Gateway-Token"},
		"bad token":      {func(p map[string]any) { p["inferenceGatewayApiKey"] = "tök" }, "gültiger statischer Gateway-Token"},
		"bad scheme":     {func(p map[string]any) { p["inferenceGatewayAuthScheme"] = "basic" }, "inferenceGatewayAuthScheme"},
		"bad url":        {func(p map[string]any) { p["inferenceGatewayBaseUrl"] = "https://user:pw@x.example" }, "URL"},
		"bad models":     {func(p map[string]any) { p["inferenceModels"] = "x" }, "inferenceModels"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			g := newCatalog(t)
			library := desktopLibrary(t, r.root, g.url)
			path := filepath.Join(library, profile+".json")
			p := parse(t, readFile(t, path))
			c.mutate(p)
			raw, _ := json.Marshal(p)
			writeFile(t, path, string(raw))
			_, err := New().Setup(context.Background(), r.env, target.Connection{},
				r.opts("from-desktop", "true", "config-library", library))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v want %q", err, c.want)
			}
			noSecret(t, err.Error())
			if exists(r.settings) || exists(r.backups) || len(g.reqs()) != 0 {
				t.Fatal("written or gateway contacted")
			}
		})
	}
}

func TestSettingsMustDifferFromDesktopSources(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	library := desktopLibrary(t, r.root, c.url)
	for _, source := range []string{filepath.Join(library, profile+".json"), filepath.Join(library, "_meta.json")} {
		before := tree(t, library)
		o := r.opts("from-desktop", "true", "config-library", library, "settings", source)
		_, err := New().Setup(context.Background(), r.env, target.Connection{}, o)
		if err == nil || !strings.Contains(err.Error(), "verschiedene Dateien") {
			t.Fatalf("%s: err %v", source, err)
		}
		if !reflect.DeepEqual(tree(t, library), before) || exists(r.backups) || len(c.reqs()) != 0 {
			t.Fatal("written or gateway contacted")
		}
	}
}

func TestSetupWithTypedCredentialsWritesChosenSchemeOnly(t *testing.T) {
	for _, c := range []struct {
		scheme        string
		key, otherKey string
	}{
		{"bearer", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"},
		{"x-api-key", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"},
	} {
		t.Run(c.scheme, func(t *testing.T) {
			r := newRig(t)
			g := newCatalog(t)
			writeFile(t, r.settings, `{"env": {"`+c.otherKey+`": "stale"}}`)
			code, out := r.run(t, token+"\n", "claude-code", "setup", "--url", g.url+"/anthropic/v1",
				"--auth-scheme", c.scheme)
			if code != 0 {
				t.Fatalf("code %d: %s", code, out)
			}
			env := envOf(parse(t, readFile(t, r.settings)))
			if env[c.key] != token || env["ANTHROPIC_BASE_URL"] != g.url {
				t.Fatalf("env %v", env)
			}
			if _, ok := env[c.otherKey]; ok {
				t.Fatal("other key kept")
			}
			for _, req := range g.reqs() {
				if c.scheme == "x-api-key" && (req.header.Get("X-Api-Key") != token || req.header.Get("Authorization") != "") {
					t.Fatalf("headers %v", req.header)
				}
			}
		})
	}
}

func TestSetupReturnsUnauthorizedUnchangedAndWritesNothing(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	c.status = http.StatusForbidden
	_, err := New().Setup(context.Background(), r.env, target.Connection{Root: c.url, Token: token}, r.opts())
	if !errors.Is(err, gatewayapi.ErrUnauthorized) {
		t.Fatalf("err %v", err)
	}
	if exists(r.settings) || exists(r.backups) {
		t.Fatal("written")
	}
	// Through the CLI: re-prompted up to three times, nothing written.
	code, out := r.run(t, "a\nb\nc\n", "claude-code", "setup", "--url", c.url)
	if code != 1 || strings.Count(out, "Token wurde vom Gateway abgelehnt") != 3 {
		t.Fatalf("code %d: %s", code, out)
	}
	if exists(r.settings) || exists(r.backups) {
		t.Fatal("written")
	}
}

func TestSetupRejectsInvalidTypedInputBeforeTheNetwork(t *testing.T) {
	for name, c := range map[string]struct {
		conn target.Connection
		want string
	}{
		"empty token":   {target.Connection{Root: "https://gateway.example", Token: ""}, "leer oder enthält ungültige Zeichen"},
		"control token": {target.Connection{Root: "https://gateway.example", Token: "a\x7fb"}, "leer oder enthält ungültige Zeichen"},
		"non-ascii":     {target.Connection{Root: "https://gateway.example", Token: "tök"}, "ASCII"},
		"scheme":        {target.Connection{Root: "https://gateway.example", Token: token, Scheme: "basic"}, "Authentifizierungsschema"},
		"url":           {target.Connection{Root: "https://user:pw@gateway.example", Token: token}, "Gateway-URL"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			_, err := New().Setup(context.Background(), r.env, c.conn, r.opts())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v want %q", err, c.want)
			}
			if exists(r.settings) || exists(r.backups) {
				t.Fatal("written")
			}
		})
	}
}

func TestUpdateRejectsNonObjectOrBOMSettingsWithoutWriting(t *testing.T) {
	for name, c := range map[string]struct{ content, want string }{
		"BOM":      {"\xef\xbb\xbf{\"env\": {}}", "Ungültiges JSON"},
		"comment":  {"// c\n{\"env\": {}}", "Ungültiges JSON"},
		"trailing": {`{"env": {}} {}`, "Ungültiges JSON"},
		"array":    {`[{"env": {}}]`, "kein JSON-Objekt"},
		"string":   {`"x"`, "kein JSON-Objekt"},
		"NaN":      {`{"a": NaN}`, "Ungültiges JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			g := newCatalog(t)
			writeFile(t, r.settings, c.content)
			for _, run := range []func() error{
				func() error { _, err := New().Update(context.Background(), r.env, r.opts()); return err },
				func() error {
					_, err := New().Setup(context.Background(), r.env, target.Connection{Root: g.url, Token: token}, r.opts())
					return err
				},
				func() error {
					library := desktopLibrary(t, r.root, g.url)
					_, err := New().Setup(context.Background(), r.env, target.Connection{},
						r.opts("from-desktop", "true", "config-library", library))
					return err
				},
			} {
				if err := run(); err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err %v want %q", err, c.want)
				}
				if string(readFile(t, r.settings)) != c.content || exists(r.backups) || len(g.reqs()) != 0 {
					t.Fatal("written, backed up or gateway contacted")
				}
			}
		})
	}
}

func TestUpdateNeedsExactlyOneStoredToken(t *testing.T) {
	for name, env := range map[string]string{
		"none": `{}`,
		"both": `{"ANTHROPIC_BASE_URL": "https://gateway.example", "ANTHROPIC_AUTH_TOKEN": "a", "ANTHROPIC_API_KEY": "b"}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			writeFile(t, r.settings, `{"env": `+env+`}`)
			_, err := New().Update(context.Background(), r.env, r.opts())
			if err == nil || !strings.Contains(err.Error(), "Genau einen Gateway-Token") {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestUpdateUsesStoredAPIKeyScheme(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	writeFile(t, r.settings, `{"env": {"ANTHROPIC_BASE_URL": "`+c.url+`", "ANTHROPIC_API_KEY": "`+token+`"}}`)
	if _, err := New().Update(context.Background(), r.env, r.opts()); err != nil {
		t.Fatal(err)
	}
	for _, req := range c.reqs() {
		if req.header.Get("X-Api-Key") != token || req.header.Get("Authorization") != "" {
			t.Fatalf("headers %v", req.header)
		}
	}
	env := envOf(parse(t, readFile(t, r.settings)))
	if env["ANTHROPIC_API_KEY"] != token {
		t.Fatal("api key lost")
	}
}

func TestUpdateWarnsAboutRestrictionsAndExternalVariables(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	c.extra = "not a list"
	writeFile(t, r.settings, `{"availableModels": ["x"], "env": {"ANTHROPIC_BASE_URL": "`+c.url+`",
		"ANTHROPIC_AUTH_TOKEN": "`+token+`"}}`)
	r.getenv["ANTHROPIC_MODEL"] = "opus"
	res, err := New().Update(context.Background(), r.env, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(res.Warnings, "\n")
	for _, want := range []string{"Optionale Kontext-/Capability-Daten", "Modellbeschränkungen", "Extern gesetzte"} {
		if !strings.Contains(text, want) {
			t.Fatalf("warning %q missing: %v", want, res.Warnings)
		}
	}
}

func TestDefaultBackupDirIsNextToSettings(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	r.writeSettings(t, c.url)
	o := r.opts()
	delete(o.Extra, "backup-dir")
	res, err := New().Update(context.Background(), r.env, o)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(res.BackupDir) != filepath.Join(r.root, "backups") {
		t.Fatalf("backup %s", res.BackupDir)
	}
}

func TestDefaultSettingsFollowClaudeConfigDir(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	dir := filepath.Join(r.root, "config dir")
	r.getenv["CLAUDE_CONFIG_DIR"] = dir
	_, err := New().Setup(context.Background(), r.env, target.Connection{Root: c.url, Token: token},
		target.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "settings.json")) || exists(r.settings) {
		t.Fatal("settings not under CLAUDE_CONFIG_DIR")
	}
}

func TestSetupRefusesSymlinkedSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	r := newRig(t)
	c := newCatalog(t)
	real := filepath.Join(r.root, "real.json")
	writeFile(t, real, `{}`)
	if err := os.Symlink(real, r.settings); err != nil {
		t.Fatal(err)
	}
	_, err := New().Setup(context.Background(), r.env, target.Connection{Root: c.url, Token: token}, r.opts())
	if err == nil || !strings.Contains(err.Error(), "symbolischen Links") {
		t.Fatalf("err %v", err)
	}
	if string(readFile(t, real)) != `{}` || len(c.reqs()) != 0 {
		t.Fatal("written or gateway contacted")
	}
}

func TestOptionsOutsideTheirActionAreRejected(t *testing.T) {
	r := newRig(t)
	for _, c := range []struct {
		action string
		kv     []string
		want   string
	}{
		{"update", []string{"auth-scheme", "bearer"}, "--auth-scheme"},
		{"update", []string{"from-desktop", "true"}, "--from-desktop"},
		{"update", []string{"config-library", "x"}, "--from-desktop"},
		{"update", []string{"desktop-config", "x"}, "--from-desktop"},
		{"setup", []string{"config-library", "x"}, "--from-desktop"},
		{"setup", []string{"desktop-config", "x"}, "--from-desktop"},
	} {
		var err error
		if c.action == "update" {
			_, err = New().Update(context.Background(), r.env, r.opts(c.kv...))
		} else {
			_, err = New().Setup(context.Background(), r.env, target.Connection{Root: "https://g.example", Token: token}, r.opts(c.kv...))
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s %v: err %v", c.action, c.kv, err)
		}
	}
}

func TestDryRunSetupReportsChangesWithoutWriting(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	o := r.opts()
	o.DryRun = true
	res, err := New().Setup(context.Background(), r.env, target.Connection{Root: c.url, Token: token}, o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Changed, []string{r.statePath(), r.settings}) || res.BackupDir != "" || res.Message != "" {
		t.Fatalf("result %+v", res)
	}
	if exists(r.settings) || exists(r.backups) {
		t.Fatal("dry run wrote")
	}
}

func TestStatusReflectsSettings(t *testing.T) {
	r := newRig(t)
	tg := New()
	missing := r.opts("settings", filepath.Join(r.root, "nowhere", "settings.json"))
	if st := tg.Status(context.Background(), r.env, missing); st != (target.Status{}) {
		t.Fatalf("missing dir: %+v", st)
	}
	if st := tg.Status(context.Background(), r.env, r.opts()); !st.Installed || st.Configured || st.Active {
		t.Fatalf("no settings: %+v", st)
	}
	writeFile(t, r.settings, `{"env": {"ANTHROPIC_BASE_URL": "https://ai.example.com/anthropic/v1"}}`)
	st := tg.Status(context.Background(), r.env, r.opts())
	if !st.Installed || !st.Configured || !st.Active || st.Detail == "" {
		t.Fatalf("configured: %+v", st)
	}
	writeFile(t, r.settings, `[1]`)
	if st := tg.Status(context.Background(), r.env, r.opts()); !st.Installed || st.Configured {
		t.Fatalf("broken: %+v", st)
	}
}

func TestSemanticallyUnchangedSettingsAreNotRewritten(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	r.writeSettings(t, c.url)
	if _, err := New().Update(context.Background(), r.env, r.opts()); err != nil {
		t.Fatal(err)
	}
	// Same content, other formatting and key order: no rewrite, no backup.
	var value map[string]any
	if err := json.Unmarshal(readFile(t, r.settings), &value); err != nil {
		t.Fatal(err)
	}
	reformatted, _ := json.MarshalIndent(value, "", "\t")
	writeFile(t, r.settings, string(reformatted))
	backups := tree(t, r.backups)
	res, err := New().Update(context.Background(), r.env, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changed) != 0 || res.Message != "Die CLI-Modellliste ist aktuell." {
		t.Fatalf("result %+v", res)
	}
	if !bytes.Equal(readFile(t, r.settings), reformatted) || !reflect.DeepEqual(tree(t, r.backups), backups) {
		t.Fatal("rewritten or backed up")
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

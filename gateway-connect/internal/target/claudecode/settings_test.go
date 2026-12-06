// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	"encoding/json"
	"op-ai-gateway-connect/internal/claudecat"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	token   = "synthetic-cli-test-token-never-real"
	aliasA  = "anthropic-local-111111111111"
	aliasB  = "anthropic-local-222222222222"
	claude  = "claude-sonnet-4-6"
	profile = "11111111-1111-4111-8111-111111111111"
)

func num(s string) json.Number { return json.Number(s) }

// rows is the reference's rows() fixture.
func rows() []gatewayapi.Row {
	return []gatewayapi.Row{
		{"id": aliasA, "original_model_id": "qwen-local-loaded", "display_name": "Qwen Local Loaded"},
		{"id": aliasB, "original_model_id": "qwen-local", "display_name": "Qwen Local"},
		{"id": "qwen-local-loaded"},
		{"id": "qwen-local"},
	}
}

// enrichment is the reference's enrichment() fixture.
func enrichment() []gatewayapi.Row {
	return []gatewayapi.Row{
		{
			"id": aliasA, "context_length": num("262144"),
			"capabilities": map[string]any{"vision": true, "trained_for_tool_use": true},
		},
		{
			"id": aliasB, "context_length": num("131072"),
			"capabilities": map[string]any{"vision": false, "trained_for_tool_use": true},
		},
	}
}

// obj decodes a JSON object literal.
func obj(t *testing.T, s string) *jsonobj.Object {
	t.Helper()
	o, err := jsonobj.DecodeObject([]byte(s))
	if err != nil {
		t.Fatalf("fixture %q: %v", s, err)
	}
	return o
}

// plain converts a result to Go maps for assertions.
func plain(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := jsonobj.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

type buildArgs struct {
	current       string
	primary, extr []gatewayapi.Row
	scheme        gatewayapi.AuthScheme
	seed          []claudecat.Model
}

func build(t *testing.T, a buildArgs) (map[string]any, error) {
	t.Helper()
	current := "{}"
	if a.current != "" {
		current = a.current
	}
	if a.primary == nil {
		a.primary = rows()
	}
	if a.extr == nil {
		a.extr = enrichment()
	}
	if a.scheme == "" {
		a.scheme = gatewayapi.Bearer
	}
	out, err := BuildSettings(obj(t, current), "https://gateway.example", token, a.scheme, a.primary, a.extr, a.seed)
	if err != nil {
		return nil, err
	}
	return plain(t, out), nil
}

func mustBuild(t *testing.T, a buildArgs) map[string]any {
	t.Helper()
	m, err := build(t, a)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func options(t *testing.T, settings map[string]any) []map[string]any {
	t.Helper()
	picker, _ := settings["modelPicker"].(map[string]any)
	list, _ := picker["options"].([]any)
	out := make([]map[string]any, len(list))
	for i, o := range list {
		out[i], _ = o.(map[string]any)
	}
	return out
}

func byModel(t *testing.T, settings map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, o := range options(t, settings) {
		out[o["model"].(string)] = o
	}
	return out
}

func envOf(settings map[string]any) map[string]any {
	env, _ := settings["env"].(map[string]any)
	return env
}

func TestDefaultPathRespectsConfigDirectoryWithoutAddingDotclaude(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Other User ü")
	env := target.Env{Home: home, Getenv: func(string) string { return "" }}
	if got, want := DefaultSettingsPath(env), filepath.Join(home, ".claude", "settings.json"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	custom := filepath.Join(home, "Custom Claude")
	env.Getenv = func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return custom
		}
		return ""
	}
	if got, want := DefaultSettingsPath(env), filepath.Join(custom, "settings.json"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	env.Getenv = func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return "~/cfg"
		}
		return ""
	}
	if got, want := DefaultSettingsPath(env), filepath.Join(home, "cfg", "settings.json"); got != want {
		t.Fatalf("tilde: got %q want %q", got, want)
	}
}

func TestPreservesUnrelatedSettingsOptionMetadataAndInputs(t *testing.T) {
	current := obj(t, `{"permissions": {"deny": ["Bash(rm *)"]}, "env": {"KEEP_ME": "yes"},
		"model": "`+aliasA+`", "modelPicker": {"future": {"keep": 7}, "options": [
		{"model": "`+aliasA+`", "label": "My Local Loaded", "description": "stale", "custom": {"keep": [1, 2]}}]}}`)
	before, _ := jsonobj.Encode(current)
	primary, extra := rows(), enrichment()
	out, err := BuildSettings(current, "https://gateway.example", token, gatewayapi.Bearer, primary, extra, nil)
	if err != nil {
		t.Fatal(err)
	}
	result := plain(t, out)
	if !reflect.DeepEqual(result["permissions"], map[string]any{"deny": []any{"Bash(rm *)"}}) {
		t.Fatalf("permissions %v", result["permissions"])
	}
	if envOf(result)["KEEP_ME"] != "yes" {
		t.Fatal("KEEP_ME lost")
	}
	if !reflect.DeepEqual(result["modelPicker"].(map[string]any)["future"], map[string]any{"keep": 7.0}) {
		t.Fatal("future lost")
	}
	option := options(t, result)[0]
	if option["label"] != "My Local Loaded" {
		t.Fatalf("label %v", option["label"])
	}
	if !reflect.DeepEqual(option["custom"], map[string]any{"keep": []any{1.0, 2.0}}) {
		t.Fatalf("custom %v", option["custom"])
	}
	if option["description"] == "stale" {
		t.Fatal("stale description kept")
	}
	after, _ := jsonobj.Encode(current)
	if string(before) != string(after) || !reflect.DeepEqual(primary, rows()) || !reflect.DeepEqual(extra, enrichment()) {
		t.Fatal("inputs mutated")
	}
}

func TestDescriptionsUseExactAliasMetadataAndOnlyTrueFlags(t *testing.T) {
	extra := append(enrichment(), gatewayapi.Row{
		"id": "qwen-local-loaded", "context_length": num("999"),
		"capabilities": map[string]any{"vision": false},
	})
	extra[0]["description"] = "Ignore remote description"
	result := byModel(t, mustBuild(t, buildArgs{extr: extra}))
	description := result[aliasA]["description"].(string)
	if !strings.Contains(regexp.MustCompile(`[.,\s]`).ReplaceAllString(description, ""), "262144") {
		t.Fatalf("context missing: %q", description)
	}
	for _, want := range []string{"Vision", "Tools"} {
		if !strings.Contains(description, want) {
			t.Fatalf("%q missing in %q", want, description)
		}
	}
	if strings.Contains(description, "999") || strings.Contains(description, "Ignore remote") {
		t.Fatalf("wrong metadata used: %q", description)
	}
	if strings.Contains(result[aliasB]["description"].(string), "Vision") {
		t.Fatal("false capability claimed")
	}
	if utf8.RuneCountInString(description) > 100 {
		t.Fatal("description too long")
	}
}

func TestDescriptionAddsReasoningLabel(t *testing.T) {
	reasoning := map[string]any{"levels": []any{"off", "low", "high", "xhigh"}, "default": "high"}
	extra := []gatewayapi.Row{{
		"id": aliasA, "context_length": num("1000000000000"),
		"capabilities": map[string]any{"vision": true, "trained_for_tool_use": true, "image": true, "image_edit": true},
		"reasoning":    reasoning,
	}}
	// 97 characters: the label still fits.
	full := byModel(t, mustBuild(t, buildArgs{primary: rows()[:1], extr: extra}))[aliasA]["description"].(string)
	if full != "1.000.000.000.000 Tokens Kontext · Vision · Tools · Bildgenerierung · Bildbearbeitung · Reasoning" {
		t.Fatalf("got %q", full)
	}
	// Two digit groups more (101 characters): the label is trimmed first.
	extra[0]["context_length"] = num("1000000000000000")
	trimmed := byModel(t, mustBuild(t, buildArgs{primary: rows()[:1], extr: extra}))[aliasA]["description"].(string)
	if trimmed != "1.000.000.000.000.000 Tokens Kontext · Vision · Tools · Bildgenerierung · Bildbearbeitung" {
		t.Fatalf("got %q", trimmed)
	}
	// Without capabilities the label follows the context.
	extra = []gatewayapi.Row{{"id": aliasA, "context_length": num("262144"), "reasoning": reasoning}}
	if got := byModel(t, mustBuild(t, buildArgs{primary: rows()[:1], extr: extra}))[aliasA]["description"]; got != "262.144 Tokens Kontext · Reasoning" {
		t.Fatalf("got %q", got)
	}
	// No or empty reasoning makes no claim.
	for _, r := range []any{nil, map[string]any{"levels": []any{}}, "high"} {
		extra[0]["reasoning"] = r
		if got := byModel(t, mustBuild(t, buildArgs{primary: rows()[:1], extr: extra}))[aliasA]["description"]; got != "262.144 Tokens Kontext" {
			t.Errorf("%v: got %q", r, got)
		}
	}
}

func TestDescriptionIsTrimmedToHundredCharacters(t *testing.T) {
	extra := []gatewayapi.Row{{
		"id": aliasA, "context_length": num("1000000000000000"),
		"capabilities": map[string]any{"vision": true, "trained_for_tool_use": true, "image": true, "image_edit": true},
	}}
	long := byModel(t, mustBuild(t, buildArgs{primary: rows()[:1], extr: extra}))[aliasA]["description"].(string)
	if long != "1.000.000.000.000.000 Tokens Kontext · Vision · Tools · Bildgenerierung · Bildbearbeitung" {
		t.Fatalf("got %q", long)
	}
	extra[0]["context_length"] = num("1" + strings.Repeat("0", 60))
	// Python ints are unbounded: a huge context is kept and the flags are
	// dropped from the end until the text fits.
	trimmed := byModel(t, mustBuild(t, buildArgs{primary: rows()[:1], extr: extra}))[aliasA]
	want := "1" + strings.Repeat(".000", 20) + " Tokens Kontext"
	if d := trimmed["description"]; d != want {
		t.Fatalf("got %q want %q", d, want)
	}
}

func TestOriginalAnthropicDescriptionsReplaceGeneratedMetadataOnlyForOriginals(t *testing.T) {
	original := "claude-opus-5-5"
	primary := append(rows(), gatewayapi.Row{"id": original})
	extra := append(enrichment(), gatewayapi.Row{
		"id": original, "context_length": num("1000000"),
		"capabilities": map[string]any{"vision": true, "trained_for_tool_use": true},
	})
	current := `{"modelPicker": {"options": [{"model": "` + original + `", "label": "My Opus",
		"description": "1.000.000 Tokens Kontext · Vision · Tools"}]}}`
	result := byModel(t, mustBuild(t, buildArgs{current: current, primary: primary, extr: extra}))
	if got := result[original]["description"]; got != "Opus 5.5 · Best for everyday, complex tasks · $4/$20 per Mtok" {
		t.Fatalf("original description %q", got)
	}
	if result[original]["label"] != "My Opus" {
		t.Fatal("label lost")
	}
	if got := result[aliasA]["description"]; got != "262.144 Tokens Kontext · Vision · Tools" {
		t.Fatalf("alias description %q", got)
	}
	disguised := []gatewayapi.Row{{"id": original, "original_model_id": "qwen-local", "display_name": "Local"}}
	local := options(t, mustBuild(t, buildArgs{primary: disguised, extr: extra}))[0]
	if got := local["description"]; got != "1.000.000 Tokens Kontext · Vision · Tools" {
		t.Fatalf("disguised description %q", got)
	}
}

func TestUnknownOriginalAnthropicModelDoesNotReceiveInventedDescription(t *testing.T) {
	model := "claude-sonnet-99"
	result := mustBuild(t, buildArgs{
		primary: []gatewayapi.Row{{"id": model}},
		extr: []gatewayapi.Row{{
			"id": model, "context_length": num("1000000"),
			"capabilities": map[string]any{"vision": true},
		}},
	})
	if _, ok := options(t, result)[0]["description"]; ok {
		t.Fatal("invented description")
	}
}

func TestUnknownContextAndNonbooleanCapabilitiesDoNotCreateClaims(t *testing.T) {
	current := `{"modelPicker": {"options": [{"model": "` + aliasA + `", "description": "stale"}]}}`
	for _, context := range []any{nil, num("0"), num("-1"), true, "262144", num("262144.0"), num("2.6e5")} {
		extra := []gatewayapi.Row{{
			"id": aliasA, "context_length": context,
			"capabilities": map[string]any{
				"vision": "true", "trained_for_tool_use": num("1"),
				"image": false, "image_edit": nil,
			},
		}}
		result := mustBuild(t, buildArgs{current: current, primary: rows()[:1], extr: extra})
		if d, ok := options(t, result)[0]["description"]; ok && d != "" {
			t.Fatalf("context %v: description %q", context, d)
		}
	}
}

func TestUsesExactAliasesKeepsLoadedLabelsAndRemovesStaleRows(t *testing.T) {
	result := mustBuild(t, buildArgs{current: `{"modelPicker": {"options": [{"model": "claude-retired"}]}}`})
	opts := options(t, result)
	var models []string
	for _, o := range opts {
		models = append(models, o["model"].(string))
		if _, ok := o["behavesAs"]; ok {
			t.Fatal("behavesAs written")
		}
	}
	slices.Sort(models)
	if !reflect.DeepEqual(models, []string{aliasA, aliasB}) {
		t.Fatalf("models %v", models)
	}
	if !strings.Contains(byModel(t, result)[aliasA]["label"].(string), "Loaded") {
		t.Fatal("Loaded missing")
	}
	if result["modelPicker"].(map[string]any)["replaceBuiltInOptions"] != true {
		t.Fatal("replaceBuiltInOptions not set")
	}
}

func TestConcreteDefaultIsKeptIfOfferedOtherwiseFirstOption(t *testing.T) {
	if got := mustBuild(t, buildArgs{current: `{"model": "` + aliasA + `"}`})["model"]; got != aliasA {
		t.Fatalf("model %v", got)
	}
	result := mustBuild(t, buildArgs{current: `{"model": "sonnet"}`})
	if result["model"] != options(t, result)[0]["model"] {
		t.Fatalf("model %v", result["model"])
	}
	if m := result["model"]; m != aliasA && m != aliasB {
		t.Fatalf("model %v", m)
	}
}

func TestFreshCLISetupPrefersQwen38BestLoadedAlias(t *testing.T) {
	primary := []gatewayapi.Row{
		{"id": aliasA, "original_model_id": "qwen3.6-best-loaded", "display_name": "Qwen 3.6 Best Loaded"},
		{"id": aliasB, "original_model_id": "qwen3.8-best-loaded", "display_name": "Qwen 3.8 Best Loaded"},
	}
	result := mustBuild(t, buildArgs{primary: primary})
	if result["model"] != aliasB || envOf(result)["ANTHROPIC_DEFAULT_MODEL"] != aliasB {
		t.Fatalf("model %v default %v", result["model"], envOf(result)["ANTHROPIC_DEFAULT_MODEL"])
	}
}

func TestAnthropicPickerRowsPrecedeLocalDefaultSelection(t *testing.T) {
	primary := []gatewayapi.Row{
		{"id": claude},
		{"id": aliasA, "original_model_id": "qwen3.8-best-loaded", "display_name": "Qwen 3.8 Best Loaded"},
	}
	result := mustBuild(t, buildArgs{primary: primary})
	if options(t, result)[0]["model"] != claude || result["model"] != aliasA {
		t.Fatalf("first %v model %v", options(t, result)[0]["model"], result["model"])
	}
}

func TestAuthSchemeRemovesTheConflictingCredentialVariable(t *testing.T) {
	for _, c := range []struct {
		scheme              gatewayapi.AuthScheme
		expected, forbidden string
	}{
		{gatewayapi.Bearer, "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"},
		{gatewayapi.XAPIKey, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"},
	} {
		env := envOf(mustBuild(t, buildArgs{
			current: `{"env": {"` + c.forbidden + `": "stale", "KEEP": "value"}}`, scheme: c.scheme,
		}))
		if env[c.expected] != token {
			t.Fatalf("%s: %s missing", c.scheme, c.expected)
		}
		if _, ok := env[c.forbidden]; ok {
			t.Fatalf("%s: %s kept", c.scheme, c.forbidden)
		}
		if env["ANTHROPIC_BASE_URL"] != "https://gateway.example" || env["KEEP"] != "value" {
			t.Fatalf("%s: env %v", c.scheme, env)
		}
	}
}

func TestLocalOnlyCatalogPinsDefaultAndBackgroundModelsToSelectedAlias(t *testing.T) {
	env := envOf(mustBuild(t, buildArgs{current: `{"model": "` + aliasA + `", "env": {"ANTHROPIC_MODEL": "opus",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-unavailable", "ANTHROPIC_SMALL_FAST_MODEL": "claude-unavailable"}}`}))
	if _, ok := env["ANTHROPIC_MODEL"]; ok {
		t.Fatal("ANTHROPIC_MODEL kept")
	}
	if _, ok := env["CLAUDE_CODE_DISABLE_1M_CONTEXT"]; ok {
		t.Fatal("1M flag written")
	}
	for _, key := range []string{
		"ANTHROPIC_DEFAULT_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL", "ANTHROPIC_SMALL_FAST_MODEL",
	} {
		if env[key] != aliasA {
			t.Fatalf("%s = %v", key, env[key])
		}
	}
}

func TestValidPinsSurviveAndFamilyPinPrefersOfferedFamilyModel(t *testing.T) {
	env := envOf(mustBuild(t, buildArgs{
		current: `{"model": "` + aliasA + `", "env": {"ANTHROPIC_DEFAULT_OPUS_MODEL": "` + aliasB + `",
			"ANTHROPIC_SMALL_FAST_MODEL": "` + aliasB + `"}}`,
		primary: append(rows(), gatewayapi.Row{"id": claude}),
	}))
	if env["ANTHROPIC_DEFAULT_OPUS_MODEL"] != aliasB || env["ANTHROPIC_DEFAULT_SONNET_MODEL"] != claude ||
		env["ANTHROPIC_SMALL_FAST_MODEL"] != aliasB {
		t.Fatalf("env %v", env)
	}
}

func TestDesktopSeedKeepsOrderAndLabelsWithoutCopyingDesktopFields(t *testing.T) {
	seed := []claudecat.Model{
		{"name": aliasA, "labelOverride": "My Loaded Model", "maxTokens": num("999")},
		{"name": aliasB, "labelOverride": "My Other Model"},
	}
	before := []claudecat.Model{
		{"name": aliasA, "labelOverride": "My Loaded Model", "maxTokens": num("999")},
		{"name": aliasB, "labelOverride": "My Other Model"},
	}
	opts := options(t, mustBuild(t, buildArgs{seed: seed}))
	var models, labels []string
	for _, o := range opts {
		models = append(models, o["model"].(string))
		labels = append(labels, o["label"].(string))
		if _, ok := o["name"]; ok {
			t.Fatal("name copied")
		}
		if _, ok := o["maxTokens"]; ok {
			t.Fatal("maxTokens copied")
		}
	}
	if !reflect.DeepEqual(models, []string{aliasA, aliasB}) ||
		!reflect.DeepEqual(labels, []string{"My Loaded Model", "My Other Model"}) {
		t.Fatalf("models %v labels %v", models, labels)
	}
	if !reflect.DeepEqual(seed, before) {
		t.Fatal("seed mutated")
	}
}

func TestInvalidOrDuplicateExistingPickerAborts(t *testing.T) {
	for _, picker := range []string{
		`null`, `[]`, `{"options": {}}`, `{"options": [null]}`, `{"options": [{}]}`,
		`{"options": [{"model": ""}]}`, `{"options": [{"model": 123}]}`, `{"options": [{"model": " x"}]}`,
		`{"options": [{"model": "x", "label": 5}]}`,
		`{"options": [{"model": "` + aliasA + `"}, {"model": "` + aliasA + `"}]}`,
	} {
		_, err := build(t, buildArgs{current: `{"modelPicker": ` + picker + `}`})
		if err == nil || !strings.Contains(err.Error(), "modelPicker") && !strings.Contains(err.Error(), "CLI-Modellliste") {
			t.Fatalf("picker %s: err %v", picker, err)
		}
	}
}

func TestOtherProviderModesAreRejectedBeforeReconfiguringAuth(t *testing.T) {
	for _, key := range []string{
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
		"CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
		"CLAUDE_CODE_USE_MANTLE", "CLAUDE_CODE_USE_GATEWAY",
	} {
		for _, value := range []string{"1", "TRUE", "yes", "On"} {
			_, err := build(t, buildArgs{current: `{"env": {"` + key + `": "` + value + `"}}`})
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s=%s: err %v", key, value, err)
			}
		}
	}
	if _, err := build(t, buildArgs{current: `{"env": {"CLAUDE_CODE_USE_BEDROCK": "0"}}`}); err != nil {
		t.Fatalf("disabled flag rejected: %v", err)
	}
}

func TestCustomAuthHeadersCannotOverrideTheConfiguredGatewayToken(t *testing.T) {
	for _, value := range []string{
		"Authorization: Bearer stale", "X-Trace: test\nx-api-key: stale",
		"  aUtHoRiZaTiOn : Bearer stale", "\u00a0Authorization: Bearer stale",
		"X: 1\n\u3000x-api-key\u2003: k",
	} {
		raw, _ := json.Marshal(value)
		_, err := build(t, buildArgs{current: `{"env": {"ANTHROPIC_CUSTOM_HEADERS": ` + string(raw) + `}}`})
		if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_CUSTOM_HEADERS") {
			t.Fatalf("header %q: err %v", value, err)
		}
	}
	result := mustBuild(t, buildArgs{current: `{"env": {"ANTHROPIC_CUSTOM_HEADERS": "X-Trace: test"}}`})
	if envOf(result)["ANTHROPIC_CUSTOM_HEADERS"] != "X-Trace: test" {
		t.Fatal("custom headers lost")
	}
}

func TestEnvMustBeAnObjectOfStrings(t *testing.T) {
	for _, env := range []string{`null`, `[]`, `"x"`, `{"A": 1}`, `{"A": null}`} {
		_, err := build(t, buildArgs{current: `{"env": ` + env + `}`})
		if err == nil || !strings.Contains(err.Error(), "env") {
			t.Fatalf("env %s: err %v", env, err)
		}
	}
}

func TestBuildSettingsValidatesCredentials(t *testing.T) {
	for _, c := range []struct {
		root, token string
		scheme      gatewayapi.AuthScheme
	}{
		{"https://gateway.example", "", gatewayapi.Bearer},
		{"https://gateway.example", " padded", gatewayapi.Bearer},
		{"https://gateway.example", "tök", gatewayapi.Bearer},
		{"https://gateway.example", "a\tb", gatewayapi.Bearer},
		{"https://gateway.example", token, "basic"},
		{"https://gateway.example", token, ""},
		{"ftp://gateway.example", token, gatewayapi.Bearer},
	} {
		if _, err := BuildSettings(obj(t, "{}"), c.root, c.token, c.scheme, rows(), enrichment(), nil); err == nil {
			t.Fatalf("%+v accepted", c)
		} else if strings.Contains(err.Error(), c.token) && c.token != "" {
			t.Fatal("token in error")
		}
	}
}

func TestBuildSettingsNormalisesModelAPIURLToRoot(t *testing.T) {
	out, err := BuildSettings(obj(t, "{}"), "https://gateway.example/anthropic/v1", token, gatewayapi.Bearer,
		rows(), enrichment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := envOf(plain(t, out))["ANTHROPIC_BASE_URL"]; got != "https://gateway.example" {
		t.Fatalf("base %v", got)
	}
}

func TestBuildSettingsPreservesKeyOrder(t *testing.T) {
	current := obj(t, `{"z": 1, "env": {"Z": "1", "ANTHROPIC_DEFAULT_OPUS_MODEL": "gone", "A": "2"},
		"modelPicker": {"zz": true, "options": [{"custom": 1, "description": "old", "model": "`+aliasA+`", "label": "x"}], "aa": 2},
		"model": "`+aliasA+`", "a": 2}`)
	out, err := BuildSettings(current, "https://gateway.example", token, gatewayapi.Bearer, rows(), enrichment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := out.Keys(), []string{"z", "env", "modelPicker", "model", "a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("top keys %v want %v", got, want)
	}
	env, _ := out.Get("env")
	if got, want := env.(*jsonobj.Object).Keys(), []string{
		"Z", "ANTHROPIC_DEFAULT_OPUS_MODEL", "A", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_DEFAULT_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_DEFAULT_FABLE_MODEL", "ANTHROPIC_SMALL_FAST_MODEL",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("env keys %v want %v", got, want)
	}
	pv, _ := out.Get("modelPicker")
	picker := pv.(*jsonobj.Object)
	if got, want := picker.Keys(), []string{"zz", "options", "aa", "replaceBuiltInOptions"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("picker keys %v want %v", got, want)
	}
	ov, _ := picker.Get("options")
	keys := map[string][]string{}
	for _, o := range ov.([]any) {
		model, _ := o.(*jsonobj.Object).Get("model")
		keys[model.(string)] = o.(*jsonobj.Object).Keys()
	}
	if got, want := keys[aliasA], []string{"custom", "description", "model", "label"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kept option keys %v want %v", got, want)
	}
	if got, want := keys[aliasB], []string{"model", "label", "description"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("new option keys %v want %v", got, want)
	}
	fresh, err := BuildSettings(obj(t, "{}"), "https://gateway.example", token, gatewayapi.Bearer, rows(), enrichment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fresh.Keys(), []string{"env", "model", "modelPicker"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh keys %v want %v", got, want)
	}
}

func TestDescriptionsAreTheReferenceTexts(t *testing.T) {
	if len(anthropicDescriptions) != 14 {
		t.Fatalf("%d descriptions", len(anthropicDescriptions))
	}
	if got := anthropicDescriptions["claude-haiku-5-5"]; got != "Fastest for quick answers" {
		t.Fatalf("haiku 5.5 %q", got)
	}
	if got := anthropicDescriptions["claude-fable-5-1"]; got != "Fable 5.1 · Most capable for your hardest and longest-running tasks · $10/$50 per Mtok" {
		t.Fatalf("fable 5.1 %q", got)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	"encoding/json"
	"math/big"
	"op-ai-gateway-connect/internal/claudecat"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// userError is a user-facing (German) failure; the type avoids ST1005 on
// capitalised errors.New messages.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func fail(msg string) error { return &userError{msg} }

const (
	msgEnv            = "env in den CLI-Einstellungen muss ein Objekt mit Textwerten sein."
	msgPicker         = "modelPicker muss ein Objekt mit einer options-Liste sein."
	msgPickerEntries  = "Die vorhandene CLI-Modellliste enthält ungültige oder doppelte Einträge."
	msgNotObject      = "Die CLI-Einstellungen müssen ein JSON-Objekt sein."
	msgSecret         = "Ein gültiger statischer Gateway-Token fehlt."
	msgUnknownScheme  = "Unbekanntes Gateway-Authentifizierungsschema; erwartet bearer oder x-api-key."
	msgCustomHeaders  = "ANTHROPIC_CUSTOM_HEADERS enthält einen eigenen Auth-Header. Vor der Gateway-Einrichtung prüfen."
	descriptionMaxLen = 100
	bestLoadedTarget  = "qwen3.8-best-loaded"
)

// pySpace is Python's Unicode \s (str.isspace); Go's \s is ASCII only.
const pySpace = `[\t\n\v\f\r\x1c-\x1f\x85\p{Z}]`

// customAuthHeader finds an auth header line in ANTHROPIC_CUSTOM_HEADERS.
var customAuthHeader = regexp.MustCompile(`(?im)^` + pySpace + `*(?:authorization|x-api-key)` + pySpace + `*:`)

// familyPin is one ANTHROPIC_DEFAULT_<FAMILY>_MODEL key and the pattern
// matching that family as a delimited word of a lowercased model name.
type familyPin struct {
	key string
	re  *regexp.Regexp
}

var familyPins = func() []familyPin {
	var out []familyPin
	for _, family := range []string{"OPUS", "SONNET", "HAIKU", "FABLE"} {
		out = append(out, familyPin{
			"ANTHROPIC_DEFAULT_" + family + "_MODEL",
			regexp.MustCompile(`(?:^|[-_.])` + strings.ToLower(family) + `(?:$|[-_.])`),
		})
	}
	return out
}()

func getenv(env target.Env, key string) string {
	if env.Getenv == nil {
		return ""
	}
	return env.Getenv(key)
}

// expandUser replaces a leading "~" with the user's home directory.
func expandUser(env target.Env, p string) string {
	if p == "~" {
		return env.Home
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(env.Home, rest)
	}
	if rest, ok := strings.CutPrefix(p, `~\`); ok && env.GOOS == "windows" {
		return filepath.Join(env.Home, rest)
	}
	return p
}

// DefaultSettingsPath is Claude Code's user settings file: settings.json in
// $CLAUDE_CONFIG_DIR when set, else ~/.claude/settings.json.
func DefaultSettingsPath(env target.Env) string {
	if dir := getenv(env, "CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(expandUser(env, dir), "settings.json")
	}
	return filepath.Join(env.Home, ".claude", "settings.json")
}

// get returns obj[key], nil when absent.
func get(obj *jsonobj.Object, key string) any {
	v, _ := obj.Get(key)
	return v
}

// validateSecret accepts a static token of printable ASCII without
// surrounding whitespace.
func validateSecret(secret string) error {
	if strings.TrimSpace(secret) == "" || secret != strings.TrimSpace(secret) {
		return fail(msgSecret)
	}
	for _, r := range secret {
		if r < 32 || r > 126 {
			return fail(msgSecret)
		}
	}
	return nil
}

func validScheme(s gatewayapi.AuthScheme) bool {
	return s == gatewayapi.Bearer || s == gatewayapi.XAPIKey
}

// settingsEnv returns the settings' env object (empty when absent) after
// rejecting another enabled provider and custom auth headers.
func settingsEnv(current *jsonobj.Object) (*jsonobj.Object, error) {
	v, ok := current.Get("env")
	if !ok {
		return &jsonobj.Object{}, nil
	}
	env, ok := v.(*jsonobj.Object)
	if !ok {
		return nil, fail(msgEnv)
	}
	for _, k := range env.Keys() {
		if _, isString := get(env, k).(string); !isString {
			return nil, fail(msgEnv)
		}
	}
	for _, key := range providerFlags {
		value, _ := get(env, key).(string)
		switch strings.ToLower(value) {
		case "1", "true", "yes", "on":
			return nil, fail("Ein anderer CLI-Provider ist aktiviert: " + key + ". Vor der Gateway-Einrichtung prüfen.")
		}
	}
	if headers, _ := get(env, "ANTHROPIC_CUSTOM_HEADERS").(string); customAuthHeader.MatchString(headers) {
		return nil, fail(msgCustomHeaders)
	}
	return env, nil
}

// pickerIndex validates modelPicker.options and returns the option models
// in order together with the options by model.
func pickerIndex(current *jsonobj.Object) ([]string, map[string]*jsonobj.Object, error) {
	indexed := map[string]*jsonobj.Object{}
	v, ok := current.Get("modelPicker")
	if !ok {
		return nil, indexed, nil
	}
	picker, ok := v.(*jsonobj.Object)
	if !ok {
		return nil, nil, fail(msgPicker)
	}
	list, ok := get(picker, "options").([]any)
	if !ok {
		return nil, nil, fail(msgPicker)
	}
	names := make([]string, 0, len(list))
	for _, e := range list {
		option, ok := e.(*jsonobj.Object)
		if !ok {
			return nil, nil, fail(msgPickerEntries)
		}
		name, ok := get(option, "model").(string)
		_, dup := indexed[name]
		label, hasLabel := option.Get("label")
		_, labelIsString := label.(string)
		if !ok || strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) || dup || hasLabel && !labelIsString {
			return nil, nil, fail(msgPickerEntries)
		}
		indexed[name] = option
		names = append(names, name)
	}
	return names, indexed, nil
}

// lookup returns meta[key] when the key is present (even null), else row[key].
func lookup(meta, row gatewayapi.Row, key string) any {
	if v, ok := meta[key]; ok {
		return v
	}
	return row[key]
}

var digitsOnly = regexp.MustCompile(`^[0-9]+$`)

// positiveInt returns v as decimal digits when it is a JSON integer literal
// greater than zero (Python: type(v) is int and v > 0; unbounded).
func positiveInt(v any) (string, bool) {
	n, ok := v.(json.Number)
	if !ok || !digitsOnly.MatchString(n.String()) {
		return "", false
	}
	i, ok := new(big.Int).SetString(n.String(), 10)
	if !ok || i.Sign() <= 0 {
		return "", false
	}
	return i.String(), true
}

// groupThousands formats decimal digits with "." as thousands separator.
func groupThousands(digits string) string {
	var b strings.Builder
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// descriptionFor is the /model description of a picker row: the bundled
// original text for an Anthropic original, else generated context and
// capability hints. Missing or malformed metadata makes no claim.
func descriptionFor(row gatewayapi.Row, extra map[string]gatewayapi.Row) string {
	id, _ := row["id"].(string)
	original, _ := row["original_model_id"].(string)
	if original == "" && strings.HasPrefix(id, "claude-") {
		return anthropicDescriptions[id]
	}
	meta, ok := extra[id]
	if !ok {
		meta = extra[original]
	}
	var parts []string
	if digits, ok := positiveInt(lookup(meta, row, "context_length")); ok {
		parts = append(parts, groupThousands(digits)+" Tokens Kontext")
	}
	if caps, ok := lookup(meta, row, "capabilities").(map[string]any); ok {
		for _, c := range capabilityLabels {
			if caps[c.key] == true {
				parts = append(parts, c.label)
			}
		}
	}
	for len(parts) > 0 && utf8.RuneCountInString(strings.Join(parts, " · ")) > descriptionMaxLen {
		parts = parts[:len(parts)-1]
	}
	return strings.Join(parts, " · ")
}

// BuildSettings returns the Claude Code user settings with the gateway as
// provider and /model listing the offered models (port of the reference's
// build_cli_settings). current is not modified; its key order is kept and
// new keys are appended. seed are Desktop inferenceModels whose labels and
// order are carried over for models not yet in the picker.
func BuildSettings(current *jsonobj.Object, root, token string, scheme gatewayapi.AuthScheme,
	rows, enrichment []gatewayapi.Row, seed []claudecat.Model,
) (*jsonobj.Object, error) {
	if current == nil {
		return nil, fail(msgNotObject)
	}
	root, err := gwurl.ClaudeRoot(root)
	if err != nil {
		return nil, err
	}
	if err := validateSecret(token); err != nil {
		return nil, err
	}
	if !validScheme(scheme) {
		return nil, fail(msgUnknownScheme)
	}
	currentEnv, err := settingsEnv(current)
	if err != nil {
		return nil, err
	}
	env := jsonobj.DeepCopy(currentEnv).(*jsonobj.Object)
	names, old, err := pickerIndex(current)
	if err != nil {
		return nil, err
	}
	primary, err := claudecat.IndexRows(rows)
	if err != nil {
		return nil, err
	}
	extra, err := claudecat.IndexRows(enrichment)
	if err != nil {
		return nil, err
	}
	existing := make([]claudecat.Model, 0, len(names)+len(seed))
	for _, name := range names {
		m := claudecat.Model{"name": name}
		if label, _ := get(old[name], "label").(string); label != "" {
			m["labelOverride"] = label
		}
		existing = append(existing, m)
	}
	for _, entry := range seed {
		// BuildModels copies the entries it keeps; seed stays untouched.
		if name, _ := entry["name"].(string); old[name] == nil {
			existing = append(existing, entry)
		}
	}
	models, _, err := claudecat.BuildModels(rows, existing)
	if err != nil {
		return nil, err
	}

	options := make([]any, 0, len(models))
	offered := map[string]bool{}
	for _, m := range models {
		name := m["name"].(string)
		option := &jsonobj.Object{}
		if o := old[name]; o != nil {
			option = jsonobj.DeepCopy(o).(*jsonobj.Object)
		}
		label, _ := m["labelOverride"].(string)
		if label == "" {
			label = name
		}
		option.Set("model", name)
		option.Set("label", label)
		if description := descriptionFor(primary[name], extra); description != "" {
			option.Set("description", description)
		} else {
			option.Delete("description")
		}
		options = append(options, option)
		offered[name] = true
	}
	selected, _ := get(current, "model").(string)
	if !offered[selected] {
		selected = models[0]["name"].(string)
		for _, m := range models {
			name := m["name"].(string)
			if orig, _ := primary[name]["original_model_id"].(string); orig == bestLoadedTarget {
				selected = name
				break
			}
		}
	}

	env.Set("ANTHROPIC_BASE_URL", root)
	chosen, other := "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"
	if scheme == gatewayapi.XAPIKey {
		chosen, other = other, chosen
	}
	env.Set(chosen, token)
	env.Delete(other)
	// A settings-scoped ANTHROPIC_MODEL would override the explicit default.
	env.Delete("ANTHROPIC_MODEL")
	// Pin /model's Default row to an exact route instead of allowing the CLI
	// to choose a family alias and implicitly append a [1m] variant.
	env.Set("ANTHROPIC_DEFAULT_MODEL", selected)
	// /model retains a Default row. Its family and background choices must
	// route to offered IDs too, including when a token grants only local
	// models.
	for _, f := range familyPins {
		if pinned, _ := get(env, f.key).(string); offered[pinned] {
			continue
		}
		pick := selected
		for _, m := range models {
			if name := m["name"].(string); f.re.MatchString(strings.ToLower(name)) {
				pick = name
				break
			}
		}
		env.Set(f.key, pick)
	}
	if pinned, _ := get(env, "ANTHROPIC_SMALL_FAST_MODEL").(string); !offered[pinned] {
		env.Set("ANTHROPIC_SMALL_FAST_MODEL", get(env, "ANTHROPIC_DEFAULT_HAIKU_MODEL"))
	}

	updated := jsonobj.DeepCopy(current).(*jsonobj.Object)
	updated.Set("env", env)
	updated.Set("model", selected)
	picker := &jsonobj.Object{}
	if v, ok := current.Get("modelPicker"); ok {
		picker = jsonobj.DeepCopy(v).(*jsonobj.Object)
	}
	picker.Set("options", options)
	picker.Set("replaceBuiltInOptions", true)
	updated.Set("modelPicker", picker)
	return updated, nil
}

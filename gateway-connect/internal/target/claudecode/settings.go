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
	"op-ai-gateway-connect/internal/targetutil"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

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

// DefaultSettingsPath is Claude Code's user settings file: settings.json in
// $CLAUDE_CONFIG_DIR when set, else ~/.claude/settings.json.
func DefaultSettingsPath(env target.Env) string {
	if dir := targetutil.Getenv(env, "CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(targetutil.ExpandUser(env, dir), "settings.json")
	}
	return filepath.Join(env.Home, ".claude", "settings.json")
}

// validateSecret accepts a static token of printable ASCII without
// surrounding whitespace.
func validateSecret(secret string) error {
	if strings.TrimSpace(secret) == "" || secret != strings.TrimSpace(secret) {
		return targetutil.Fail(msgSecret)
	}
	for _, r := range secret {
		if r < 32 || r > 126 {
			return targetutil.Fail(msgSecret)
		}
	}
	return nil
}

func validScheme(s gatewayapi.AuthScheme) bool {
	return s == gatewayapi.Bearer || s == gatewayapi.XAPIKey
}

// envObject returns the settings' env object (nil when absent), which
// must be an object of strings.
func envObject(current *jsonobj.Object) (*jsonobj.Object, error) {
	v, ok := current.Get("env")
	if !ok {
		return nil, nil
	}
	env, ok := v.(*jsonobj.Object)
	if !ok {
		return nil, targetutil.Fail(msgEnv)
	}
	for _, k := range env.Keys() {
		if _, isString := targetutil.Get(env, k).(string); !isString {
			return nil, targetutil.Fail(msgEnv)
		}
	}
	return env, nil
}

// settingsEnv returns the settings' env object (empty when absent) after
// rejecting another enabled provider and custom auth headers.
func settingsEnv(current *jsonobj.Object) (*jsonobj.Object, error) {
	env, err := envObject(current)
	if err != nil {
		return nil, err
	}
	if env == nil {
		return &jsonobj.Object{}, nil
	}
	for _, key := range providerFlags {
		value, _ := targetutil.Get(env, key).(string)
		switch strings.ToLower(value) {
		case "1", "true", "yes", "on":
			return nil, targetutil.Fail("Ein anderer CLI-Provider ist aktiviert: " + key + ". Vor der Gateway-Einrichtung prüfen.")
		}
	}
	if headers, _ := targetutil.Get(env, "ANTHROPIC_CUSTOM_HEADERS").(string); customAuthHeader.MatchString(headers) {
		return nil, targetutil.Fail(msgCustomHeaders)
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
		return nil, nil, targetutil.Fail(msgPicker)
	}
	list, ok := targetutil.Get(picker, "options").([]any)
	if !ok {
		return nil, nil, targetutil.Fail(msgPicker)
	}
	names := make([]string, 0, len(list))
	for _, e := range list {
		option, ok := e.(*jsonobj.Object)
		if !ok {
			return nil, nil, targetutil.Fail(msgPickerEntries)
		}
		name, ok := targetutil.Get(option, "model").(string)
		_, dup := indexed[name]
		label, hasLabel := option.Get("label")
		_, labelIsString := label.(string)
		if !ok || strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) || dup || hasLabel && !labelIsString {
			return nil, nil, targetutil.Fail(msgPickerEntries)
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
	if offersReasoning(lookup(meta, row, "reasoning")) {
		parts = append(parts, reasoningLabel)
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
	root, err := checkBuildInput(current, root, token, scheme)
	if err != nil {
		return nil, err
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
	models, _, err := claudecat.BuildModels(rows, existingPickerModels(names, old, seed))
	if err != nil {
		return nil, err
	}
	options, offered := pickerOptions(models, old, primary, extra)
	selected := selectedModel(current, models, primary, offered)
	setGatewayEnv(env, root, token, scheme, selected)
	pinFamilies(env, models, selected, offered)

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

// checkBuildInput validates the settings object and the gateway
// coordinates and returns the normalised root.
func checkBuildInput(current *jsonobj.Object, root, token string, scheme gatewayapi.AuthScheme) (string, error) {
	if current == nil {
		return "", targetutil.Fail(msgNotObject)
	}
	root, err := gwurl.ClaudeRoot(root)
	if err != nil {
		return "", err
	}
	if err := validateSecret(token); err != nil {
		return "", err
	}
	if !validScheme(scheme) {
		return "", targetutil.Fail(msgUnknownScheme)
	}
	return root, nil
}

// existingPickerModels turns the current picker entries, then the seed
// entries not yet in the picker, into BuildModels' existing list.
func existingPickerModels(names []string, old map[string]*jsonobj.Object, seed []claudecat.Model) []claudecat.Model {
	existing := make([]claudecat.Model, 0, len(names)+len(seed))
	for _, name := range names {
		m := claudecat.Model{"name": name}
		if label, _ := targetutil.Get(old[name], "label").(string); label != "" {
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
	return existing
}

// pickerOptions builds the modelPicker options, keeping the other fields of
// existing options, and the set of offered model names.
func pickerOptions(models []claudecat.Model, old map[string]*jsonobj.Object,
	primary, extra map[string]gatewayapi.Row,
) ([]any, map[string]bool) {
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
	return options, offered
}

// selectedModel keeps the current model when it is still offered, else
// prefers the best-loaded alias, else the first model.
func selectedModel(current *jsonobj.Object, models []claudecat.Model, primary map[string]gatewayapi.Row, offered map[string]bool) string {
	selected, _ := targetutil.Get(current, "model").(string)
	if offered[selected] {
		return selected
	}
	for _, m := range models {
		name := m["name"].(string)
		if orig, _ := primary[name]["original_model_id"].(string); orig == bestLoadedTarget {
			return name
		}
	}
	return models[0]["name"].(string)
}

// setGatewayEnv points env at the gateway with the token under the
// scheme's variable and pins the default model.
func setGatewayEnv(env *jsonobj.Object, root, token string, scheme gatewayapi.AuthScheme, selected string) {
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
}

// pinFamilies routes /model's Default row family and background choices to
// offered IDs too, including when a token grants only local models.
func pinFamilies(env *jsonobj.Object, models []claudecat.Model, selected string, offered map[string]bool) {
	for _, f := range familyPins {
		if pinned, _ := targetutil.Get(env, f.key).(string); offered[pinned] {
			continue
		}
		env.Set(f.key, familyPick(f, models, selected))
	}
	if pinned, _ := targetutil.Get(env, "ANTHROPIC_SMALL_FAST_MODEL").(string); !offered[pinned] {
		env.Set("ANTHROPIC_SMALL_FAST_MODEL", targetutil.Get(env, "ANTHROPIC_DEFAULT_HAIKU_MODEL"))
	}
}

// familyPick returns the first model of the family, else selected.
func familyPick(f familyPin, models []claudecat.Model, selected string) string {
	for _, m := range models {
		if name := m["name"].(string); f.re.MatchString(strings.ToLower(name)) {
			return name
		}
	}
	return selected
}

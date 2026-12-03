// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package claudecat holds the model-catalog logic shared by the Claude
// Desktop and Claude Code targets: which gateway models Claude accepts, how
// they are labelled and ordered, and the credential-free alias manifest.
package claudecat

import (
	"fmt"
	"op-ai-gateway-connect/internal/gatewayapi"
	"regexp"
	"slices"
	"strings"
)

// Model is one inferenceModels entry of a Claude Desktop profile. Unknown
// fields are carried through untouched.
type Model = map[string]any

// AliasPrefix marks gateway-generated Claude alias IDs.
const AliasPrefix = "anthropic-local-"

const aliasHint = "Lokale Modelle fehlen in der Auswahl; automatische Claude-Aliase für diesen Token " +
	"am Gateway aktivieren, anschließend den Updater erneut ausführen."

// Observed in Claude Desktop 2.37337.1. Labels are deliberately not filtered.
var blockedIDs = regexp.MustCompile(`(?i)ark-code|astron|command-r|deepseek|doubao|gemini|gemma|glm|gpt|grok|hermes|hy3|` +
	`kimi|lfm|\bling\b|llama|longcat|mimo|minimax|mistral|mixtral|moonshot|nemotron|` +
	`openai|phi-|qianfan|qwen|tc-code|\bunic\b|yi-|stepfun|step-3|seed-|bytedance|` +
	`hunyuan|granite|amazon\.nova|nova-|devstral|ministral|ernie|codex|arcee|trinity|` +
	`abab|phi\d|\bk2\.|\bm2\.|jamba|arctic|solar|mercury|zamba|kat-coder|\bds-|dpsk`)

var anthropicMarkers = regexp.MustCompile(`(?i)claude|anthropic|sonnet|opus|haiku|fable|mythos`)

// userError is a user-facing (German) failure.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func fail(msg string) error { return &userError{msg} }

const (
	errInvalidDisplayName  = "Ein Modell-Anzeigename ist ungültig."
	errInvalidCapabilities = "Ungültige capabilities im Modellkatalog."
	gptOSS                 = "GPT-OSS"
	gptOSSPlaceholder      = "GPT_OSS"
)

// IndexRows validates rows (string, trimmed, non-empty, unique ids) and
// indexes them by id.
func IndexRows(rows []gatewayapi.Row) (map[string]gatewayapi.Row, error) {
	indexed := make(map[string]gatewayapi.Row, len(rows))
	for _, row := range rows {
		id, ok := row["id"].(string)
		if !ok || strings.TrimSpace(id) == "" || id != strings.TrimSpace(id) {
			return nil, fail("Die Modellliste enthält eine ungültige Modell-ID.")
		}
		if _, dup := indexed[id]; dup {
			return nil, fail("Der Katalog enthält doppelte Modell-IDs; Abgleich abgebrochen.")
		}
		indexed[id] = row
	}
	return indexed, nil
}

// CompatibleID reports whether Claude accepts the id as a model name.
func CompatibleID(id string) bool {
	return anthropicMarkers.MatchString(id) && !blockedIDs.MatchString(id)
}

var (
	reGGUF     = regexp.MustCompile(`(?i)-GGUF`)
	reMTPDash  = regexp.MustCompile(`(?i)-MTP`)
	reQwen     = regexp.MustCompile(`(?i)^qwen(\d+(?:\.\d+)?)`)
	reGPTOSS   = regexp.MustCompile(`(?i)^gpt-oss`)
	reSizeB    = regexp.MustCompile(`(?i)\b(\d+)b\b`)
	reFP8      = regexp.MustCompile(`(?i)\bfp8\b`)
	reMTPWord  = regexp.MustCompile(`(?i)\bmtp\b`)
	reTitled   = regexp.MustCompile(`(?i)\b(best|fast|coder|next|loaded)\b`)
	reQuantFix = regexp.MustCompile(`(?i)-Fix$`)
	reQuantUD  = regexp.MustCompile(`(?i)^UD-`)
	reQuantKXL = regexp.MustCompile(`(?i)^(Q\d+)_K_XL$`)
	reLoaded   = regexp.MustCompile(`(?i)\bloaded\b`)
	// RE2 has no lookaround: delimit by start/end or a non-alphanumeric.
	reTargetMTP = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])mtp(?:$|[^A-Za-z0-9])`)
)

func title(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// ShortName shortens a technical local model name without altering routing.
func ShortName(name string, preserveMTP bool) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	base, quant, hasQuant := strings.Cut(name, ":")
	base = reGGUF.ReplaceAllString(base, "")
	if !preserveMTP {
		base = reMTPDash.ReplaceAllString(base, "")
	}
	base = reQwen.ReplaceAllString(base, "Qwen ${1}")
	base = reGPTOSS.ReplaceAllString(base, gptOSS)
	base = strings.ReplaceAll(base, gptOSS, gptOSSPlaceholder)
	base = strings.ReplaceAll(base, "Flash-Next", "Flash_Next")
	base = strings.ReplaceAll(base, "-", " ")
	base = strings.ReplaceAll(base, gptOSSPlaceholder, gptOSS)
	base = strings.ReplaceAll(base, "Flash_Next", "Flash-Next")
	base = reSizeB.ReplaceAllString(base, "${1}B")
	base = reFP8.ReplaceAllString(base, "FP8")
	base = reMTPWord.ReplaceAllString(base, "MTP")
	base = reTitled.ReplaceAllStringFunc(base, title)
	if hasQuant && quant != "" {
		quant = reQuantFix.ReplaceAllString(quant, "")
		quant = reQuantUD.ReplaceAllString(quant, "")
		quant = reQuantKXL.ReplaceAllString(quant, "${1}")
		base += " " + strings.ReplaceAll(quant, "_T", "-T")
	}
	return strings.TrimSpace(base)
}

// ExistingIndex indexes existing models by name, rejecting malformed or
// duplicate entries.
func ExistingIndex(models []Model) (map[string]Model, error) {
	indexed := make(map[string]Model, len(models))
	for _, m := range models {
		name, ok := m["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fail("Die vorhandene Desktop-Modellliste ist ungültig.")
		}
		if _, dup := indexed[name]; dup {
			return nil, fail("Die vorhandene Desktop-Modellliste enthält doppelte IDs.")
		}
		indexed[name] = m
	}
	return indexed, nil
}

// deepCopy copies the JSON-shaped value v.
func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopy(e)
		}
		return out
	default:
		return v
	}
}

// falsy mirrors Python truthiness for decoded JSON values.
func falsy(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case bool:
		return !t
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case fmt.Stringer:
		s := t.String() // json.Number
		return strings.Trim(s, "0.-+eE") == ""
	}
	return false
}

// originalOf returns the alias target of row, "" when absent.
func originalOf(row gatewayapi.Row) string {
	s, _ := row["original_model_id"].(string)
	return s
}

func validTarget(row gatewayapi.Row, id string) bool {
	o, ok := row["original_model_id"].(string)
	return ok && strings.TrimSpace(o) != "" && o == strings.TrimSpace(o) && o != id
}

// BuildModels derives the inferenceModels list from the authoritative
// catalog rows, keeping every setting of models that are still offered.
// Warnings are non-fatal hints for the user.
func BuildModels(rows []gatewayapi.Row, existingModels []Model) ([]Model, []string, error) {
	indexed, err := IndexRows(rows)
	if err != nil {
		return nil, nil, err
	}
	existing, err := ExistingIndex(existingModels)
	if err != nil {
		return nil, nil, err
	}
	targets, err := aliasTargets(rows)
	if err != nil {
		return nil, nil, err
	}
	sel, err := selectModels(rows, targets, existing)
	if err != nil {
		return nil, nil, err
	}
	if len(sel.chosen) == 0 {
		msg := "Keine verwendbaren Claude-Modelle gefunden; bestehende Liste bleibt erhalten."
		if len(rows) > 0 && !sel.anyCompatible {
			msg = "Keine verwendbaren Claude-Modelle gefunden. " + aliasHint
		}
		return nil, nil, fail(msg)
	}
	models, err := sortModels(sel.chosen, indexed)
	if err != nil {
		return nil, nil, err
	}
	return models, buildWarnings(sel.missingAliases, models, existingModels), nil
}

// aliasTargets validates every alias row and collects the original model
// ids the aliases point at.
func aliasTargets(rows []gatewayapi.Row) (map[string]bool, error) {
	targets := map[string]bool{}
	for _, row := range rows {
		id := row["id"].(string)
		_, hasOriginal := row["original_model_id"]
		if !strings.HasPrefix(id, AliasPrefix) && !hasOriginal {
			continue
		}
		if !validTarget(row, id) {
			return nil, fail("Ein Alias hat keine gültige original_model_id. Automatische Gateway-Aliase prüfen.")
		}
		if !CompatibleID(id) {
			return nil, fail("Ein Gateway-Alias wird vom bekannten Claude-Modellfilter abgewiesen.")
		}
		targets[originalOf(row)] = true
	}
	return targets, nil
}

// selection is the unsorted outcome of selectModels.
type selection struct {
	chosen         []Model
	anyCompatible  bool
	missingAliases bool
}

// selectModels picks the Claude-compatible rows that are not themselves
// alias targets, in catalog order.
func selectModels(rows []gatewayapi.Row, targets map[string]bool, existing map[string]Model) (selection, error) {
	var sel selection
	for _, row := range rows {
		id := row["id"].(string)
		compatible := CompatibleID(id)
		sel.anyCompatible = sel.anyCompatible || compatible
		if !compatible && !targets[id] {
			sel.missingAliases = true
		}
		if targets[id] || !compatible {
			continue
		}
		entry, err := modelEntry(row, id, existing)
		if err != nil {
			return selection{}, err
		}
		sel.chosen = append(sel.chosen, entry)
	}
	return sel, nil
}

// modelEntry builds the inferenceModels entry for id, starting from a copy
// of the existing entry so user settings survive.
func modelEntry(row gatewayapi.Row, id string, existing map[string]Model) (Model, error) {
	entry := Model{"name": id}
	if old, ok := existing[id]; ok {
		entry = deepCopy(old).(map[string]any)
	}
	target := originalOf(row)
	if target == "" {
		return entry, nil
	}
	if err := applyAliasLabel(entry, row, target); err != nil {
		return nil, err
	}
	return entry, nil
}

// applyAliasLabel sets the generated short label of an alias entry unless
// the user overrode it, and marks "-loaded" targets.
func applyAliasLabel(entry Model, row gatewayapi.Row, target string) error {
	label := target
	if !falsy(row["display_name"]) {
		s, ok := row["display_name"].(string)
		if !ok {
			return fail(errInvalidDisplayName)
		}
		label = s
	}
	generated := ShortName(label, true)
	if reTargetMTP.MatchString(target) && !reMTPWord.MatchString(generated) {
		generated += " MTP"
	}
	if falsy(entry["labelOverride"]) || entry["labelOverride"] == ShortName(label, false) {
		entry["labelOverride"] = generated
	}
	if !strings.HasSuffix(strings.ToLower(target), "-loaded") {
		return nil
	}
	cur, ok := entry["labelOverride"].(string)
	if !ok {
		return fail(errInvalidDisplayName)
	}
	if !reLoaded.MatchString(cur) {
		entry["labelOverride"] = cur + " Loaded"
	}
	return nil
}

// sortKey orders one chosen model.
type sortKey struct {
	model Model
	local bool
	label string
	name  string
}

// sortModels orders Anthropic originals first, then local aliases by the
// label people see, then by name.
func sortModels(chosen []Model, indexed map[string]gatewayapi.Row) ([]Model, error) {
	items := make([]sortKey, 0, len(chosen))
	for _, m := range chosen {
		name := m["name"].(string)
		label := m["labelOverride"]
		if falsy(label) {
			label = indexed[name]["display_name"]
		}
		if falsy(label) {
			label = name
		}
		s, ok := label.(string)
		if !ok {
			return nil, fail(errInvalidDisplayName)
		}
		items = append(items, sortKey{m, !falsy(indexed[name]["original_model_id"]), strings.ToLower(s), strings.ToLower(name)})
	}
	slices.SortStableFunc(items, compareSortKeys)
	models := make([]Model, len(items))
	for i, it := range items {
		models[i] = it.model
	}
	return models, nil
}

func compareSortKeys(a, b sortKey) int {
	if a.local != b.local {
		if !a.local {
			return -1
		}
		return 1
	}
	if c := strings.Compare(a.label, b.label); c != 0 {
		return c
	}
	return strings.Compare(a.name, b.name)
}

// buildWarnings returns the non-fatal hints: missing aliases and previously
// offered local aliases that are gone.
func buildWarnings(missingAliases bool, models, existingModels []Model) []string {
	var warnings []string
	if missingAliases {
		warnings = append(warnings, aliasHint)
	}
	kept := map[string]bool{}
	for _, m := range models {
		kept[m["name"].(string)] = true
	}
	removed := 0
	for _, m := range existingModels {
		name := m["name"].(string)
		if strings.HasPrefix(name, AliasPrefix) && !kept[name] {
			removed++
		}
	}
	if removed > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d bisherige lokale Aliase werden nicht mehr angeboten. Gateway-URL und Aliasfunktion prüfen.", removed))
	}
	return warnings
}

// BuildManifest builds the credential-free alias manifest. Metadata joins by
// the alias id first, then by the original model id.
func BuildManifest(root string, anthropicRows, openaiRows []gatewayapi.Row, models []Model) (map[string]any, error) {
	primary, err := IndexRows(anthropicRows)
	if err != nil {
		return nil, err
	}
	extra, err := IndexRows(openaiRows)
	if err != nil {
		return nil, err
	}
	records := []map[string]any{}
	for _, m := range models {
		record, err := manifestRecord(m, primary, extra)
		if err != nil {
			return nil, err
		}
		if record != nil {
			records = append(records, record)
		}
	}
	return map[string]any{
		"schema_version": 1, "gateway": root,
		"source": "/anthropic/v1/models", "models": records,
	}, nil
}

// manifestRecord builds the manifest record of one desktop model; nil for
// models that are not aliases.
func manifestRecord(m Model, primary, extra map[string]gatewayapi.Row) (map[string]any, error) {
	name, _ := m["name"].(string)
	row, ok := primary[name]
	if !ok {
		return nil, fail("Ein Desktop-Modell fehlt im Anthropic-Katalog.")
	}
	original := originalOf(row)
	if original == "" {
		return nil, nil
	}
	meta, ok := extra[name]
	if !ok {
		meta = extra[original]
	}
	record := map[string]any{"id": name, "target": original, "context_length": nil}
	if length := pick(meta, row, "context_length"); length != nil {
		n, ok := intOf(length)
		if !ok {
			return nil, fail("Ungültige context_length im Modellkatalog.")
		}
		record["context_length"] = n
	}
	label := m["labelOverride"]
	if falsy(label) {
		label = row["display_name"]
	}
	if falsy(label) {
		label = original
	}
	record["label"] = label
	if caps := pick(meta, row, "capabilities"); caps != nil {
		capMap, err := boolCapabilities(caps)
		if err != nil {
			return nil, err
		}
		record["capabilities"] = deepCopy(capMap)
	}
	return record, nil
}

// boolCapabilities accepts only an object of boolean flags.
func boolCapabilities(caps any) (map[string]any, error) {
	capMap, ok := caps.(map[string]any)
	if !ok {
		return nil, fail(errInvalidCapabilities)
	}
	for _, v := range capMap {
		if _, isBool := v.(bool); !isBool {
			return nil, fail(errInvalidCapabilities)
		}
	}
	return capMap, nil
}

// pick returns meta[key] when the key is present (even null), else row[key].
func pick(meta, row gatewayapi.Row, key string) any {
	if v, ok := meta[key]; ok {
		return v
	}
	return row[key]
}

// intOf accepts only positive integer literals (Python: type(x) is int).
func intOf(v any) (int64, bool) {
	return gatewayapi.Int(gatewayapi.Row{"v": v}, "v")
}

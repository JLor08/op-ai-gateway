// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pricing

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// filterProviders and filterFields mirror scripts/update-model-prices.sh, so
// an admin-loaded LiteLLM list and the embedded snapshot share one shape.
var (
	filterProviders = map[string]bool{"openai": true, "anthropic": true, "gemini": true, "xai": true, "openrouter": true}
	// filterModes are the LiteLLM modes of text models: "responses" covers
	// the Codex and pro families that LiteLLM lists for the Responses API
	// only.
	filterModes  = map[string]bool{"chat": true, "responses": true}
	filterFields = []string{
		"input_cost_per_token", "output_cost_per_token",
		"cache_read_input_token_cost", "cache_creation_input_token_cost",
		"input_cost_per_token_above_200k_tokens", "output_cost_per_token_above_200k_tokens",
	}
)

// maxPricePerToken is the highest per-token price a loaded list may carry:
// 0.01 USD per token (10,000 USD per 1M tokens), well above every text model
// LiteLLM lists. A larger value is a broken or hostile list, not a price.
const maxPricePerToken = 0.01

// maxModelNameLen bounds a model id of a loaded list; LiteLLM ids are far
// shorter, and an id is rendered in the portal and kept in memory per lookup.
const maxModelNameLen = 256

// plausiblePrice reports whether v can be a per-token price: finite, not
// negative and at most maxPricePerToken. The prices drive the enforced vendor
// cost limits, so a negative price would turn spend negative (no limit ever
// trips) and an overflowing one would be dropped as non-finite downstream.
func plausiblePrice(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= maxPricePerToken
}

// ErrNoModels is returned by FilterLiteLLM when no text model of a known
// provider could be read from the input.
var ErrNoModels = errors.New("pricing: no usable models in price list")

// FilterLiteLLM reduces a raw LiteLLM model_prices_and_context_window.json to
// the filtered snapshot shape: chat- and responses-mode models of the providers openai,
// anthropic, gemini, xai and openrouter, with the provider and the numeric
// price fields only. _meta carries an empty source_commit and the current time
// as fetched_at. It returns the filtered JSON and the model count, and
// ErrNoModels when nothing is left.
func FilterLiteLLM(raw []byte) ([]byte, int, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, 0, fmt.Errorf("pricing: parse price list: %w", err)
	}
	models := map[string]map[string]any{}
	for name, rawEntry := range in {
		if name == "sample_spec" || len(name) > maxModelNameLen {
			continue
		}
		if out, ok := filterEntry(rawEntry); ok {
			models[name] = out
		}
	}
	if len(models) == 0 {
		return nil, 0, ErrNoModels
	}
	filtered, err := json.Marshal(map[string]any{
		"_meta": map[string]string{
			"source_commit": "",
			"fetched_at":    time.Now().UTC().Format(time.RFC3339),
		},
		"models": models,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("pricing: encode price list: %w", err)
	}
	return filtered, len(models), nil
}

// filterEntry keeps a chat- or responses-mode entry of a known provider with its numeric
// price fields; a price that is not plausiblePrice is dropped like a
// non-numeric one.
func filterEntry(rawEntry json.RawMessage) (map[string]any, bool) {
	var entry map[string]json.RawMessage
	if json.Unmarshal(rawEntry, &entry) != nil {
		return nil, false
	}
	var mode, provider string
	if json.Unmarshal(entry["mode"], &mode) != nil || !filterModes[mode] {
		return nil, false
	}
	if json.Unmarshal(entry["litellm_provider"], &provider) != nil || !filterProviders[provider] {
		return nil, false
	}
	out := map[string]any{"litellm_provider": provider}
	for _, f := range filterFields {
		var v float64
		if json.Unmarshal(entry[f], &v) == nil && string(entry[f]) != "null" && plausiblePrice(v) {
			out[f] = v
		}
	}
	return out, true
}

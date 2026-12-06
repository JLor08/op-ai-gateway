// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pricing

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const rawLiteLLMSample = `{
  "sample_spec": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": 1},
  "claude-x": {"mode": "chat", "litellm_provider": "anthropic", "max_tokens": 9,
    "input_cost_per_token": 3e-6, "output_cost_per_token": 15e-6,
    "cache_read_input_token_cost": 3e-7, "cache_creation_input_token_cost": 3.75e-6},
  "embed-y": {"mode": "embedding", "litellm_provider": "openai", "input_cost_per_token": 1e-7},
  "other-z": {"mode": "chat", "litellm_provider": "bedrock", "input_cost_per_token": 1e-6, "output_cost_per_token": 1e-6}
}`

func TestFilterLiteLLMKeepsChatModelsOfKnownProviders(t *testing.T) {
	filtered, n, err := FilterLiteLLM([]byte(rawLiteLLMSample))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("model count = %d, want 1", n)
	}
	var f struct {
		Meta   map[string]string         `json:"_meta"`
		Models map[string]map[string]any `json:"models"`
	}
	if err := json.Unmarshal(filtered, &f); err != nil {
		t.Fatal(err)
	}
	e, ok := f.Models["claude-x"]
	if !ok || len(f.Models) != 1 {
		t.Fatalf("models = %v", f.Models)
	}
	if _, has := e["max_tokens"]; has {
		t.Fatal("non-price field kept")
	}
	if len(e) != 5 || e["litellm_provider"] != "anthropic" || e["cache_creation_input_token_cost"] != 3.75e-6 {
		t.Fatalf("entry = %v", e)
	}
	if v, has := f.Meta["source_commit"]; !has || v != "" || f.Meta["fetched_at"] == "" {
		t.Fatalf("_meta = %v", f.Meta)
	}
}

func TestFilterLiteLLMRejectsListWithoutModels(t *testing.T) {
	for _, raw := range []string{`{}`, `{"a":{"mode":"embedding","litellm_provider":"openai"}}`} {
		if _, _, err := FilterLiteLLM([]byte(raw)); !errors.Is(err, ErrNoModels) {
			t.Fatalf("%s: err = %v, want ErrNoModels", raw, err)
		}
	}
	if _, _, err := FilterLiteLLM([]byte(`not json`)); err == nil {
		t.Fatal("malformed input accepted")
	}
}

func TestFromJSONVersionIncludesSource(t *testing.T) {
	filtered, _, err := FilterLiteLLM([]byte(rawLiteLLMSample))
	if err != nil {
		t.Fatal(err)
	}
	a, err := FromJSON(filtered, "url:2026-12-05T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := FromJSON(filtered, "url:2026-12-05T11:00:00Z")
	if a.Version() == b.Version() || a.Version() == Embedded().Version() {
		t.Fatalf("versions not distinct: %q %q %q", a.Version(), b.Version(), Embedded().Version())
	}
	if _, ok := a.Lookup("anthropic", "claude-x", ""); !ok {
		t.Fatal("loaded model not found")
	}
	if a.ModelCount() != 1 {
		t.Fatalf("ModelCount = %d", a.ModelCount())
	}
	withO := a.WithOverrides(map[string]Price{"m": {InputPerToken: 1, OutputPerToken: 1}})
	if withO.Version() == a.Version() || !strings.Contains(withO.Version(), "url:2026-12-05T10:00:00Z") {
		t.Fatalf("override version = %q", withO.Version())
	}
}

func TestFilterLiteLLMKeepsResponsesModeAndDropsNonTextModes(t *testing.T) {
	raw := `{
  "codex-x": {"mode": "responses", "litellm_provider": "openai", "input_cost_per_token": 1.25e-6, "output_cost_per_token": 1e-5},
  "chat-x": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
  "embed-x": {"mode": "embedding", "litellm_provider": "openai", "input_cost_per_token": 1e-7},
  "image-x": {"mode": "image_generation", "litellm_provider": "openai", "input_cost_per_token": 1e-6, "output_cost_per_token": 1e-6}
}`
	filtered, n, err := FilterLiteLLM([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Models map[string]map[string]any `json:"models"`
	}
	if err := json.Unmarshal(filtered, &f); err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(f.Models) != 2 {
		t.Fatalf("models = %v, want codex-x and chat-x", f.Models)
	}
	if e, ok := f.Models["codex-x"]; !ok || e["output_cost_per_token"] != 1e-5 {
		t.Fatalf("responses-mode entry not kept: %v", f.Models)
	}
	for _, dropped := range []string{"embed-x", "image-x"} {
		if _, ok := f.Models[dropped]; ok {
			t.Fatalf("%s kept", dropped)
		}
	}
}

// A price list is admin-loaded but its content comes from a file or a URL the
// admin does not control byte for byte; its prices drive the enforced vendor
// cost limits. A negative, absurdly large or overflowing price is dropped like
// a non-numeric one, so it can neither turn spend negative nor block everyone.
func TestFilterLiteLLMDropsImplausiblePrices(t *testing.T) {
	raw := `{
	  "neg": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": -1, "output_cost_per_token": 2e-6},
	  "huge": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": 1e308, "output_cost_per_token": 0.5},
	  "ok": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": 6e-4, "output_cost_per_token": 0}
	}`
	filtered, n, err := FilterLiteLLM([]byte(raw))
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	var f struct {
		Models map[string]map[string]any `json:"models"`
	}
	if err := json.Unmarshal(filtered, &f); err != nil {
		t.Fatal(err)
	}
	if _, has := f.Models["neg"]["input_cost_per_token"]; has || f.Models["neg"]["output_cost_per_token"] != 2e-6 {
		t.Fatalf("neg = %v", f.Models["neg"])
	}
	if len(f.Models["huge"]) != 1 {
		t.Fatalf("huge kept a price: %v", f.Models["huge"])
	}
	if f.Models["ok"]["input_cost_per_token"] != 6e-4 || f.Models["ok"]["output_cost_per_token"] != 0.0 {
		t.Fatalf("ok = %v", f.Models["ok"])
	}
}

func TestFilterLiteLLMDropsOverlongModelNames(t *testing.T) {
	long := strings.Repeat("m", maxModelNameLen+1)
	raw := `{"` + long + `": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": 1e-6},
	  "short": {"mode": "chat", "litellm_provider": "openai", "input_cost_per_token": 1e-6}}`
	_, n, err := FilterLiteLLM([]byte(raw))
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v, want only the short name kept", n, err)
	}
}

// A list stored before the filter checked prices is sanitised when it is
// built into a table, so an old bad list cannot keep corrupting the limits
// nor break the price browser's JSON (PerMillion(1e308) is +Inf).
func TestFromJSONDropsImplausibleStoredPrices(t *testing.T) {
	stored := `{"_meta":{"source_commit":"","fetched_at":""},"models":{
	  "m": {"litellm_provider":"openai","input_cost_per_token":-1,"output_cost_per_token":2e-6,
	        "cache_read_input_token_cost":1e308},
	  "bad": {"litellm_provider":"openai","input_cost_per_token":-1,"output_cost_per_token":1e308}}}`
	tab, err := FromJSON([]byte(stored), "upload:x")
	if err != nil {
		t.Fatal(err)
	}
	p, ok := tab.Lookup("openai", "m", "")
	if !ok || p.InputPerToken != 0 || p.OutputPerToken != 2e-6 || p.CacheReadPerToken != 0 {
		t.Fatalf("m = %+v ok=%v", p, ok)
	}
	// Both prices implausible: the model counts as unpriced, as a list
	// without a price for it would.
	if p, ok := tab.Lookup("openai", "bad", ""); ok {
		t.Fatalf("bad priced: %+v", p)
	}
}

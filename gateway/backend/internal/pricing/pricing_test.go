// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pricing

import (
	"math"
	"testing"
)

const testSnapshot = `{
  "_meta": {"source_commit": "abc123", "fetched_at": "2026-01-01T00:00:00Z"},
  "models": {
    "claude-sonnet-4-5": {"litellm_provider": "anthropic", "input_cost_per_token": 3e-6, "output_cost_per_token": 15e-6},
    "anthropic/claude-haiku-9": {"litellm_provider": "anthropic", "input_cost_per_token": 1e-6, "output_cost_per_token": 5e-6},
    "claude-opus-4-1": {"litellm_provider": "anthropic", "input_cost_per_token": 15e-6, "output_cost_per_token": 75e-6},
    "zero-model": {"litellm_provider": "gemini", "input_cost_per_token": 0, "output_cost_per_token": 0},
    "gemini/zero-model": {"litellm_provider": "gemini", "input_cost_per_token": 0, "output_cost_per_token": 0},
    "free-in": {"litellm_provider": "gemini", "input_cost_per_token": 0, "output_cost_per_token": 4e-6},
    "gpt-4.1": {"litellm_provider": "openai", "input_cost_per_token": 2e-6, "output_cost_per_token": 8e-6, "cache_read_input_token_cost": 5e-7},
    "openrouter/anthropic/claude-sonnet-4-5": {"litellm_provider": "openrouter", "input_cost_per_token": 3.3e-6, "output_cost_per_token": 16e-6}
  }
}`

func approx(t *testing.T, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func testTable(t *testing.T) *Table {
	t.Helper()
	tb, err := newTable([]byte(testSnapshot))
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func TestCostUSDFourColumns(t *testing.T) {
	p := Price{1e-6, 2e-6, 0.1e-6, 1.25e-6, 0, 0}
	approx(t, p.CostUSD(Tokens{1000, 500, 10000, 2000}), 0.001+0.001+0.001+0.0025)
}

func TestCostUSDMissingCachePricesFallBackToInput(t *testing.T) {
	p := Price{InputPerToken: 2e-6, OutputPerToken: 4e-6}
	approx(t, p.CostUSD(Tokens{Input: 100, Output: 10, CacheRead: 1000, CacheWrite: 500}),
		100*2e-6+10*4e-6+1500*2e-6)
}

func TestCostUSDAbove200kTier(t *testing.T) {
	p := Price{
		InputPerToken: 1e-6, OutputPerToken: 2e-6,
		InputPerTokenAbove200k: 3e-6, OutputPerTokenAbove200k: 6e-6,
	}
	approx(t, p.CostUSD(Tokens{Input: 150000, CacheRead: 30000, CacheWrite: 20001, Output: 100}),
		200001*3e-6+100*6e-6)
	approx(t, p.CostUSD(Tokens{Input: 150000, CacheRead: 30000, CacheWrite: 20000, Output: 100}),
		200000*1e-6+100*2e-6)
	if LongContext(Tokens{Input: 200000}) || !LongContext(Tokens{Input: 200001}) {
		t.Fatal("LongContext threshold wrong")
	}
}

func TestLookupRules(t *testing.T) {
	tb := testTable(t)
	cases := []struct {
		name, vendor, model, prefix string
		want                        float64
		ok                          bool
	}{
		{"exact", "anthropic", "claude-sonnet-4-5", "", 3e-6, true},
		{"provider key", "anthropic", "claude-haiku-9", "", 1e-6, true},
		{"dated openai", "openai", "gpt-4.1-2025-04-14", "", 2e-6, true},
		{"dated anthropic", "anthropic", "claude-opus-4-1-20250805", "", 15e-6, true},
		{"account prefix", "openai", "myprefix-gpt-4.1", "myprefix", 2e-6, true},
		{"account prefix and date", "openai", "myprefix-gpt-4.1-2025-04-14", "myprefix", 2e-6, true},
		{"openrouter", "openrouter", "anthropic/claude-sonnet-4-5", "", 3.3e-6, true},
		{"unknown", "openai", "no-such-model", "", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, ok := tb.Lookup(c.vendor, c.model, c.prefix)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if ok {
				approx(t, p.InputPerToken, c.want)
			}
		})
	}
}

func TestOverridesWin(t *testing.T) {
	tb := testTable(t).WithOverrides(map[string]Price{
		"gpt-4.1":   {InputPerToken: 9e-6, OutputPerToken: 9e-6},
		"brand-new": {InputPerToken: 1e-6, OutputPerToken: 2e-6},
	})
	p, ok := tb.Lookup("openai", "gpt-4.1", "")
	if !ok {
		t.Fatal("gpt-4.1 not found")
	}
	approx(t, p.InputPerToken, 9e-6)
	if _, ok := tb.Lookup("openai", "brand-new", ""); !ok {
		t.Fatal("override-only model not priced")
	}
	// The original table is untouched.
	p, _ = testTable(t).Lookup("openai", "gpt-4.1", "")
	approx(t, p.InputPerToken, 2e-6)
}

func TestParseOverridesRejects(t *testing.T) {
	for _, raw := range []string{
		`{"m": {"input": -1, "output": 1}}`,
		`not json`,
		`{"": {"input": 1, "output": 1}}`,
	} {
		if _, err := ParseOverrides(raw); err == nil {
			t.Errorf("ParseOverrides(%q) = nil error", raw)
		}
	}
	o, err := ParseOverrides(`{"m": {"input": 3, "output": 15, "cache_read": 0.3, "cache_write": 3.75}}`)
	if err != nil {
		t.Fatal(err)
	}
	if o["m"].InputPerToken != 3e-6 {
		t.Fatalf("InputPerToken = %v", o["m"].InputPerToken)
	}
	o2, err := ParseOverrides(FormatOverrides(o))
	if err != nil || o2["m"] != o["m"] {
		t.Fatalf("round trip: %v %v", o2, err)
	}
	if empty, err := ParseOverrides(""); err != nil || len(empty) != 0 {
		t.Fatalf("empty: %v %v", empty, err)
	}
}

func TestVersionChangesWithOverrides(t *testing.T) {
	base := testTable(t)
	a := base.WithOverrides(map[string]Price{"a": {InputPerToken: 1e-6}, "b": {InputPerToken: 2e-6}})
	b := base.WithOverrides(map[string]Price{"b": {InputPerToken: 2e-6}, "a": {InputPerToken: 1e-6}})
	c := base.WithOverrides(map[string]Price{"a": {InputPerToken: 5e-6}})
	if a.Version() != b.Version() {
		t.Fatal("same overrides must give same version")
	}
	if a.Version() == c.Version() || a.Version() == base.Version() {
		t.Fatal("different overrides must change version")
	}
	if base.Version() != "abc123:-" {
		t.Fatalf("base version = %q", base.Version())
	}
	commit, at := base.SnapshotInfo()
	if commit != "abc123" || at != "2026-01-01T00:00:00Z" {
		t.Fatalf("SnapshotInfo = %q %q", commit, at)
	}
}

func TestEmbeddedHasCoreModels(t *testing.T) {
	e := Embedded()
	for _, c := range [][2]string{{"anthropic", "claude-sonnet-4-5"}, {"openai", "gpt-4.1"}} {
		p, ok := e.Lookup(c[0], c[1], "")
		if !ok || p.InputPerToken <= 0 || p.OutputPerToken <= 0 {
			t.Errorf("%s/%s missing or zero: %+v", c[0], c[1], p)
		}
	}
}

func TestLookupSkipsZeroPricedSnapshotEntry(t *testing.T) {
	tb := testTable(t)
	if _, ok := tb.Lookup("google", "zero-model", ""); ok {
		t.Fatal("both-zero snapshot entry must be unpriced")
	}
	p, ok := tb.Lookup("google", "free-in", "")
	if !ok {
		t.Fatal("entry with zero input but non-zero output must be priced")
	}
	approx(t, p.OutputPerToken, 4e-6)
}

func TestParseOverridesRequiresInputAndOutput(t *testing.T) {
	for _, raw := range []string{`{"m": {}}`, `{"m": {"input": 1}}`, `{"m": {"output": 1}}`} {
		if _, err := ParseOverrides(raw); err == nil {
			t.Errorf("ParseOverrides(%q) = nil error", raw)
		}
	}
}

func TestOverrideZeroIsPriced(t *testing.T) {
	o, err := ParseOverrides(`{"zero-model": {"input": 0, "output": 0}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := testTable(t).WithOverrides(o).Lookup("google", "zero-model", ""); !ok {
		t.Fatal("explicit zero override must count as priced")
	}
}

func TestEmbeddedPricesResponsesModeCodexModel(t *testing.T) {
	p, ok := Embedded().Lookup("openai", "gpt-5-codex", "")
	if !ok || p.InputPerToken <= 0 || p.OutputPerToken <= 0 {
		t.Fatalf("gpt-5-codex missing or zero in embedded snapshot: %+v ok=%v", p, ok)
	}
}

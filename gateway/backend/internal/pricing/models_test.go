// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pricing

import (
	"reflect"
	"sort"
	"testing"
)

func TestTableModels(t *testing.T) {
	ids := func(es []ModelEntry) []string {
		out := make([]string, len(es))
		for i, e := range es {
			out[i] = e.ID
		}
		return out
	}
	base := testTable(t)
	want := []string{
		"anthropic/claude-haiku-9", "claude-opus-4-1", "claude-sonnet-4-5", "free-in", "gpt-4.1",
		"openrouter/anthropic/claude-sonnet-4-5",
	}
	if got := ids(base.Models()); !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot models = %v, want %v (zero entries out, sorted)", got, want)
	}

	tb := base.WithOverrides(map[string]Price{
		"gpt-4.1":   {InputPerToken: 9e-6, OutputPerToken: 9e-6},
		"brand-new": {InputPerToken: 1e-6, OutputPerToken: 2e-6},
		"all-zero":  {},
	})
	got := tb.Models()
	if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i].ID < got[j].ID }) {
		t.Fatalf("not sorted: %v", ids(got))
	}
	want = []string{
		"anthropic/claude-haiku-9", "brand-new", "claude-opus-4-1", "claude-sonnet-4-5", "free-in", "gpt-4.1",
		"openrouter/anthropic/claude-sonnet-4-5",
	}
	if !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("models with overrides = %v, want %v", ids(got), want)
	}
	for _, e := range got {
		if e.ID == "gpt-4.1" {
			approx(t, e.Price.InputPerToken, 9e-6) // the override replaced the snapshot entry
		}
	}
}

func overrideTable(t *testing.T, snapshot string, o map[string]Price) *Table {
	t.Helper()
	tb, err := newTable([]byte(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	return tb.WithOverrides(o)
}

func TestLookupOverrideOnPrefixedID(t *testing.T) {
	tb := overrideTable(t, `{"models":{"gemini/gemini-x":{"input_cost_per_token":1e-6,"output_cost_per_token":2e-6}}}`,
		map[string]Price{"gemini/gemini-x": {InputPerToken: 5e-6, OutputPerToken: 6e-6}})
	p, ok := tb.Lookup("google", "gemini-x", "")
	if !ok {
		t.Fatal("no price")
	}
	approx(t, p.InputPerToken, 5e-6)
	approx(t, p.OutputPerToken, 6e-6)
}

func TestLookupExactOverrideWins(t *testing.T) {
	tb := overrideTable(t, `{"models":{"m":{"input_cost_per_token":1e-6,"output_cost_per_token":2e-6}}}`,
		map[string]Price{"m": {InputPerToken: 7e-6, OutputPerToken: 8e-6}})
	p, ok := tb.Lookup("", "m", "")
	if !ok {
		t.Fatal("no price")
	}
	approx(t, p.InputPerToken, 7e-6)
}

// An account's model_prefix is stripped before the override check, so an
// override on the bare model prices "<prefix>-model" requests.
func TestLookupOverrideReachedThroughAccountPrefix(t *testing.T) {
	tb := overrideTable(t, `{"models":{}}`,
		map[string]Price{"model": {InputPerToken: 4e-6, OutputPerToken: 5e-6}})
	p, ok := tb.Lookup("anthropic", "acme-model", "acme")
	if !ok {
		t.Fatal("no price through the stripped account prefix")
	}
	approx(t, p.InputPerToken, 4e-6)
	approx(t, p.OutputPerToken, 5e-6)
	if _, ok := tb.Lookup("anthropic", "acme-model", ""); ok {
		t.Fatal("prefixed name must not match without the account prefix")
	}
}

func TestLookupDatedSnapshotBeatsUndatedOverride(t *testing.T) {
	tb := overrideTable(t, `{"models":{"m-2025-01-01":{"input_cost_per_token":1e-6,"output_cost_per_token":2e-6}}}`,
		map[string]Price{"m": {InputPerToken: 9e-6, OutputPerToken: 9e-6}})
	p, ok := tb.Lookup("", "m-2025-01-01", "")
	if !ok {
		t.Fatal("no price")
	}
	approx(t, p.InputPerToken, 1e-6)
	p, ok = tb.Lookup("", "m-2025-02-02", "")
	if !ok {
		t.Fatal("no price for undated override")
	}
	approx(t, p.InputPerToken, 9e-6)
}

func TestTableEntries(t *testing.T) {
	tb := testTable(t).WithOverrides(map[string]Price{"gpt-4.1": {InputPerToken: 9e-6, OutputPerToken: 9e-6}})
	e := tb.Entries()
	if len(e.List) != 8 {
		t.Fatalf("list has %d entries, want all 8 (0/0 included)", len(e.List))
	}
	if _, ok := e.List["zero-model"]; !ok {
		t.Fatal("0/0 entry missing from List")
	}
	if len(e.Overrides) != 1 {
		t.Fatalf("overrides = %v", e.Overrides)
	}
	approx(t, e.Overrides["gpt-4.1"].InputPerToken, 9e-6)

	delete(e.List, "gpt-4.1")
	e.Overrides["x"] = Price{}
	e2 := tb.Entries()
	if _, ok := e2.List["gpt-4.1"]; !ok || len(e2.Overrides) != 1 {
		t.Fatal("mutating the returned maps changed the table")
	}
}

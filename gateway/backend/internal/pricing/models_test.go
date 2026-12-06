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

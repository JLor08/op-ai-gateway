// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pricing

import (
	"regexp"
	"sort"
	"strings"
)

// dateSuffix matches a trailing -YYYY-MM-DD or -YYYYMMDD model date.
var dateSuffix = regexp.MustCompile(`-(\d{4}-\d{2}-\d{2}|\d{8})$`)

// litellmProvider maps a gateway vendor id to LiteLLM's provider name.
func litellmProvider(vendor string) string {
	switch vendor {
	case "google", "google_native":
		return "gemini"
	default:
		return vendor
	}
}

// Lookup finds the price of model for a vendor account. Order, first hit
// wins: the exact name; "<provider>/<name>"; the same two after stripping
// accountPrefix+"-"; then each of those with a trailing date removed. At
// each candidate an override is checked before the snapshot entry, so an
// override set on a listed id (for example "gemini/gemini-x") also applies to
// the bare name, while a more specific snapshot entry (a dated one) still
// beats an override on the undated name.
func (t *Table) Lookup(vendor, model, accountPrefix string) (Price, bool) {
	provider := litellmProvider(vendor)
	names := []string{model}
	if accountPrefix != "" {
		if s, ok := strings.CutPrefix(model, accountPrefix+"-"); ok && s != "" {
			names = append(names, s)
		}
	}
	var candidates []string
	for _, n := range names {
		candidates = append(candidates, n, provider+"/"+n)
	}
	for _, n := range names {
		if d := dateSuffix.ReplaceAllString(n, ""); d != n {
			candidates = append(candidates, d, provider+"/"+d)
		}
	}
	for _, c := range candidates {
		if p, ok := t.overrides[c]; ok {
			return p, true
		}
		// A snapshot entry priced at zero both ways carries no real price.
		if p, ok := t.models[c]; ok && p.Priced() {
			return p, true
		}
	}
	return Price{}, false
}

// ModelEntry is one priced model of a Table.
type ModelEntry struct {
	ID    string
	Price Price
}

// Models lists the models the table prices, sorted by id: the overrides and
// the snapshot entries, an override replacing the snapshot entry of the same
// id. Like Lookup it leaves out an entry priced at zero both ways. Ids are
// listed as the table stores them (including provider-prefixed ones).
func (t *Table) Models() []ModelEntry {
	merged := make(map[string]Price, len(t.models)+len(t.overrides))
	for id, p := range t.models {
		merged[id] = p
	}
	for id, p := range t.overrides {
		merged[id] = p
	}
	out := make([]ModelEntry, 0, len(merged))
	for id, p := range merged {
		if p.Priced() {
			out = append(out, ModelEntry{ID: id, Price: p})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Entries are the two halves of a Table: the snapshot's list entries (every
// one, including those priced at zero both ways) and the admin overrides.
type Entries struct{ List, Overrides map[string]Price }

// Entries returns copies of the table's list entries and overrides.
func (t *Table) Entries() Entries {
	e := Entries{
		List:      make(map[string]Price, len(t.models)),
		Overrides: make(map[string]Price, len(t.overrides)),
	}
	for id, p := range t.models {
		e.List[id] = p
	}
	for id, p := range t.overrides {
		e.Overrides[id] = p
	}
	return e
}

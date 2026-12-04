// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pricing

import (
	"regexp"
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
// accountPrefix+"-"; then each of those with a trailing date removed.
// Overrides are matched by exact model name before the snapshot.
func (t *Table) Lookup(vendor, model, accountPrefix string) (Price, bool) {
	if p, ok := t.overrides[model]; ok {
		return p, true
	}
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
		// A snapshot entry priced at zero both ways carries no real price.
		if p, ok := t.models[c]; ok && (p.InputPerToken != 0 || p.OutputPerToken != 0) {
			return p, true
		}
	}
	return Price{}, false
}

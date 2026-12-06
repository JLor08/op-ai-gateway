// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package pricing prices requests served by external AI vendor accounts. It
// embeds a filtered snapshot of the LiteLLM price table (MIT licensed, see
// THIRD-PARTY-NOTICES.md), looks models up by vendor and name, and computes
// the USD cost of a token usage.
package pricing

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
)

//go:embed litellm_snapshot.json
var snapshotJSON []byte

// longContextThreshold is the prompt size above which tiered prices apply.
const longContextThreshold = 200000

// Price holds per-token USD prices. A zero tier price means no tier; a zero
// cache price means cache tokens are billed at the input price.
type Price struct {
	InputPerToken, OutputPerToken, CacheReadPerToken, CacheWritePerToken float64
	InputPerTokenAbove200k, OutputPerTokenAbove200k                      float64
}

// Tokens is the token usage of one request or an aggregate of requests.
type Tokens struct{ Input, Output, CacheRead, CacheWrite int64 }

// Priced reports whether p carries a real price: an entry priced at zero both
// ways (input and output) carries none, and Table.Models leaves it out.
func (p Price) Priced() bool {
	return p.InputPerToken != 0 || p.OutputPerToken != 0
}

// LongContext reports whether the prompt side exceeds the 200k tier threshold.
func LongContext(tk Tokens) bool {
	return tk.Input+tk.CacheRead+tk.CacheWrite > longContextThreshold
}

// CostUSD returns the cost of tk at price p; the tier follows LongContext(tk).
func (p Price) CostUSD(tk Tokens) float64 {
	return p.CostUSDTier(tk, LongContext(tk))
}

// CostUSDTier returns the cost of tk at price p with the tier chosen by the
// caller: an aggregate of requests is priced per request's tier, which the sum
// of their tokens cannot tell.
func (p Price) CostUSDTier(tk Tokens, long bool) float64 {
	in, out := p.InputPerToken, p.OutputPerToken
	if long {
		if p.InputPerTokenAbove200k > 0 {
			in = p.InputPerTokenAbove200k
		}
		if p.OutputPerTokenAbove200k > 0 {
			out = p.OutputPerTokenAbove200k
		}
	}
	cacheRead, cacheWrite := p.CacheReadPerToken, p.CacheWritePerToken
	if cacheRead == 0 {
		cacheRead = in
	}
	if cacheWrite == 0 {
		cacheWrite = in
	}
	return float64(tk.Input)*in + float64(tk.Output)*out +
		float64(tk.CacheRead)*cacheRead + float64(tk.CacheWrite)*cacheWrite
}

// Table is an immutable price table: a snapshot plus admin overrides.
type Table struct {
	models    map[string]Price
	overrides map[string]Price
	commit    string
	fetchedAt string
	// base identifies the snapshot the table was built from: the source
	// commit for the embedded snapshot, commit plus load source for an
	// admin-loaded price list.
	base    string
	version string
}

type snapshotEntry struct {
	Input       float64 `json:"input_cost_per_token"`
	Output      float64 `json:"output_cost_per_token"`
	CacheRead   float64 `json:"cache_read_input_token_cost"`
	CacheWrite  float64 `json:"cache_creation_input_token_cost"`
	InputAbove  float64 `json:"input_cost_per_token_above_200k_tokens"`
	OutputAbove float64 `json:"output_cost_per_token_above_200k_tokens"`
}

type snapshotFile struct {
	Meta struct {
		SourceCommit string `json:"source_commit"`
		FetchedAt    string `json:"fetched_at"`
	} `json:"_meta"`
	Models map[string]snapshotEntry `json:"models"`
}

func newTable(raw []byte) (*Table, error) {
	var f snapshotFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("pricing: parse snapshot: %w", err)
	}
	t := &Table{
		models:    make(map[string]Price, len(f.Models)),
		commit:    f.Meta.SourceCommit,
		fetchedAt: f.Meta.FetchedAt,
	}
	// A stored list may predate the price check of FilterLiteLLM: apply it
	// again so an implausible price counts as missing (0), never as a price.
	for k, e := range f.Models {
		if len(k) > maxModelNameLen {
			continue
		}
		t.models[k] = Price{
			InputPerToken:           plausibleOrZero(e.Input),
			OutputPerToken:          plausibleOrZero(e.Output),
			CacheReadPerToken:       plausibleOrZero(e.CacheRead),
			CacheWritePerToken:      plausibleOrZero(e.CacheWrite),
			InputPerTokenAbove200k:  plausibleOrZero(e.InputAbove),
			OutputPerTokenAbove200k: plausibleOrZero(e.OutputAbove),
		}
	}
	t.base = t.commit
	t.version = t.base + ":-"
	return t, nil
}

// plausibleOrZero is v when it is a plausiblePrice, else 0 (no price).
func plausibleOrZero(v float64) float64 {
	if plausiblePrice(v) {
		return v
	}
	return 0
}

// FromJSON builds a table from a filtered snapshot (the shape FilterLiteLLM
// and the embedded snapshot share). source identifies where the list came
// from (for example "url:<load time>"); it is part of Version(), so two loads
// never share a version. An empty source behaves like the embedded table.
func FromJSON(filtered []byte, source string) (*Table, error) {
	t, err := newTable(filtered)
	if err != nil {
		return nil, err
	}
	if source != "" {
		t.base = t.commit + "@" + source
		t.version = t.base + ":-"
	}
	return t, nil
}

// ModelCount returns the number of models in the table's snapshot.
func (t *Table) ModelCount() int { return len(t.models) }

var (
	embeddedOnce  sync.Once
	embeddedTable *Table
)

// Embedded returns the table built from the embedded LiteLLM snapshot.
func Embedded() *Table {
	embeddedOnce.Do(func() {
		t, err := newTable(snapshotJSON)
		if err != nil {
			panic(err) // the snapshot is a build-time asset; a parse failure is a build bug
		}
		embeddedTable = t
	})
	return embeddedTable
}

// WithOverrides returns a new table in which o wins over the snapshot.
func (t *Table) WithOverrides(o map[string]Price) *Table {
	n := *t
	n.overrides = make(map[string]Price, len(o))
	for k, v := range o {
		n.overrides[k] = v
	}
	if len(n.overrides) == 0 {
		n.version = t.base + ":-"
	} else {
		sum := sha256.Sum256([]byte(FormatOverrides(n.overrides)))
		n.version = t.base + ":" + hex.EncodeToString(sum[:])
	}
	return &n
}

// Version identifies the snapshot commit plus the canonical overrides, so a
// change of either invalidates cached cost figures.
func (t *Table) Version() string { return t.version }

// SnapshotInfo returns the snapshot's source commit and fetch time.
func (t *Table) SnapshotInfo() (commit string, fetchedAt string) {
	return t.commit, t.fetchedAt
}

// sortedKeys returns the keys of m in ascending order.
func sortedKeys(m map[string]Price) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type overrideEntry struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
}

// overrideRaw is the wire form; input and output are required.
type overrideRaw struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  float64  `json:"cache_read"`
	CacheWrite float64  `json:"cache_write"`
}

const perMillion = 1e6

// ParseOverrides parses the admin price list: a JSON object mapping a model
// name to prices in USD per 1M tokens. Empty input means no overrides.
func ParseOverrides(raw string) (map[string]Price, error) {
	out := map[string]Price{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	var in map[string]overrideRaw
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("pricing: invalid price list: %w", err)
	}
	for model, e := range in {
		if strings.TrimSpace(model) == "" {
			return nil, fmt.Errorf("pricing: price list has an empty model name")
		}
		if e.Input == nil || e.Output == nil {
			return nil, fmt.Errorf("pricing: model %q needs both input and output prices", model)
		}
		for _, v := range []float64{*e.Input, *e.Output, e.CacheRead, e.CacheWrite} {
			if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("pricing: model %q has an invalid price", model)
			}
		}
		out[model] = Price{
			InputPerToken:      *e.Input / perMillion,
			OutputPerToken:     *e.Output / perMillion,
			CacheReadPerToken:  e.CacheRead / perMillion,
			CacheWritePerToken: e.CacheWrite / perMillion,
		}
	}
	return out, nil
}

// roundPerMillion converts a per-token price to USD per 1M tokens, rounded to
// absorb floating-point noise so that Format and Parse round-trip.
func roundPerMillion(perToken float64) float64 {
	return math.Round(perToken*perMillion*1e9) / 1e9
}

// PerMillion is a per-token price as USD per 1M tokens, rounded like
// FormatOverrides.
func PerMillion(perToken float64) float64 { return roundPerMillion(perToken) }

// FormatOverrides is the inverse of ParseOverrides, with stable key order.
func FormatOverrides(o map[string]Price) string {
	if len(o) == 0 {
		return ""
	}
	conv := make(map[string]overrideEntry, len(o))
	for _, k := range sortedKeys(o) {
		p := o[k]
		conv[k] = overrideEntry{
			Input:      roundPerMillion(p.InputPerToken),
			Output:     roundPerMillion(p.OutputPerToken),
			CacheRead:  roundPerMillion(p.CacheReadPerToken),
			CacheWrite: roundPerMillion(p.CacheWritePerToken),
		}
	}
	b, err := json.Marshal(conv) // map keys are marshalled in sorted order
	if err != nil {
		return "" // unreachable: plain numbers and strings
	}
	return string(b)
}

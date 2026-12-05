// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import "time"

// Query is the shared input for the parameterized list (Query) and the
// aggregate (Stats). Paging/Sort are only consulted by Query.
type Query struct {
	UserID   string // set = only this user's rows; ScopeAll must be false
	ScopeAll bool   // handler sets true ONLY when principal.HasScope("system") AND scope=="all"
	// TokenID is the token id to match when HasTokenFilter is true. "" is a VALID
	// value meaning "match rows with an empty token_id" (chat / no-token usage).
	TokenID string
	// HasTokenFilter gates the TokenID predicate: true applies it (even when
	// TokenID==""), false leaves token filtering off entirely.
	HasTokenFilter bool
	// ServiceID is the service id to match when HasServiceFilter is true (mirrors
	// TokenID/HasTokenFilter). "" is a VALID value meaning "match rows with an
	// empty service_id" (user-token/session usage, i.e. NOT service-attributed).
	ServiceID string
	// HasServiceFilter gates the ServiceID predicate: true applies it (even when
	// ServiceID==""), false leaves service filtering off entirely.
	HasServiceFilter bool
	// FilterUserID is the admin-only "Bestimmter Nutzer" pin, applied in
	// applyUsageScope. It is separate from the scope-pinning UserID so the two
	// concerns stay independent; a non-admin's FilterUserID is ignored.
	FilterUserID string
	Model        string // exact match on model
	// AccountID is an exact filter on the vendor account that served the row
	// (usage_events.account_id); "" = no filter.
	AccountID string
	Server    string // free-text: case-insensitive substring over server_name (host fallback)
	// ServerExact pins a single server by its EXACT (case-insensitive) server_name,
	// with NO host fallback and NO substring — used by the per-server Performance
	// view so a server named "prod" does not also match "prod-eu". Applied in
	// matchUsage (memory) and SQLiteStore.TimeSeries (sql).
	ServerExact string
	// GroupBy selects the group-by dimension for UsageGroups: "" (no grouping) |
	// "session" | "server" | "user" | "token" | "model".
	GroupBy string
	// SessionIDExact / ModelExact pin a single exact (case-insensitive) session_id /
	// model — used to expand a session/model group into its member rows (server/user/
	// token already have exact filters).
	SessionIDExact string
	ModelExact     string
	// Has*Exact distinguish "filter present, value may be empty" from "absent", so an
	// exact filter can match the EMPTY value (e.g. expanding an empty-session group).
	HasServerExact    bool
	HasSessionIDExact bool
	HasModelExact     bool
	// ProjectIDExact / HasProjectIDExact mirror SessionIDExact/HasSessionIDExact:
	// a drill-down pin on a single exact (case-insensitive) project_id, used both
	// to expand a group-by-project bucket into its member rows AND, per design
	// spec §8, by applyUsageScope to detect a project-scoped query in the first
	// place. HasProjectIDExact lets the EMPTY value ("" = no-project bucket) be
	// pinned explicitly, distinct from "no project filter at all".
	ProjectIDExact    string
	HasProjectIDExact bool
	// ProjectIDs is the project-scope IN-list applyUsageScope (§8) sets for a
	// non-admin's top-level group-by-project query (no ProjectIDExact filter):
	// restrict to rows whose project_id is one of the caller's member projects.
	// nil = no IN-list filter (the common case); a non-nil EMPTY slice means
	// "match zero rows" (a caller who is a member of no project) -- enforced by
	// both usage.Recorder.matchUsage and the SQL store's usageWhere.
	ProjectIDs []string
	Status     string // "success" | "error"; empty = no filter
	Q          string // free-text LIKE %..% over id, model, host, server_name, token_name
	Owner      string // case-insensitive substring over the owner: user_id, plus the
	// resolved user_name when it is available (ScopeAll list only)
	ReqPath       string // case-insensitive substring (LIKE %..%) over req_path
	ContentType   string // case-insensitive substring (LIKE %..%) over content_type
	ProviderModel string // case-insensitive substring (LIKE %..%) over provider_model
	ProviderPath  string // case-insensitive substring (LIKE %..%) over provider_path
	// SessionID/SessionSource/AgentID are case-insensitive substring (LIKE %..%)
	// filters over the protocol-aware session provenance columns surfaced in
	// Activity (session_source = the request protocol, agent_id = Claude Code
	// subagent id).
	SessionID     string
	SessionSource string
	AgentID       string
	// Stream is a tri-state boolean filter on the stream column: "true" = only
	// streamed rows, "false" = only non-streamed, "" (or anything else) = no filter.
	Stream string
	// IDs restricts CompareTokenSums to these event ids, on top of every
	// other filter. Like ProjectIDs: nil = no id filter; a non-nil EMPTY
	// slice matches no row. The other reads ignore it.
	IDs []string
	// CompareModel is the API model whose price the portal layer prices rows
	// and groups with (Row.CompareCostUSD); "" = no comparison. No store reads
	// it.
	CompareModel string
	From, To     time.Time // window on created_at; zero = open end
	// TZOffsetMinutes is the viewer's offset from UTC in minutes (east
	// positive, e.g. 60 for CET). Only VendorTokenSums' groupBy "day" reads
	// it: the bucket key is the local calendar day of created_at at it. One
	// fixed offset for every row (no DST rule): the caller passes the
	// viewer's offset at the end of the range.
	TZOffsetMinutes int
	// TimeFrom/TimeTo are additional lower/upper created_at bounds, ANDed with the
	// range-derived From/To. Zero = no extra bound.
	TimeFrom, TimeTo time.Time
	// NumericMin/NumericMax hold per-column range bounds keyed by the column id in
	// NumericColumns: NumericMin[id] = value >= min, NumericMax[id] = value <= max.
	NumericMin map[string]float64
	NumericMax map[string]float64
	Sort       string // whitelist; default "created_at"
	Order      string // "asc" | "desc"; default "desc"
	Page       int    // 1-based (list only)
	Limit      int    // 25|50|100 (list only)
}

// NumericColumns whitelists the numeric usage_events columns that accept a
// <col>_min / <col>_max range filter, mapping the public column id (also the
// query-param prefix) to the usage_events SQL column name. Both stores iterate
// this map so an unknown key in NumericMin/NumericMax is ignored everywhere.
var NumericColumns = map[string]string{
	"total_tokens":       "total_tokens",
	"latency_ms":         "latency_ms",
	"input_tokens":       "input_tokens",
	"output_tokens":      "output_tokens",
	"cached_tokens":      "cached_tokens",
	"cache_write_tokens": "cache_write_tokens",
	"prompt_per_second":  "prompt_per_second",
	"tokens_per_second":  "tokens_per_second",
	"energy_wh":          "energy_wh",
	"energy_marginal_wh": "energy_marginal_wh",
}

// NumericValue returns the numeric value of the given whitelisted column id
// for an event as a float64, mirroring the SQL column read. Unknown ids yield 0;
// callers gate on NumericColumns so unknown ids never reach a comparison.
func NumericValue(e Event, colID string) float64 {
	switch colID {
	case "total_tokens":
		return float64(e.TotalTokens)
	case "latency_ms":
		return float64(e.LatencyMS)
	case "input_tokens":
		return float64(e.InputTokens)
	case "output_tokens":
		return float64(e.OutputTokens)
	case "cached_tokens":
		return float64(e.CachedTokens)
	case "cache_write_tokens":
		return float64(e.CacheWriteTokens)
	case "prompt_per_second":
		return e.PromptPerSecond
	case "tokens_per_second":
		return e.TokensPerSecond
	case "energy_wh":
		return e.EnergyWh
	case "energy_marginal_wh":
		return e.EnergyMarginalWh
	}
	return 0
}

// GroupBucket is one (group-value, host) aggregate row from UsageGroups. The
// portal layer folds buckets by Key (summing) and weights cost per Host price.
type GroupBucket struct {
	Key        string
	Host       string
	Count      int
	ErrorCount int
	// NonTokenRequests is the count of non-token-metered rows in this bucket.
	// See StatTotals.NonTokenRequests. Note there is deliberately no quantity
	// sum: adding images to audio seconds would be exactly the lie the
	// (unit, quantity) pair exists to prevent.
	NonTokenRequests int
	InputTokens      int
	OutputTokens     int
	CachedTokens     int
	CacheWriteTokens int
	EnergyWh         float64
	FirstAt          time.Time
	LastAt           time.Time
	// MemberParts marks an energy-only bucket: the energy parts drawn on Host
	// for llama.cpp RPC cluster requests another host served, under those
	// requests' group value. It counts no request and no token (they belong to
	// the serving host's bucket) and has no FirstAt/LastAt. A store never
	// merges it into Host's own request bucket, so a group by server can show
	// it under Host's own name.
	MemberParts bool
}

// LongContextPromptTokens is the prompt size (input + cache read + cache
// write) above which a request is priced at the long-context tier. It mirrors
// pricing.LongContext, which this package cannot import; a portal test pins
// the two together.
const LongContextPromptTokens = 200000

// VendorGroupDay is VendorTokenSums' groupBy for the local calendar day: the
// bucket Key is VendorDayKey(created_at, Query.TZOffsetMinutes). It is not a
// UsageGroups dimension.
const VendorGroupDay = "day"

// VendorDayKey is the local calendar day ("2006-01-02") of t at offset
// minutes east of UTC.
func VendorDayKey(t time.Time, offsetMinutes int) string {
	return t.UTC().Add(time.Duration(offsetMinutes) * time.Minute).Format(time.DateOnly)
}

// VendorTokenBucket is the token sum of the token-metered vendor rows that
// share (Key, AccountID, ProviderModel, LongContext, WindowResetAt,
// WindowMinutes). The portal prices each bucket at read time; LongContext
// carries the per-row tier decision so summing rows never moves a request
// across the tier boundary. WindowResetAt/WindowMinutes are the rows'
// subscription window (nil / 0 unknown); FirstAt/LastAt the created_at span of
// the bucket's rows, which lets the portal place rows without a window (or on
// a credit plan) in time.
type VendorTokenBucket struct {
	Key                                                       string // group value; "" when groupBy == ""
	AccountID                                                 string
	ProviderModel                                             string // the model the row was priced on: provider_model, else model
	LongContext                                               bool   // input+cached+write > LongContextPromptTokens on each row
	WindowResetAt                                             *time.Time
	WindowMinutes                                             int
	FirstAt, LastAt                                           time.Time
	Requests                                                  int
	InputTokens, OutputTokens, CachedTokens, CacheWriteTokens int64
}

// Row is a read DTO: the full Event plus the resolved owner name, which is
// filled only for ScopeAll queries. Event stays untouched; UserName is read-only.
type Row struct {
	Event
	UserName string `json:"user_name,omitempty"`
	// AccountName is the display name of the vendor account that served the row
	// (Event.AccountID), resolved at read time by the portal layer — never
	// persisted, never selected by a store. It is filled only for a viewer who
	// may see that account (its owner, or a system admin) and stays empty for
	// everyone else, for a non-vendor row, and for an account that has since
	// been deleted; Event.AccountID itself is always on the row.
	AccountName string `json:"account_name,omitempty"`
	HasCapture  bool   `json:"has_capture"`
	// CaptureLocked is true when a capture exists but is secret and the viewer
	// is an admin who is not the owner: the Activity list shows a lock (SP-2e),
	// never the content. Mutually exclusive with HasCapture per row.
	CaptureLocked bool `json:"capture_locked"`
	// EnergyParts is the energy of each host that served a llama.cpp RPC
	// cluster request -- the head first, then its members -- resolved at read
	// time by the portal layer; nil (absent on the wire) for every other row.
	EnergyParts []RowEnergyPart `json:"energy_parts,omitempty"`
	// APIEquivUSD is what the row's tokens cost at the vendor's list price
	// (nil when the model is unpriced or the row is not a token-metered vendor
	// row); VendorCost/VendorCostUnit/VendorCostMethod carry the money actually
	// attributed to the vendor request. All four are display-only, resolved at
	// read time by the portal layer and never selected or stored; CostEUR keeps
	// meaning energy cost only. VendorCostUnit is "EUR" or "USD"; the method is
	// api_price|learned|fallback_learned|manual|none.
	APIEquivUSD      *float64 `json:"api_equiv_usd,omitempty"`
	VendorCost       *float64 `json:"vendor_cost,omitempty"`
	VendorCostUnit   string   `json:"vendor_cost_unit,omitempty"`
	VendorCostMethod string   `json:"vendor_cost_method,omitempty"`
	// VendorCostFactor and VendorCostEvidenceUSD are the evidence of a
	// subscription row's cost (Activity tooltip), transient like the four
	// above: the factor the row was priced with (window points, or credits,
	// per USD; learned, fallback_learned and manual) and the API-equivalent
	// spend that factor was learned from (learned and fallback_learned only,
	// and only for a viewer who may operate the account or an admin).
	// nil for every other row.
	VendorCostFactor      *float64 `json:"vendor_cost_factor,omitempty"`
	VendorCostEvidenceUSD *float64 `json:"vendor_cost_evidence_usd,omitempty"`
	// CompareCostUSD is what the row's tokens would have cost at the API price
	// of Query.CompareModel, with the cache split as that API would have
	// produced it; nil (absent on the wire) when there is no comparison or the
	// row is not token-metered. CompareCostEstimated marks a split that was
	// simulated or derived. Display-only, resolved at read time by the portal
	// layer.
	CompareCostUSD       *float64 `json:"compare_cost_usd,omitempty"`
	CompareCostEstimated bool     `json:"compare_cost_estimated,omitempty"`
}

// RowEnergyPart is one host's energy part of a cluster request as the
// Activity list shows it. ServerName is set only for a server the viewer may
// see (the head is named as the row names it); a member the viewer may not
// see is identified by Member alone. Only its identity is hidden: its Wh,
// source and cost are shown like every other part's, since the row's own
// energy and cost contain them and its price is not secret from a requester
// whose request it served. Member numbers the members of the request from 1,
// in the order of their parts; 0 for the head. MarginalWh is the host's draw
// above its idle draw over the request (its whole draw when no idle draw is
// known); the parts' MarginalWh sum to the row's EnergyMarginalWh as their Wh
// sum to its EnergyWh.
type RowEnergyPart struct {
	Role         string   `json:"role"`
	ServerName   string   `json:"server_name,omitempty"`
	Member       int      `json:"member,omitempty"`
	EnergyWh     float64  `json:"energy_wh"`
	MarginalWh   float64  `json:"marginal_wh"`
	EnergySource string   `json:"energy_source"`
	Cost         *float64 `json:"cost,omitempty"`
}

// Page is one page of the parameterized list.
type Page struct {
	Data       []Row `json:"data"`
	Page       int   `json:"page"`
	Limit      int   `json:"limit"`
	Total      int   `json:"total"`
	TotalPages int   `json:"total_pages"`
}

// HistogramBin is one [x0, x1) bucket with a count.
type HistogramBin struct {
	X0    float64 `json:"x0"`
	X1    float64 `json:"x1"`
	Count int     `json:"count"`
}

// Histogram is a Sturges-binned distribution of the non-zero metric values plus
// nearest-rank percentiles.
type Histogram struct {
	Bins    []HistogramBin `json:"bins"`
	Min     float64        `json:"min"`
	Max     float64        `json:"max"`
	BinSize float64        `json:"bin_size"`
	P50     float64        `json:"p50"`
	P95     float64        `json:"p95"`
	P99     float64        `json:"p99"`
}

// StatTotals are the tile sums over ALL filtered rows (zeros included).
type StatTotals struct {
	TotalRequests int `json:"total_requests"`
	// NonTokenRequests is how many of TotalRequests carry a non-empty
	// billing_unit, i.e. are NOT token-metered. It exists so a consumer can tell
	// a not-applicable from a measured zero: without it, a non-token row's 0
	// tokens is indistinguishable from a token-metered request whose upstream
	// reported no usage object. 0 == the whole population is token-metered;
	// == TotalRequests == none of it is; in between == a mixed population, where
	// the token sums are correct for the token-metered SUBSET.
	NonTokenRequests int `json:"non_token_requests"`
	ErrorCount       int `json:"error_count"`
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	// TotalEnergyWh is a plain SUM(energy_wh) over the filtered set — no price
	// weighting, always available even when no price is configured anywhere.
	TotalEnergyWh float64 `json:"total_energy_wh"`
	// TotalCostEUR is the per-server-price-weighted cost derived from
	// EnergyByServer + AI-server/system-default pricing (P3 §8). It is set
	// ONLY by the portal layer (Service.UsageStats) — usage.Store.Stats
	// implementations (SQL/memory) never populate it, since pricing needs
	// the routing + system-settings stores this package does not depend on.
	TotalCostEUR float64 `json:"total_cost_eur"`
	// The vendor fields are set ONLY by the portal layer, like TotalCostEUR:
	// TotalAPIEquivUSD is the token-metered vendor rows at the models' list
	// prices; TotalVendorCostEUR/TotalVendorCostUSD the money attributed to
	// api-key accounts (USD only the part that could not be converted to EUR);
	// VendorUnpricedRequests the vendor requests whose model has no price.
	// TotalVendorCostEstimated is true when the vendor cost holds a
	// subscription share (an estimate); api-key cost alone is exact.
	TotalAPIEquivUSD         float64 `json:"total_api_equiv_usd"`
	TotalVendorCostEUR       float64 `json:"total_vendor_cost_eur"`
	TotalVendorCostUSD       float64 `json:"total_vendor_cost_usd"`
	VendorUnpricedRequests   int     `json:"vendor_unpriced_requests"`
	TotalVendorCostEstimated bool    `json:"total_vendor_cost_estimated"`
}

// Stats is the aggregate response: tile totals plus two speed histograms.
type Stats struct {
	Totals          StatTotals `json:"totals"`
	PromptPerSecond Histogram  `json:"prompt_per_second"`
	TokensPerSecond Histogram  `json:"tokens_per_second"`
}

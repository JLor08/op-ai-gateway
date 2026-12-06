// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"cmp"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// defaultUnpricedEventsLimit is the fallback cap UnpricedUsageEvents applies when
// the caller passes a non-positive limit (mirrors the store's other
// non-positive-limit-defaults convention, e.g. BenchmarkRunsByMapping).
const defaultUnpricedEventsLimit = 500

type Event struct {
	ID            string `json:"id"`
	UserID        string `json:"user_id"`
	TokenID       string `json:"token_id"`
	SessionID     string `json:"session_id,omitempty"`
	SessionSource string `json:"session_source,omitempty"`
	AgentID       string `json:"agent_id,omitempty"`
	APIFlavor     string `json:"api_flavor"`
	Model         string `json:"model"`
	// RequestedModel is the model name exactly as the client sent it, BEFORE
	// resolveModelOverride applied any token model override. Equal to Model when
	// no override fired. "" on rows recorded before migration 61 (unknown).
	RequestedModel string `json:"requested_model"`
	RouteID        string `json:"route_id,omitempty"`
	Provider       string `json:"provider"`
	Host           string `json:"host"`
	// AccountID attributes a request to the VENDOR ACCOUNT ("Anbieter") that served
	// it (routing.Target.VendorAccountID): the per-user external OpenAI/Anthropic
	// account, api-key or subscription alike. "" for the ordinary self-hosted
	// AI-server path (the overwhelming default; existing rows read back "" via the
	// usage_events.account_id column default).
	AccountID string `json:"account_id,omitempty"`
	// VendorGroupID attributes the request to the vendor account GROUP that routed
	// it to AccountID (routing.Target.VendorGroupID). "" when no group was involved
	// and on rows recorded before migration 114.
	VendorGroupID string `json:"vendor_group_id,omitempty"`
	InputTokens   int    `json:"input_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	TotalTokens   int    `json:"total_tokens"`
	// CachedTokens = prompt cache READ tokens; CacheWriteTokens = prompt cache WRITE
	// (Anthropic cache_creation, OpenAI Decisions cache_write_tokens, 0 for other
	// OpenAI/Responses traffic). Disjoint from InputTokens
	// here (the accounting split happens in gateway.recordUsage), so
	// input + cached + write + output == total.
	CachedTokens     int     `json:"cached_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	PromptPerSecond  float64 `json:"prompt_per_second"`
	TokensPerSecond  float64 `json:"tokens_per_second"`
	HTTPStatus       int     `json:"http_status"`
	ContentType      string  `json:"content_type"`
	ReqPath          string  `json:"req_path"`
	// ProviderPath is the endpoint PATH the gateway called on the upstream provider
	// (e.g. "/v1/chat/completions" when the built-in translation is used, or the
	// native path "/v1/responses"/"/v1/messages" for native passthrough). It differs
	// from ReqPath (the client-facing path) exactly when translation happened.
	ProviderPath  string `json:"provider_path"`
	ProviderModel string `json:"provider_model"`
	Stream        bool   `json:"stream"`
	TokenName     string `json:"token_name"`
	ServerName    string `json:"server_name"`
	// ServiceID / ServiceName attribute a request to a Service Account (Phase 1
	// service accounts) when it was served by a service token: ServiceID is the
	// service's id, ServiceName its display name at the time of the request
	// (denormalized, mirrors TokenName). Both "" for a user-token/session
	// request (the overwhelming default; existing rows read back "" via the
	// column's default).
	ServiceID   string `json:"service_id,omitempty"`
	ServiceName string `json:"service_name,omitempty"`
	// ProjectID / ProjectName attribute a request to a Project (design spec §7)
	// when it was served by a project-attributed USER token: ProjectID is the
	// project's id, ProjectName its display name at the time of the request
	// (denormalized, mirrors ServiceID/ServiceName). Both "" for a token/session
	// with no project attribution (the overwhelming default; existing rows read
	// back "" via the column's default).
	ProjectID   string `json:"project_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	LatencyMS   int64  `json:"latency_ms"`
	Status      string `json:"status"`
	ErrorCode   string `json:"error_code,omitempty"`
	// EnergyWh/EnergyMarginalWh/EnergySource are additive P1 storage for a later
	// energy-attribution computation engine. recordUsage does not populate them
	// yet, so every event today carries 0/0/"" (no-op invariant) — a future phase
	// will fill EnergyWh (attributed energy for this request, watt-hours),
	// EnergyMarginalWh (marginal energy vs. an idle baseline, watt-hours), and
	// EnergySource (how it was derived, e.g. "measured"/"estimated").
	EnergyWh         float64 `json:"energy_wh"`
	EnergyMarginalWh float64 `json:"energy_marginal_wh"`
	EnergySource     string  `json:"energy_source"`
	// BillingUnit/BillingQuantity are the non-token billable measure, and they are
	// an XOR with the token columns: BillingUnit == "" means TOKEN-METERED (the
	// five token columns are the measure and BillingQuantity is meaningless),
	// while a non-empty BillingUnit means BillingQuantity is the measure and all
	// seven token-denominated columns (the five token counts plus PromptPerSecond
	// and TokensPerSecond) are 0. See ValidateBillingXOR.
	//
	// Both ARE real usage_events columns (unlike CostEUR below, which never is).
	// Three kinds of producer write a non-empty unit: the image endpoints
	// (BillingUnitImage), and the speech and transcription endpoints
	// (BillingUnitAudioSecond). Every other event carries ""/0, which is what
	// makes migration v81's defaults a truthful no-op over all history before
	// them. "" is a POSITIVE assertion of token-metering and is never inferred:
	// a unit may only ever come from endpoint identity, never from an upstream
	// response -- the QUANTITY is the part an endpoint reads off the response (an
	// image count, a duration), the unit never is.
	BillingUnit     string    `json:"billing_unit"`
	BillingQuantity float64   `json:"billing_quantity"`
	CreatedAt       time.Time `json:"created_at"`
	// DecisionEmulated marks a request the gateway answered by emulating a
	// decision endpoint on a chat model (#380). false on every other request and
	// on rows recorded before migration 120.
	DecisionEmulated bool `json:"decision_emulated"`
	// VendorWindow* are the subscription usage-window reading the vendor sent
	// with this request's response (migration 122), stored so the share of the
	// subscription a request used can be derived later. VendorWindowPct is the
	// window's used percent (0..100), -1 when unknown (also on every row
	// recorded before migration 122); VendorWindowResetAt is when that window
	// resets (nil unknown), VendorWindowMinutes its length (0 unknown), and
	// VendorWindowFamilyOther marks a reading of a model family other than the
	// request's own.
	VendorWindowPct         float64    `json:"vendor_window_pct"`
	VendorWindowResetAt     *time.Time `json:"vendor_window_reset_at,omitempty"`
	VendorWindowMinutes     int        `json:"vendor_window_minutes"`
	VendorWindowFamilyOther bool       `json:"vendor_window_family_other"`
	// CostEUR is a TRANSIENT, derived display field: (EnergyWh/1000) *
	// price(Host), where price is the serving AI-server's own price_per_kwh
	// when set (>0) else the system-wide energy_default_price_per_kwh
	// default (P3 §8). It is computed by the portal layer at response time
	// ONLY (see portal.Service.Usage/UsageStats) — it is NEVER a DB column,
	// NEVER part of usageEventColumns, and NEVER touched by any store
	// scanner (Record/scanUsageEvents/scanUsageRows). A store-returned Event
	// always carries CostEUR==0 until the portal layer sets it.
	CostEUR float64 `json:"cost_eur"`
}

// EventHostRoleHead and EventHostRoleMember are the roles of an event's hosts
// and energy parts: the server the request was routed to (Event.Host), and an
// RPC member that head used while it served the request.
const (
	EventHostRoleHead   = "head"
	EventHostRoleMember = "member"
)

// EventHost lists one server that took part in serving a usage event. A
// cluster request names its head ("head") and every RPC member ("member") so
// each host's energy can be priced on its own and overlap queries on a member
// server also see the cluster events that used it. CreatedAt is a copy of the
// event's created_at so the per-server window scan needs no join.
type EventHost struct {
	EventID   string
	ServerID  string
	Role      string
	CreatedAt time.Time
}

// EnergyPart is one host's share of an event's energy: Wh attributed, the
// marginal part of it, and how it was derived.
type EnergyPart struct {
	EventID    string
	ServerID   string
	Role       string
	Wh         float64
	MarginalWh float64
	Source     string
}

type Store interface {
	// Record persists event. The memory Recorder always returns nil (an
	// in-memory append cannot fail); *store.SQLiteStore returns the real
	// INSERT error instead of swallowing it — a caller that ignores the
	// returned error gets exactly the old silent-drop behavior, but now the
	// error is available to log/propagate.
	Record(event Event) error
	ByUser(userID string) []Event
	All() []Event
	// Query returns one filtered/sorted/paginated page. On success the
	// returned Page is identical to what the pre-error-return signature
	// produced; a non-nil error means the page could not be computed at all
	// (the caller must not treat a zero-value Page as "no matching rows").
	Query(q Query) (Page, error)
	// Stats aggregates the filtered set. See Query for the error contract.
	Stats(q Query) (Stats, error)
	// TimeSeries buckets the filtered set into an activity series. See Query
	// for the error contract.
	TimeSeries(q Query, bucketSecs int) (TimeSeries, error)
	// UpdateUsageEventEnergy sets an event's energy_wh/energy_marginal_wh/energy_source
	// by id. There is no lock column on usage_events — the energy reconciler's
	// idempotency instead comes from UnpricedUsageEvents only ever selecting
	// energy_source=="" events, so a stamped event (even Wh==0, source=="modeled")
	// is never reprocessed. A missing id is a benign no-op (mirrors a 0-row SQL
	// UPDATE), letting the reconciler retry blindly without an existence check.
	UpdateUsageEventEnergy(ctx context.Context, id string, energyWh, marginalWh float64, source string) error
	// UnpricedUsageEvents returns events with energy_source=="" whose CreatedAt
	// falls within [notBefore, notAfter] (both inclusive), oldest-first, capped at
	// limit (a non-positive limit defaults to defaultUnpricedEventsLimit). The
	// reconciler passes notAfter = now-settleDelay (let telemetry catch up) and
	// notBefore = now-backfillWindow (bounded retry horizon).
	UnpricedUsageEvents(ctx context.Context, notBefore, notAfter time.Time, limit int) ([]Event, error)
	// UsageEventsForServerWindow returns events on serverID (matched against
	// Event.Host, which carries the resolved server id — see gateway recordUsage)
	// whose own [CreatedAt-latency, CreatedAt] window overlaps [from, to]. Used by
	// the energy reconciler to reconstruct how many concurrent requests a server
	// was serving during a target event's window.
	//
	// An event also matches when it lists serverID in its event hosts (see
	// RecordEventHosts), so a cluster member sees the cluster requests it
	// served. An event is returned at most once.
	UsageEventsForServerWindow(ctx context.Context, serverID string, from, to time.Time) ([]Event, error)
	// RecordEventHosts stores the hosts of usage events. Recording a
	// (event, server) pair that already exists keeps the stored row.
	RecordEventHosts(ctx context.Context, hosts []EventHost) error
	// EventHosts lists an event's hosts, head first, then by server id.
	EventHosts(ctx context.Context, eventID string) ([]EventHost, error)
	// SetEnergyParts replaces an event's per-host energy parts.
	SetEnergyParts(ctx context.Context, eventID string, parts []EnergyPart) error
	// EnergyParts lists an event's per-host energy parts, head first, then by
	// server id.
	EnergyParts(ctx context.Context, eventID string) ([]EnergyPart, error)
	// EnergyPartsByEvents lists the energy parts of each of eventIDs, keyed by
	// event id, each list head first, then by server id. An event without
	// parts is absent from the map.
	EnergyPartsByEvents(ctx context.Context, eventIDs []string) (map[string][]EnergyPart, error)
	// EnergyByServer sums EnergyWh grouped by host (server id) over the SAME
	// filtered set Stats(q) would compute (same predicate as matchUsage/
	// usageWhere) — used by the portal layer to weight the aggregate cost
	// total per server price (see portal.Service.UsageStats). An event with
	// energy parts counts each part under the part's host; any other event
	// counts under its own Host. A host with no matching rows is simply absent
	// from the returned map (never a zero-valued entry).
	EnergyByServer(ctx context.Context, q Query) (map[string]float64, error)
	// UsageGroups aggregates the filtered set GROUP BY (dimension, host). groupBy is
	// one of session|server|user|token|model (validated by the caller). Returns one
	// bucket per (group value, host). An event with energy parts counts in the
	// bucket of its own Host, with the head part's energy; each other part's
	// energy goes to a separate MemberParts bucket of that part's host in the
	// same group, so the requests are counted once and every part can be
	// priced at, and shown under, its host.
	UsageGroups(ctx context.Context, q Query, groupBy string) ([]GroupBucket, error)
	// MemberPartEnergy sums the energy parts drawn on one of hosts for the
	// events that match q apart from its server filter and that the server
	// filter does not select (matched like every query, on the request's own
	// server_name snapshot and Host: such a request already counts in full in
	// the filtered aggregate, its member parts included), as MemberParts
	// buckets per (groupBy value, part host). groupBy "" groups by host only
	// (Key ""). The portal uses it to show a server's share of other servers'
	// cluster requests in an aggregate filtered by that server, passing the
	// filtered query itself. No hosts reads nothing.
	MemberPartEnergy(ctx context.Context, q Query, hosts []string, groupBy string) ([]GroupBucket, error)
	// VendorTokenSums sums the token-metered vendor rows (account_id set,
	// billing_unit empty) of the filtered set per (groupBy value, account,
	// effective provider model, long-context flag). groupBy "" leaves Key empty;
	// VendorGroupDay keys by the local day at q.TZOffsetMinutes; otherwise it
	// is a usageGroupColumn dimension and an unknown one is an error. The
	// portal prices the buckets at read time.
	VendorTokenSums(ctx context.Context, q Query, groupBy string) ([]VendorTokenBucket, error)
	// CompareTokenSums sums the token-metered rows (billing_unit empty) of the
	// filtered set, restricted to q.IDs when non-nil, per (groupBy value,
	// long-context flag), each row's prompt split by CompareSplit. A chained
	// row's predecessor is looked up in its whole chain, so a predecessor
	// outside the filter still counts. groupBy "" leaves Key empty;
	// CompareGroupByEvent keys by event id; otherwise it is a usageGroupColumn
	// dimension and an unknown one is an error. The portal prices the buckets
	// with the compare model at read time.
	CompareTokenSums(ctx context.Context, q Query, groupBy string) ([]CompareBucket, error)
	// VendorAccountEvents lists the token-metered rows (billing_unit empty) of
	// one vendor account whose created_at lies in [from, to], oldest first.
	// The window-based subscription share derives its factor from them.
	VendorAccountEvents(ctx context.Context, accountID string, from, to time.Time) ([]Event, error)
}

type Recorder struct {
	mu     sync.RWMutex
	events []Event
	// hosts and parts hold the per-event host and energy-part rows, keyed by
	// event id, in insertion order.
	hosts map[string][]EventHost
	parts map[string][]EnergyPart

	// ResolveUserName, when non-nil, maps a user_id to a human-readable owner
	// name for ScopeAll queries. Default nil -> UserName stays empty.
	ResolveUserName func(userID string) string
}

func NewRecorder() *Recorder {
	return &Recorder{}
}

// Record appends event and always returns nil: an in-memory append cannot
// fail. The error return exists only to satisfy Store — it mirrors
// *store.SQLiteStore, which CAN fail on the underlying INSERT.
func (r *Recorder) Record(event Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

// UpdateUsageEventEnergy sets the energy fields of the event matching id. A
// missing id is a benign no-op, mirroring the SQL store (a 0-row UPDATE).
func (r *Recorder) UpdateUsageEventEnergy(_ context.Context, id string, energyWh, marginalWh float64, source string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.events {
		if r.events[i].ID == id {
			r.events[i].EnergyWh = energyWh
			r.events[i].EnergyMarginalWh = marginalWh
			r.events[i].EnergySource = source
			break
		}
	}
	return nil
}

// UnpricedUsageEvents returns a copy of the un-priced (EnergySource=="") events
// within [notBefore, notAfter], oldest CreatedAt first, capped at limit.
func (r *Recorder) UnpricedUsageEvents(_ context.Context, notBefore, notAfter time.Time, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = defaultUnpricedEventsLimit
	}
	r.mu.RLock()
	matched := make([]Event, 0)
	for _, e := range r.events {
		if e.EnergySource != "" {
			continue
		}
		if e.CreatedAt.Before(notBefore) || e.CreatedAt.After(notAfter) {
			continue
		}
		matched = append(matched, e)
	}
	r.mu.RUnlock()

	sort.SliceStable(matched, func(i, j int) bool {
		return matched[i].CreatedAt.Before(matched[j].CreatedAt)
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

// UsageEventsForServerWindow returns the events on serverID (Host==serverID,
// or listing serverID among their event hosts) whose own [CreatedAt-latency, CreatedAt] window overlaps [from, to]
// (inclusive on both ends, matching a closed-interval overlap test). Unlike the
// SQL store, this scans the full in-memory set directly — no widen-then-filter
// margin is needed since every event is already resident.
func (r *Recorder) UsageEventsForServerWindow(_ context.Context, serverID string, from, to time.Time) ([]Event, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Event, 0)
	for _, e := range r.events {
		if e.Host != serverID && !r.listsHostLocked(e.ID, serverID) {
			continue
		}
		start := e.CreatedAt.Add(-time.Duration(e.LatencyMS) * time.Millisecond)
		end := e.CreatedAt
		if start.After(to) || end.Before(from) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// listsHostLocked reports whether eventID lists serverID among its hosts.
// The caller holds r.mu.
func (r *Recorder) listsHostLocked(eventID, serverID string) bool {
	for _, h := range r.hosts[eventID] {
		if h.ServerID == serverID {
			return true
		}
	}
	return false
}

// hasEventLocked reports whether an event with id was recorded. The caller
// holds r.mu.
func (r *Recorder) hasEventLocked(id string) bool {
	for _, e := range r.events {
		if e.ID == id {
			return true
		}
	}
	return false
}

// RecordEventHosts stores hosts, keeping an existing row for a repeated
// (event, server) pair. Like the SQL stores' foreign key, an event id that was
// never recorded is an error and the whole call writes nothing.
func (r *Recorder) RecordEventHosts(_ context.Context, hosts []EventHost) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range hosts {
		if !r.hasEventLocked(h.EventID) {
			return fmt.Errorf("usage event host: unknown event %q", h.EventID)
		}
	}
	if r.hosts == nil {
		r.hosts = make(map[string][]EventHost)
	}
	for _, h := range hosts {
		if r.listsHostLocked(h.EventID, h.ServerID) {
			continue
		}
		r.hosts[h.EventID] = append(r.hosts[h.EventID], h)
	}
	return nil
}

// EventHosts returns eventID's hosts, head first, then by server id.
func (r *Recorder) EventHosts(_ context.Context, eventID string) ([]EventHost, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := append([]EventHost{}, r.hosts[eventID]...)
	sort.SliceStable(out, func(i, j int) bool {
		if hi, hj := out[i].Role == EventHostRoleHead, out[j].Role == EventHostRoleHead; hi != hj {
			return hi
		}
		return out[i].ServerID < out[j].ServerID
	})
	return out, nil
}

// SetEnergyParts replaces eventID's energy parts. Like the SQL stores, an
// unknown event (with parts to store) and two parts for one server are errors,
// and a failed call leaves the previous parts untouched.
func (r *Recorder) SetEnergyParts(_ context.Context, eventID string, parts []EnergyPart) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(parts) > 0 && !r.hasEventLocked(eventID) {
		return fmt.Errorf("usage event energy part: unknown event %q", eventID)
	}
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		if seen[p.ServerID] {
			return fmt.Errorf("usage event energy part: duplicate server %q", p.ServerID)
		}
		seen[p.ServerID] = true
	}
	if r.parts == nil {
		r.parts = make(map[string][]EnergyPart)
	}
	if len(parts) == 0 {
		delete(r.parts, eventID)
		return nil
	}
	stored := make([]EnergyPart, len(parts))
	for i, p := range parts {
		p.EventID = eventID
		stored[i] = p
	}
	r.parts[eventID] = stored
	return nil
}

// EnergyParts returns eventID's energy parts, head first, then by server id.
func (r *Recorder) EnergyParts(_ context.Context, eventID string) ([]EnergyPart, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sortedPartsLocked(eventID), nil
}

// EnergyPartsByEvents returns the energy parts of each of eventIDs, keyed by
// event id; an event without parts is absent.
func (r *Recorder) EnergyPartsByEvents(_ context.Context, eventIDs []string) (map[string][]EnergyPart, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string][]EnergyPart)
	for _, id := range eventIDs {
		if parts := r.sortedPartsLocked(id); len(parts) > 0 {
			out[id] = parts
		}
	}
	return out, nil
}

// sortedPartsLocked returns a copy of eventID's parts, head first, then by
// server id. The caller holds r.mu.
func (r *Recorder) sortedPartsLocked(eventID string) []EnergyPart {
	out := append([]EnergyPart{}, r.parts[eventID]...)
	sort.SliceStable(out, func(i, j int) bool {
		if hi, hj := out[i].Role == EventHostRoleHead, out[j].Role == EventHostRoleHead; hi != hj {
			return hi
		}
		return out[i].ServerID < out[j].ServerID
	})
	return out
}

func (r *Recorder) ByUser(userID string) []Event {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Event, 0)
	for _, event := range r.events {
		if event.UserID == userID {
			out = append(out, event)
		}
	}
	return out
}

func (r *Recorder) All() []Event {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Event, len(r.events))
	copy(out, r.events)
	return out
}

// Query returns one filtered/sorted/paginated page. UserName is resolved only
// for ScopeAll queries and only when ResolveUserName is set. Always returns a
// nil error (an in-memory scan cannot fail) — the error return exists only to
// satisfy Store, whose SQL implementation can fail.
func (r *Recorder) Query(q Query) (Page, error) {
	r.mu.RLock()
	resolver := r.ResolveUserName
	// The owner filter matches the resolved name only where SQLite's users join is
	// present: the ScopeAll list. Own scope and the aggregate match user_id only.
	var nameFor func(string) string
	if q.ScopeAll && resolver != nil {
		nameFor = resolver
	}
	filtered := make([]Event, 0, len(r.events))
	for _, e := range r.events {
		if matchUsage(q, e, nameFor) {
			filtered = append(filtered, e)
		}
	}
	r.mu.RUnlock()

	sortEvents(filtered, NormalizeSort(q.Sort), NormalizeOrder(q.Order))

	total := len(filtered)
	limit := NormalizeLimit(q.Limit)
	page := NormalizePage(q.Page)
	// Bound page against the page count before multiplying. NormalizePage only
	// clamps the lower bound, so an unbounded user-supplied page would overflow
	// int in (page-1)*limit and wrap to a negative start (slice-bounds panic).
	// A page past the last one yields start=total -> empty page (unchanged).
	start := total
	if page <= TotalPages(total, limit) {
		start = (page - 1) * limit
	}
	end := start + limit
	if end > total {
		end = total
	}

	rows := make([]Row, 0, end-start)
	for _, e := range filtered[start:end] {
		row := Row{Event: e}
		if q.ScopeAll && resolver != nil {
			row.UserName = resolver(e.UserID)
		}
		rows = append(rows, row)
	}
	return Page{
		Data:       rows,
		Page:       page,
		Limit:      limit,
		Total:      total,
		TotalPages: TotalPages(total, limit),
	}, nil
}

// Stats aggregates the filtered set: tile totals over ALL rows, plus speed
// histograms over the non-zero values only. Always returns a nil error (an
// in-memory scan cannot fail) — see Query.
func (r *Recorder) Stats(q Query) (Stats, error) {
	r.mu.RLock()
	filtered := make([]Event, 0, len(r.events))
	for _, e := range r.events {
		if matchUsage(q, e, nil) {
			filtered = append(filtered, e)
		}
	}
	r.mu.RUnlock()

	var totals StatTotals
	prompt := make([]float64, 0, len(filtered))
	tokens := make([]float64, 0, len(filtered))
	for _, e := range filtered {
		totals.TotalRequests++
		if e.BillingUnit != BillingUnitTokens {
			totals.NonTokenRequests++
		}
		if IsError(e.Status, e.HTTPStatus) {
			totals.ErrorCount++
		}
		totals.CachedTokens += e.CachedTokens
		totals.CacheWriteTokens += e.CacheWriteTokens
		totals.InputTokens += e.InputTokens
		totals.OutputTokens += e.OutputTokens
		totals.TotalEnergyWh += e.EnergyWh
		prompt = append(prompt, e.PromptPerSecond)
		tokens = append(tokens, e.TokensPerSecond)
	}
	return Stats{
		Totals:          totals,
		PromptPerSecond: ComputeHistogram(prompt),
		TokensPerSecond: ComputeHistogram(tokens),
	}, nil
}

// EnergyByServer sums EnergyWh grouped by host over the events matching q
// (same matchUsage predicate Stats/Query use), for the portal layer to
// derive a per-server-price-weighted total cost. An event with energy parts
// counts each part under the part's host, any other event under its Host. A
// host with no matching rows is absent from the returned map.
func (r *Recorder) EnergyByServer(_ context.Context, q Query) (map[string]float64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]float64)
	for _, e := range r.events {
		if !matchUsage(q, e, nil) {
			continue
		}
		parts := r.parts[e.ID]
		if len(parts) == 0 {
			out[e.Host] += e.EnergyWh
			continue
		}
		for _, p := range parts {
			out[p.ServerID] += p.Wh
		}
	}
	return out, nil
}

// headEnergyLocked returns the energy of e that counts under e.Host: its
// part on that host when e has parts, else all of it. The caller holds r.mu.
func (r *Recorder) headEnergyLocked(e Event) float64 {
	parts := r.parts[e.ID]
	if len(parts) == 0 {
		return e.EnergyWh
	}
	for _, p := range parts {
		if p.ServerID == e.Host {
			return p.Wh
		}
	}
	return 0
}

// usageGroupKey returns the group-by value of e for the given dimension, and
// whether the dimension is recognized (session|server|user|token|model).
func usageGroupKey(groupBy string, e Event) (string, bool) {
	switch groupBy {
	case "session":
		return e.SessionID, true
	case "server":
		return e.ServerName, true
	case "user":
		return e.UserID, true
	case "token":
		return e.TokenID, true
	case "model":
		return e.Model, true
	case "service":
		return e.ServiceID, true
	case "project":
		return e.ProjectID, true
	}
	return "", false
}

// UsageGroups aggregates the events matching q (same matchUsage predicate
// Stats/Query use) GROUP BY (dimension, host), mirroring the SQL store. Returns
// one bucket per (group value, host); an unknown groupBy is an error.
func (r *Recorder) UsageGroups(_ context.Context, q Query, groupBy string) ([]GroupBucket, error) {
	if _, ok := usageGroupKey(groupBy, Event{}); !ok {
		return nil, fmt.Errorf("usage groups: invalid group_by %q", groupBy)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	type gk struct{ key, host string }
	acc := make(map[gk]*GroupBucket)
	for _, e := range r.events {
		if !matchUsage(q, e, nil) {
			continue
		}
		key, _ := usageGroupKey(groupBy, e)
		id := gk{key, e.Host}
		b := acc[id]
		if b == nil {
			b = &GroupBucket{Key: key, Host: e.Host, FirstAt: e.CreatedAt, LastAt: e.CreatedAt}
			acc[id] = b
		}
		b.Count++
		if e.BillingUnit != BillingUnitTokens {
			b.NonTokenRequests++
		}
		if IsError(e.Status, e.HTTPStatus) {
			b.ErrorCount++
		}
		b.InputTokens += e.InputTokens
		b.OutputTokens += e.OutputTokens
		b.CachedTokens += e.CachedTokens
		b.CacheWriteTokens += e.CacheWriteTokens
		b.EnergyWh += r.headEnergyLocked(e)
		if e.CreatedAt.Before(b.FirstAt) {
			b.FirstAt = e.CreatedAt
		}
		if e.CreatedAt.After(b.LastAt) {
			b.LastAt = e.CreatedAt
		}
	}
	out := make([]GroupBucket, 0, len(acc))
	for _, b := range acc {
		out = append(out, *b)
	}
	// The other hosts' parts add energy only, in buckets of their own: the
	// request is already counted above.
	return append(out, r.memberPartBucketsLocked(q, groupBy, nil)...), nil
}

// VendorTokenSums mirrors the SQL store: token-metered vendor rows summed per
// (group value, account, effective provider model, long-context flag, window
// reset, window minutes), each bucket with its rows' created_at span. groupBy
// "day" keys by the local day (VendorDayKey) at q.TZOffsetMinutes.
func (r *Recorder) VendorTokenSums(_ context.Context, q Query, groupBy string) ([]VendorTokenBucket, error) {
	if groupBy != "" && groupBy != VendorGroupDay {
		if _, ok := usageGroupKey(groupBy, Event{}); !ok {
			return nil, fmt.Errorf("vendor token sums: invalid group_by %q", groupBy)
		}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	acc := make(map[vendorBucketID]*VendorTokenBucket)
	var order []vendorBucketID
	for _, e := range r.events {
		if e.AccountID == "" || e.BillingUnit != BillingUnitTokens || !matchUsage(q, e, nil) {
			continue
		}
		id := newVendorBucketID(vendorGroupKey(groupBy, e, q.TZOffsetMinutes), e)
		b := acc[id]
		if b == nil {
			b = id.bucket(e.CreatedAt)
			acc[id] = b
			order = append(order, id)
		}
		b.add(e)
	}
	out := make([]VendorTokenBucket, 0, len(order))
	for _, id := range order {
		out = append(out, *acc[id])
	}
	return out, nil
}

// CompareTokenSums mirrors the SQL store: the token-metered rows matching q
// (and q.IDs when non-nil) summed per (group value, long-context flag), each row
// split by CompareSplit with its predecessor in its whole chain, read from
// CompareChainFrom(q) on.
func (r *Recorder) CompareTokenSums(_ context.Context, q Query, groupBy string) ([]CompareBucket, error) {
	if groupBy != "" && groupBy != CompareGroupByEvent {
		if _, ok := usageGroupKey(groupBy, Event{}); !ok {
			return nil, fmt.Errorf("compare token sums: invalid group_by %q", groupBy)
		}
	}
	ids := compareIDSet(q.IDs)
	r.mu.RLock()
	defer r.mu.RUnlock()
	prevs := comparePredecessors(r.events, CompareChainFrom(q))
	acc := newCompareAcc()
	for _, e := range r.events {
		if (ids != nil && !ids[e.ID]) || !matchUsage(q, e, nil) {
			continue
		}
		key := e.ID
		if groupBy != CompareGroupByEvent {
			key, _ = usageGroupKey(groupBy, e)
		}
		acc.add(key, e, prevs[e.ID])
	}
	return acc.buckets(), nil
}

// compareIDSet is ids as a set; nil for a nil ids (no id filter), an empty set
// for a non-nil empty one (no row matches).
func compareIDSet(ids []string) map[string]bool {
	if ids == nil {
		return nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// compareBucketID is what CompareTokenSums sums a row by.
type compareBucketID struct {
	key  string
	long bool
}

// compareAcc accumulates CompareBuckets in first-seen order.
type compareAcc struct {
	byID  map[compareBucketID]*CompareBucket
	order []compareBucketID
}

func newCompareAcc() *compareAcc {
	return &compareAcc{byID: make(map[compareBucketID]*CompareBucket)}
}

// add splits e by CompareSplit with its chain predecessor prev and adds it to
// the bucket of (key, e's long-context flag). A row without a split (not
// token-metered) is skipped.
func (a *compareAcc) add(key string, e Event, prev *ComparePrev) {
	input, read, write, estimated, ok := CompareSplit(compareRowTokens(e, compareChained(e)), compareStart(e), prev)
	if !ok {
		return
	}
	id := compareBucketID{key: key, long: input+read+write > LongContextPromptTokens}
	b := a.byID[id]
	if b == nil {
		b = &CompareBucket{Key: id.key, LongContext: id.long}
		a.byID[id] = b
		a.order = append(a.order, id)
	}
	b.Requests++
	if estimated {
		b.Estimated++
	}
	b.InputTokens += input
	b.CacheReadTokens += read
	b.CacheWriteTokens += write
	b.OutputTokens += int64(e.OutputTokens)
}

func (a *compareAcc) buckets() []CompareBucket {
	out := make([]CompareBucket, 0, len(a.order))
	for _, id := range a.order {
		out = append(out, *a.byID[id])
	}
	return out
}

// comparePredecessors maps the id of each chained row of events that has a
// predecessor in its chain to that predecessor. A chain is ordered by start,
// then id, and holds only the rows that finished at or after from (all of
// them when from is zero), as the SQL store's bounded chain read does.
func comparePredecessors(events []Event, from time.Time) map[string]*ComparePrev {
	chains := make(map[compareChainKey][]Event)
	for _, e := range events {
		if compareChained(e) && !e.CreatedAt.Before(from) {
			k := newCompareChainKey(e)
			chains[k] = append(chains[k], e)
		}
	}
	prevs := make(map[string]*ComparePrev)
	for _, chain := range chains {
		sort.Slice(chain, func(i, j int) bool {
			si, sj := compareStart(chain[i]), compareStart(chain[j])
			if !si.Equal(sj) {
				return si.Before(sj)
			}
			return chain[i].ID < chain[j].ID
		})
		for i := 1; i < len(chain); i++ {
			p := chain[i-1]
			prevs[chain[i].ID] = &ComparePrev{
				Prompt:     int64(p.InputTokens + p.CachedTokens + p.CacheWriteTokens),
				FinishedAt: compareEnd(p),
			}
		}
	}
	return prevs
}

// vendorBucketID is what VendorTokenSums groups a row by.
type vendorBucketID struct {
	key, account, model string
	long                bool
	window              time.Time // zero when the row carries no window reset
	hasWindow           bool
	minutes             int
}

// vendorGroupKey is e's group value for VendorTokenSums: "" without a
// grouping, the local day for VendorGroupDay, else usageGroupKey's value.
func vendorGroupKey(groupBy string, e Event, tzOffsetMinutes int) string {
	switch groupBy {
	case "":
		return ""
	case VendorGroupDay:
		return VendorDayKey(e.CreatedAt, tzOffsetMinutes)
	default:
		key, _ := usageGroupKey(groupBy, e)
		return key
	}
}

// newVendorBucketID is e's bucket identity under group value key.
func newVendorBucketID(key string, e Event) vendorBucketID {
	model := e.ProviderModel
	if model == "" {
		model = e.Model
	}
	id := vendorBucketID{
		key: key, account: e.AccountID, model: model, minutes: e.VendorWindowMinutes,
		long: e.InputTokens+e.CachedTokens+e.CacheWriteTokens > LongContextPromptTokens,
	}
	if e.VendorWindowResetAt != nil {
		id.window, id.hasWindow = e.VendorWindowResetAt.UTC(), true
	}
	return id
}

// bucket is an empty bucket of id whose span starts and ends at created.
func (id vendorBucketID) bucket(created time.Time) *VendorTokenBucket {
	var window *time.Time
	if id.hasWindow {
		w := id.window
		window = &w
	}
	return &VendorTokenBucket{
		Key: id.key, AccountID: id.account, ProviderModel: id.model, LongContext: id.long,
		WindowResetAt: window, WindowMinutes: id.minutes, FirstAt: created, LastAt: created,
	}
}

// add counts row e into b: its tokens, and its creation time into the span.
func (b *VendorTokenBucket) add(e Event) {
	if e.CreatedAt.Before(b.FirstAt) {
		b.FirstAt = e.CreatedAt
	}
	if e.CreatedAt.After(b.LastAt) {
		b.LastAt = e.CreatedAt
	}
	b.Requests++
	b.InputTokens += int64(e.InputTokens)
	b.OutputTokens += int64(e.OutputTokens)
	b.CachedTokens += int64(e.CachedTokens)
	b.CacheWriteTokens += int64(e.CacheWriteTokens)
}

// VendorAccountEvents mirrors the SQL stores: the account's token-metered rows
// in [from, to], oldest first.
func (r *Recorder) VendorAccountEvents(_ context.Context, accountID string, from, to time.Time) ([]Event, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Event, 0)
	for _, e := range r.events {
		if e.AccountID != accountID || e.BillingUnit != BillingUnitTokens || e.CreatedAt.Before(from) || e.CreatedAt.After(to) {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// MemberPartEnergy sums the parts drawn on hosts for events served by any
// other host, mirroring the SQL stores.
func (r *Recorder) MemberPartEnergy(_ context.Context, q Query, hosts []string, groupBy string) ([]GroupBucket, error) {
	if groupBy != "" {
		if _, ok := usageGroupKey(groupBy, Event{}); !ok {
			return nil, fmt.Errorf("member part energy: invalid group_by %q", groupBy)
		}
	}
	if len(hosts) == 0 {
		return []GroupBucket{}, nil
	}
	selected := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		selected[h] = true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.memberPartBucketsLocked(q, groupBy, selected), nil
}

// hasServerFilter reports whether q filters by server.
func hasServerFilter(q Query) bool {
	return q.Server != "" || q.HasServerExact || q.ServerExact != ""
}

// memberPartBucketsLocked sums, per (groupBy value, part host), the energy of
// every part on a host other than its event's own. With a nil selected it
// reads the events matching q; with a non-nil selected (MemberPartEnergy) the
// events matching q apart from its server filter that the server filter does
// not select, and only their parts on a selected host. groupBy "" leaves Key
// empty. The caller holds r.mu.
func (r *Recorder) memberPartBucketsLocked(q Query, groupBy string, selected map[string]bool) []GroupBucket {
	acc := memberPartAccumulator{acc: map[memberPartKey]*GroupBucket{}}
	unfiltered := q
	if selected != nil {
		unfiltered.Server, unfiltered.ServerExact, unfiltered.HasServerExact = "", "", false
	}
	for _, e := range r.events {
		if !matchUsage(unfiltered, e, nil) || (selected != nil && hasServerFilter(q) && matchServer(q, e)) {
			continue
		}
		key := ""
		if groupBy != "" {
			key, _ = usageGroupKey(groupBy, e)
		}
		for _, p := range r.parts[e.ID] {
			if p.ServerID != e.Host && (selected == nil || selected[p.ServerID]) {
				acc.add(key, p.ServerID, p.Wh)
			}
		}
	}
	return acc.buckets()
}

// memberPartKey is one member part bucket: the groupBy value and the part's
// host.
type memberPartKey struct{ key, host string }

// memberPartAccumulator sums member part energy per memberPartKey, keeping
// the buckets in the order they were first seen.
type memberPartAccumulator struct {
	acc   map[memberPartKey]*GroupBucket
	order []memberPartKey
}

func (a *memberPartAccumulator) add(key, host string, wh float64) {
	id := memberPartKey{key, host}
	b := a.acc[id]
	if b == nil {
		b = &GroupBucket{Key: key, Host: host, MemberParts: true}
		a.acc[id] = b
		a.order = append(a.order, id)
	}
	b.EnergyWh += wh
}

func (a *memberPartAccumulator) buckets() []GroupBucket {
	out := make([]GroupBucket, 0, len(a.order))
	for _, id := range a.order {
		out = append(out, *a.acc[id])
	}
	return out
}

// TimeSeries buckets the events matching q (From/To window + UserID/ScopeAll
// scoping via matchUsage) into a per-bucket activity series. The caller must set
// q.From/q.To; ComputeTimeSeries guards to<=from (a zero q.To < q.From yields a
// non-nil empty Points). Always returns a nil error (an in-memory scan cannot
// fail) — see Query.
func (r *Recorder) TimeSeries(q Query, bucketSecs int) (TimeSeries, error) {
	r.mu.RLock()
	matched := make([]Event, 0, len(r.events))
	for _, e := range r.events {
		if matchUsage(q, e, nil) {
			matched = append(matched, e)
		}
	}
	r.mu.RUnlock()
	return ComputeTimeSeries(matched, q.From, q.To, bucketSecs), nil
}

// matchServer reports whether e satisfies q's server filter (Server,
// ServerExact), matched on the request's own server_name snapshot and host;
// true when q has none.
func matchServer(q Query, e Event) bool {
	if q.Server != "" {
		needle := strings.ToLower(q.Server)
		if !strings.Contains(strings.ToLower(e.ServerName), needle) && !strings.Contains(strings.ToLower(e.Host), needle) {
			return false
		}
	}
	if (q.HasServerExact || q.ServerExact != "") && !strings.EqualFold(e.ServerName, q.ServerExact) {
		return false
	}
	return true
}

// matchUsage reports whether e satisfies q. resolveName, when non-nil, supplies
// the resolved owner name so the Owner filter can match it in addition to
// user_id (the ScopeAll list); pass nil where SQLite would have no users join.
func matchUsage(q Query, e Event, resolveName func(string) string) bool {
	if !q.ScopeAll && e.UserID != q.UserID {
		return false
	}
	if q.HasTokenFilter && e.TokenID != q.TokenID {
		return false
	}
	if q.AccountID != "" && e.AccountID != q.AccountID {
		return false
	}
	if q.HasServiceFilter && e.ServiceID != q.ServiceID {
		return false
	}
	if q.Model != "" && !strings.Contains(strings.ToLower(e.Model), strings.ToLower(q.Model)) {
		return false
	}
	if !matchServer(q, e) {
		return false
	}
	if (q.HasSessionIDExact || q.SessionIDExact != "") && !strings.EqualFold(e.SessionID, q.SessionIDExact) {
		return false
	}
	if (q.HasModelExact || q.ModelExact != "") && !strings.EqualFold(e.Model, q.ModelExact) {
		return false
	}
	// ProjectIDExact: an exact (case-insensitive) drill-down filter (design spec
	// §7/§8), mirroring SessionIDExact/ModelExact -- fires on the presence flag
	// OR a non-empty value, so it can match the EMPTY (no-project) bucket too.
	if (q.HasProjectIDExact || q.ProjectIDExact != "") && !strings.EqualFold(e.ProjectID, q.ProjectIDExact) {
		return false
	}
	// ProjectIDs: the project-scope IN-list applyUsageScope (§8) sets for a
	// non-admin's top-level group-by-project query. nil = no IN-list filter; a
	// non-nil EMPTY slice (a caller who is a member of zero projects) must match
	// ZERO rows rather than being treated as "no filter".
	if q.ProjectIDs != nil {
		if len(q.ProjectIDs) == 0 {
			return false
		}
		matched := false
		for _, id := range q.ProjectIDs {
			if strings.EqualFold(e.ProjectID, id) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	switch q.Status {
	case "error":
		if !IsError(e.Status, e.HTTPStatus) {
			return false
		}
	case "success":
		if IsError(e.Status, e.HTTPStatus) {
			return false
		}
	}
	if q.Q != "" && !usageMatchesText(e, strings.ToLower(q.Q)) {
		return false
	}
	if q.ReqPath != "" && !strings.Contains(strings.ToLower(e.ReqPath), strings.ToLower(q.ReqPath)) {
		return false
	}
	if q.ContentType != "" && !strings.Contains(strings.ToLower(e.ContentType), strings.ToLower(q.ContentType)) {
		return false
	}
	if q.ProviderPath != "" && !strings.Contains(strings.ToLower(e.ProviderPath), strings.ToLower(q.ProviderPath)) {
		return false
	}
	if q.SessionID != "" && !strings.Contains(strings.ToLower(e.SessionID), strings.ToLower(q.SessionID)) {
		return false
	}
	if q.SessionSource != "" && !strings.Contains(strings.ToLower(e.SessionSource), strings.ToLower(q.SessionSource)) {
		return false
	}
	if q.AgentID != "" && !strings.Contains(strings.ToLower(e.AgentID), strings.ToLower(q.AgentID)) {
		return false
	}
	if q.ProviderModel != "" && !strings.Contains(strings.ToLower(e.ProviderModel), strings.ToLower(q.ProviderModel)) {
		return false
	}
	switch q.Stream {
	case "true":
		if !e.Stream {
			return false
		}
	case "false":
		if e.Stream {
			return false
		}
	}
	if q.Owner != "" {
		needle := strings.ToLower(q.Owner)
		match := strings.Contains(strings.ToLower(e.UserID), needle)
		if !match && resolveName != nil {
			match = strings.Contains(strings.ToLower(resolveName(e.UserID)), needle)
		}
		if !match {
			return false
		}
	}
	if !q.From.IsZero() && e.CreatedAt.Before(q.From) {
		return false
	}
	if !q.To.IsZero() && e.CreatedAt.After(q.To) {
		return false
	}
	if !q.TimeFrom.IsZero() && e.CreatedAt.Before(q.TimeFrom) {
		return false
	}
	if !q.TimeTo.IsZero() && e.CreatedAt.After(q.TimeTo) {
		return false
	}
	for id := range NumericColumns {
		v := NumericValue(e, id)
		if minVal, ok := q.NumericMin[id]; ok && v < minVal {
			return false
		}
		if maxVal, ok := q.NumericMax[id]; ok && v > maxVal {
			return false
		}
	}
	return true
}

func usageMatchesText(e Event, needle string) bool {
	return strings.Contains(strings.ToLower(e.ID), needle) ||
		strings.Contains(strings.ToLower(e.Model), needle) ||
		strings.Contains(strings.ToLower(e.RequestedModel), needle) ||
		strings.Contains(strings.ToLower(e.Host), needle) ||
		strings.Contains(strings.ToLower(e.ServerName), needle) ||
		strings.Contains(strings.ToLower(e.TokenName), needle)
}

func sortEvents(events []Event, sortKey, order string) {
	desc := order == "desc"
	sort.SliceStable(events, func(i, j int) bool {
		c := compareUsage(sortKey, events[i], events[j])
		if c == 0 {
			c = cmp.Compare(events[i].ID, events[j].ID)
		}
		if desc {
			return c > 0
		}
		return c < 0
	})
}

func compareUsage(sortKey string, a, b Event) int {
	switch sortKey {
	case "latency_ms":
		return cmp.Compare(a.LatencyMS, b.LatencyMS)
	case "total_tokens":
		return cmp.Compare(a.TotalTokens, b.TotalTokens)
	case "prompt_per_second":
		return cmp.Compare(a.PromptPerSecond, b.PromptPerSecond)
	case "tokens_per_second":
		return cmp.Compare(a.TokensPerSecond, b.TokensPerSecond)
	case "energy_wh":
		return cmp.Compare(a.EnergyWh, b.EnergyWh)
	case "energy_marginal_wh":
		return cmp.Compare(a.EnergyMarginalWh, b.EnergyMarginalWh)
	case "http_status":
		return cmp.Compare(a.HTTPStatus, b.HTTPStatus)
	case "model":
		return cmp.Compare(a.Model, b.Model)
	case "requested_model":
		return cmp.Compare(a.RequestedModel, b.RequestedModel)
	case "server_name":
		return cmp.Compare(a.ServerName, b.ServerName)
	case "token_name":
		return cmp.Compare(a.TokenName, b.TokenName)
	default: // created_at
		return a.CreatedAt.Compare(b.CreatedAt)
	}
}

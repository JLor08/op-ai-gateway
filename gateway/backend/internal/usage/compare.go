// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import "time"

// CompareTTL is how long the simulated API prompt cache keeps a prompt after
// the request that wrote it finished: the API default of Anthropic and OpenAI.
const CompareTTL = 5 * time.Minute

// CompareLatencyMargin is how long a request may run and still have its chain
// predecessor found when the read is bounded in time (CompareChainFrom).
//
// The bound is exact for every request that ran at most this long: such a row
// finished at or after the filter's lower bound, so it started no earlier than
// the bound minus this margin, and a predecessor that finished more than
// CompareTTL before that start only ever yields a cache read of 0. Leaving
// those older chain rows out therefore changes no result, with two
// exceptions:
//
//   - a request that ran longer than this margin gets read 0 instead of its
//     predecessor's prompt;
//   - for overlapping requests that straddle the cutoff, when the true
//     predecessor is left out, an earlier-starting but later-finishing row of
//     the same chain can take its place, which is the documented "overlapping
//     requests count as a continuation" limit.
const CompareLatencyMargin = time.Hour

// CompareChainLookback is how far before the filter's lower created_at bound
// the chain rows are read: CompareTTL plus CompareLatencyMargin.
const CompareChainLookback = CompareTTL + CompareLatencyMargin

// CompareChainFrom is the earliest created_at a chain row needs for the rows q
// selects: q's lower created_at bound (the later of From and TimeFrom) minus
// CompareChainLookback. It is zero when q has no lower bound; the chain read is
// then unbounded and scales with the table (an all-time view).
func CompareChainFrom(q Query) time.Time {
	from := q.From
	if q.TimeFrom.After(from) {
		from = q.TimeFrom
	}
	if from.IsZero() {
		return time.Time{}
	}
	return from.Add(-CompareChainLookback).UTC()
}

// CompareChainSources are the session sources whose session id names one
// conversation. Only their self-hosted rows form compare chains; the other
// sources (a body user field, other clients' metadata, a prompt cache key)
// can join interleaved conversations.
var CompareChainSources = []string{"claude-code", "codex", "chat", "header"}

// CompareGroupByEvent is CompareTokenSums' groupBy for one bucket per event:
// the bucket Key is the event id. It is not a UsageGroups dimension.
const CompareGroupByEvent = "__event__"

// CompareBucket is the token sum of the token-metered rows that share (Key,
// LongContext), with each row's prompt split into input, cache read and cache
// write as the compare model's API would have produced it (CompareSplit).
// LongContext carries the per-row tier decision, so summing rows never moves a
// request across the tier boundary.
type CompareBucket struct {
	Key         string // group value; "" when groupBy == ""
	LongContext bool   // the row's prompt > LongContextPromptTokens
	Requests    int64  // token-metered rows summed
	Estimated   int64  // rows whose split was simulated or derived
	// InputTokens + CacheReadTokens + CacheWriteTokens is the rows' recorded
	// prompt; OutputTokens is as recorded.
	InputTokens, CacheReadTokens, CacheWriteTokens, OutputTokens int64
}

// CompareRowTokens is what CompareSplit reads of a row. Chained is whether the
// row belongs to a compare chain (compareChained).
type CompareRowTokens struct {
	AccountID, BillingUnit            string
	Input, Cached, CacheWrite, Output int64
	Chained                           bool
}

// ComparePrev is a chained row's predecessor in its chain: its prompt and when
// it finished.
type ComparePrev struct {
	Prompt     int64
	FinishedAt time.Time
}

// CompareSplit splits row r's prompt P = Input + Cached + CacheWrite into the
// input, cache read and cache write the compare model's API would have
// produced (input = P - read - write). start is when r started (only read for
// a chained row); prev is r's chain predecessor, nil without one.
//
//   - A non-token row (BillingUnit set) has no split: ok is false.
//   - A vendor row with a recorded cache write keeps the recorded split.
//   - Any other vendor row keeps its recorded (real API) cache read and writes
//     the rest of the prompt; estimated.
//   - A chained self-hosted row reads its predecessor's prompt when it starts
//     no later than CompareTTL after the predecessor finished and its own
//     prompt did not shrink, and reads nothing otherwise; it writes the rest
//     of the prompt; estimated. A row with an empty prompt is never chained
//     (a failed request without usage does not touch the API cache), even
//     when r.Chained says so.
//   - Any other row is plain input.
//
// The SQL store encodes the same rule in CompareTokenSums.
func CompareSplit(r CompareRowTokens, start time.Time, prev *ComparePrev) (input, read, write int64, estimated, ok bool) {
	if r.BillingUnit != BillingUnitTokens {
		return 0, 0, 0, false, false
	}
	prompt := r.Input + r.Cached + r.CacheWrite
	switch {
	case r.AccountID != "" && r.CacheWrite > 0:
		return r.Input, r.Cached, r.CacheWrite, false, true
	case r.AccountID != "":
		return 0, r.Cached, prompt - r.Cached, true, true
	case r.Chained && prompt > 0:
		if prev != nil && start.Sub(prev.FinishedAt) <= CompareTTL && prompt >= prev.Prompt {
			read = prev.Prompt
		}
		return 0, read, prompt - read, true, true
	}
	return prompt, 0, 0, false, true
}

// compareChained reports whether e belongs to a compare chain: a self-hosted
// (no vendor account), token-metered row with a prompt above 0 and a session
// id from one of the CompareChainSources. Its chain is the rows sharing
// newCompareChainKey(e).
func compareChained(e Event) bool {
	if e.AccountID != "" || e.BillingUnit != BillingUnitTokens || e.SessionID == "" ||
		e.InputTokens+e.CachedTokens+e.CacheWriteTokens <= 0 {
		return false
	}
	for _, src := range CompareChainSources {
		if e.SessionSource == src {
			return true
		}
	}
	return false
}

// compareChainKey identifies a chained row's chain: its user, session, agent
// and model (the requested model, else the served one).
type compareChainKey struct {
	user, session, agent, model string
}

func newCompareChainKey(e Event) compareChainKey {
	model := e.RequestedModel
	if model == "" {
		model = e.Model
	}
	return compareChainKey{user: e.UserID, session: e.SessionID, agent: e.AgentID, model: model}
}

// compareEnd is when e finished (CreatedAt), truncated to the millisecond as
// the SQL store reads it (dialect.epochMillisExpr), so both stores order and
// gap chains alike.
func compareEnd(e Event) time.Time {
	return e.CreatedAt.Truncate(time.Millisecond)
}

// compareStart is when e started: it finished at compareEnd after LatencyMS.
func compareStart(e Event) time.Time {
	return compareEnd(e).Add(-time.Duration(e.LatencyMS) * time.Millisecond)
}

// compareRowTokens is e as CompareSplit reads it.
func compareRowTokens(e Event, chained bool) CompareRowTokens {
	return CompareRowTokens{
		AccountID: e.AccountID, BillingUnit: e.BillingUnit,
		Input: int64(e.InputTokens), Cached: int64(e.CachedTokens), CacheWrite: int64(e.CacheWriteTokens),
		Output: int64(e.OutputTokens), Chained: chained,
	}
}

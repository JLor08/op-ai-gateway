// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// Strata is a covered reasoning backend whose mappings carry the built-in
// Strata levels (off, low, medium, high; no default) when no row is on file.
// These are the translate-path half of it: every format, through the whole
// server and the real OpenAI-compatible provider client.

// TestTranslatePathStrataBuiltinMapsTheEffort: with no row, a requested level
// is mapped onto the built-in levels and sent as the top-level reasoning_effort
// (which Strata reads) plus chat_template_kwargs.reasoning_effort, like every
// covered kind: xhigh and max become high, minimal becomes low, a level Strata
// knows is sent as it is. Before Strata was covered, the chat and Anthropic
// efforts were dropped and the Responses one forwarded unmapped.
func TestTranslatePathStrataBuiltinMapsTheEffort(t *testing.T) {
	cases := []struct{ requested, applied string }{
		{"xhigh", "high"},
		{"max", "high"},
		{"low", "low"},
		{"medium", "medium"},
	}
	for _, f := range reasoningFormats {
		for _, tc := range cases {
			t.Run(f.name+"/"+tc.requested, func(t *testing.T) {
				srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderStrata})
				body := sendOne(t, srv, upstream, f.path, f.body(f.effort(tc.requested)))
				requireEffortKeys(t, body, `{"reasoning_effort":"`+tc.applied+`","chat_template_kwargs":{"reasoning_effort":"`+tc.applied+`"}}`)
			})
		}
	}
}

// TestTranslatePathStrataOffSendsEnableThinkingOnly: off (none, or Anthropic
// thinking disabled) is sent to Strata as chat_template_kwargs
// enable_thinking=false alone -- Strata's documented off switch -- with no
// reasoning_effort anywhere: the top-level "none" is llama.cpp's.
func TestTranslatePathStrataOffSendsEnableThinkingOnly(t *testing.T) {
	for _, rq := range []struct{ name, path, body string }{
		{"chat none", "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("none"))},
		// Strata groups none/minimal as one level (no thinking), so minimal
		// is off for it -- not low, as the general mapping rule would give.
		{"chat minimal", "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("minimal"))},
		{"responses minimal", "/v1/responses", reasoningFormats[1].body(reasoningFormats[1].effort("minimal"))},
		{"anthropic minimal", "/v1/messages", reasoningFormats[2].body(reasoningFormats[2].effort("minimal"))},
		{"responses none", "/v1/responses", reasoningFormats[1].body(reasoningFormats[1].effort("none"))},
		{"anthropic thinking disabled", "/v1/messages", reasoningFormats[2].body(`,"thinking":{"type":"disabled"}`)},
	} {
		t.Run(rq.name, func(t *testing.T) {
			srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderStrata})
			body := sendOne(t, srv, upstream, rq.path, rq.body)
			requireEffortKeys(t, body, `{"chat_template_kwargs":{"enable_thinking":false}}`)
		})
	}
}

// TestTranslatePathStrataNoRequestSendsNothing: the built-in setting has no
// default, so a request naming no level sends none and Strata applies its own
// (the model's, or the run config's reasoning_effort).
func TestTranslatePathStrataNoRequestSendsNothing(t *testing.T) {
	for _, f := range reasoningFormats {
		t.Run(f.name, func(t *testing.T) {
			srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderStrata})
			body := sendOne(t, srv, upstream, f.path, f.body(""))
			requireEffortKeys(t, body, `{}`)
		})
	}
}

// TestTranslatePathStrataManualRowWins: an operator's row replaces the
// built-in levels -- its levels and its default both apply.
func TestTranslatePathStrataManualRowWins(t *testing.T) {
	manual := routing.ReasoningSetting{Levels: []string{"low", "high"}, Default: "low", Source: routing.CapabilitySourceManual}
	srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderStrata, reasoning: &manual})
	body := sendOne(t, srv, upstream, "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("medium")))
	requireEffortKeys(t, body, `{"reasoning_effort":"high","chat_template_kwargs":{"reasoning_effort":"high"}}`)

	srv, upstream = newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderStrata, reasoning: &manual})
	body = sendOne(t, srv, upstream, "/v1/chat/completions", reasoningFormats[0].body(""))
	requireEffortKeys(t, body, `{"reasoning_effort":"low","chat_template_kwargs":{"reasoning_effort":"low"}}`)

	none := routing.ReasoningSetting{Levels: []string{}, Source: routing.CapabilitySourceManual}
	srv, upstream = newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderStrata, reasoning: &none})
	body = sendOne(t, srv, upstream, "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("medium")))
	requireEffortKeys(t, body, `{}`)
}

// TestReasoningForStrataBuiltin pins reasoningFor's built-in answer: a Strata
// target (direct, or an agent-launched strata runtime) without a row, or with
// no store or no mapping id to read one by, gets the built-in levels; a row
// wins; a failed read stays not-ok, since it cannot rule out a manual "kein
// Reasoning" row; every other kind's missing row stays not-ok.
func TestReasoningForStrataBuiltin(t *testing.T) {
	ctx := context.Background()
	builtin, _ := routing.BuiltinReasoningForKind(routing.ProviderStrata)
	for name, target := range map[string]routing.Target{
		"direct strata":        {Provider: routing.ProviderStrata, RouteID: reasoningRouteID},
		"agent-managed strata": {Provider: routing.ProviderServerAgent, LiveProgressSpecType: string(routing.RuntimeSpecTypeStrata), RouteID: reasoningRouteID},
	} {
		t.Run(name, func(t *testing.T) {
			for what, srv := range map[string]*Server{
				"no row":   {Routes: &reasoningStoreStub{}},
				"no store": {},
			} {
				rs, ok := srv.reasoningFor(ctx, target)
				if !ok || rs.Source != routing.ReasoningSourceBuiltin || rs.Default != "" || len(rs.Levels) != len(builtin.Levels) {
					t.Fatalf("%s: reasoningFor = %+v, %v; want the built-in Strata levels", what, rs, ok)
				}
			}
			noID := target
			noID.RouteID = ""
			if rs, ok := (&Server{Routes: &reasoningStoreStub{}}).reasoningFor(ctx, noID); !ok || rs.Source != routing.ReasoningSourceBuiltin {
				t.Fatalf("no mapping id: reasoningFor = %+v, %v; want the built-in levels", rs, ok)
			}
			st := &reasoningStoreStub{rows: map[string]routing.ReasoningSetting{reasoningRouteID: qwen4Levels}}
			if rs, ok := (&Server{Routes: st}).reasoningFor(ctx, target); !ok || rs.Default != "high" {
				t.Fatalf("a stored row: reasoningFor = %+v, %v; want the row", rs, ok)
			}
			if _, ok := (&Server{Routes: &reasoningStoreStub{err: errors.New("boom")}}).reasoningFor(ctx, target); ok {
				t.Fatal("a failed read must stay not-ok")
			}
		})
	}
	if _, ok := (&Server{Routes: &reasoningStoreStub{}}).reasoningFor(ctx, routing.Target{Provider: routing.ProviderLlamaCPP, RouteID: reasoningRouteID}); ok {
		t.Fatal("a llama.cpp mapping without a row must stay not-ok")
	}
}

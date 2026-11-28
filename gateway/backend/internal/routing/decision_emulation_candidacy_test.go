// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"testing"
	"time"
)

var (
	emuToken   = auth.Token{ID: "tok_emu", UserID: "usr_emu", Active: true, DecisionsEmulation: true}
	plainToken = auth.Token{ID: "tok_plain", UserID: "usr_plain", Active: true}
)

var emulationNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func TestDecisionEmulationCapableKind(t *testing.T) {
	for kind, want := range map[string]bool{
		ProviderVLLM: true, ProviderLlamaCPP: true, ProviderLlamaSwap: true, ProviderLiteLLM: true, ProviderOllama: true,
		string(RuntimeSpecTypeSGLang): true, string(RuntimeSpecTypeTGI): true, string(RuntimeSpecTypeCustom): true,
		ProviderVllmSR: false, ProviderStrata: false, ProviderStableDiffusionCpp: false, ProviderAudioCpp: false,
		string(RuntimeSpecTypeSGLangOmni): false, ProviderMock: false, ProviderServerAgent: false,
		ProviderVendorOpenAI: false, ProviderVendorAnthropic: false, ProviderVendorOpenAISubscription: false, ProviderVendorGemini: false,
		"": false,
	} {
		if got := DecisionEmulationCapableKind(kind); got != want {
			t.Errorf("DecisionEmulationCapableKind(%q) = %v, want %v", kind, got, want)
		}
	}
}

// An ordinary vllm application whose endpoint mode is emulate, with no
// verdict rows at all, is a candidate for an opted-in token on that endpoint
// and not for any other token (today's answer for an unprobed model).
func TestEmulateOrdinaryApplicationCandidacyFollowsTheToken(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "emu", kind: ProviderVLLM, model: "chat-model", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModeEmulate},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	for _, flavor := range decisionFlavors {
		target, err := r.Resolve(context.Background(), emuToken, decisionRequest("chat-model", flavor))
		if err != nil || target.RouteID != "map_emu" {
			t.Fatalf("%s, opted-in token: Resolve = (%q, %v), want map_emu", flavor, target.RouteID, err)
		}
		if _, err := r.Resolve(context.Background(), plainToken, decisionRequest("chat-model", flavor)); !errors.Is(err, ErrModelNotCapable) {
			t.Fatalf("%s, token without the opt-in: err = %v, want ErrModelNotCapable", flavor, err)
		}
	}
}

// The emulate mode of one endpoint does not open the other: decisions_mode
// emulate with systemone_mode passthrough and no verdict serves /v1/decisions
// only.
func TestEmulateIsPerEndpoint(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "emu", kind: ProviderVLLM, model: "chat-model", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModePassthrough},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	if target, err := r.Resolve(context.Background(), emuToken, decisionRequest("chat-model", APIFlavorOpenAIDecisions)); err != nil || target.RouteID != "map_emu" {
		t.Fatalf("/v1/decisions: Resolve = (%q, %v), want map_emu", target.RouteID, err)
	}
	if _, err := r.Resolve(context.Background(), emuToken, decisionRequest("chat-model", APIFlavorDecisions)); !errors.Is(err, ErrModelNotCapable) {
		t.Fatalf("/v1/systemone (native, no verdict): err = %v, want ErrModelNotCapable", err)
	}
}

// A kind that cannot emulate (vllm_sr) with a stale stored emulate is no
// candidate, even for an opted-in token and even with verdicts on file.
func TestEmulateOnAnIncapableKindIsNoCandidate(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "sr", kind: ProviderVllmSR, model: "sr-model", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModeEmulate, verdicts: []string{CapabilityDecision}},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	for _, flavor := range decisionFlavors {
		if _, err := r.Resolve(context.Background(), emuToken, decisionRequest("sr-model", flavor)); !errors.Is(err, ErrModelNotCapable) {
			t.Fatalf("%s: err = %v, want ErrModelNotCapable", flavor, err)
		}
	}
}

// seedAgentSpec stores a runtime spec of type specType on map_<id> with both
// decision modes set to mode.
func seedAgentSpec(t *testing.T, store *MemoryStore, id string, specType RuntimeSpecType, mode EndpointMode) {
	t.Helper()
	if err := store.UpsertRuntimeSpec(context.Background(), RuntimeSpec{
		ID: "spec_" + id, MappingID: "map_" + id, Type: string(specType),
		APIFlavors: []string{APIFlavorOpenAI, APIFlavorDecisions}, DecisionsMode: mode, SystemOneMode: mode,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSpec %s: %v", id, err)
	}
}

// A server_agent mapping is judged by its spec at candidacy: a vllm spec with
// emulate is a candidate for an opted-in token without a verdict (and for no
// other token); a spec with passthrough and no verdict stays no candidate for
// an opted-in token; and a vllm_sr spec with a stale emulate is none either.
// The application's own modes are set to the opposite so a rule that reads
// the wrong row fails.
func TestEmulateServerAgentIsJudgedBySpec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		specType  RuntimeSpecType
		specMode  EndpointMode
		appMode   EndpointMode
		optedIn   bool
		candidate bool
	}{
		{"vllm spec emulate, opted in", RuntimeSpecTypeVLLM, EndpointModeEmulate, EndpointModePassthrough, true, true},
		{"vllm spec emulate, not opted in", RuntimeSpecTypeVLLM, EndpointModeEmulate, EndpointModePassthrough, false, false},
		{"vllm spec passthrough, opted in, no verdict", RuntimeSpecTypeVLLM, EndpointModePassthrough, EndpointModeEmulate, true, false},
		{"vllm_sr spec emulate, opted in", RuntimeSpecTypeVllmSR, EndpointModeEmulate, EndpointModePassthrough, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := seedDecisionRouteStore(t, emulationNow,
				decisionRouteApp{id: "agent", kind: ProviderServerAgent, model: "agent-model", latency: 100, decisions: tc.appMode, systemOne: tc.appMode},
			)
			seedAgentSpec(t, store, "agent", tc.specType, tc.specMode)
			r := NewResolver(store, func() time.Time { return emulationNow }, nil)
			token := plainToken
			if tc.optedIn {
				token = emuToken
			}
			for _, flavor := range decisionFlavors {
				target, err := r.Resolve(context.Background(), token, decisionRequest("agent-model", flavor))
				switch {
				case tc.candidate && (err != nil || target.RouteID != "map_agent"):
					t.Fatalf("%s: Resolve = (%q, %v), want map_agent", flavor, target.RouteID, err)
				case !tc.candidate && !errors.Is(err, ErrModelNotCapable):
					t.Fatalf("%s: err = %v, want ErrModelNotCapable", flavor, err)
				}
			}
		})
	}
}

// A server_agent mapping whose spec says emulate is no candidate for a token
// without the opt-in even when a (stale) verdict is on file: its route is
// emulate, which that token is refused after resolve.
func TestEmulateServerAgentWithAVerdictIsNoCandidateWithoutTheOptIn(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "agent", kind: ProviderServerAgent, model: "agent-model", latency: 100, decisions: EndpointModeAuto, systemOne: EndpointModePassthrough, verdicts: []string{CapabilityDecision, CapabilityDecisionOpenAI}},
	)
	seedAgentSpec(t, store, "agent", RuntimeSpecTypeVLLM, EndpointModeEmulate)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	for _, flavor := range decisionFlavors {
		if _, err := r.Resolve(context.Background(), plainToken, decisionRequest("agent-model", flavor)); !errors.Is(err, ErrModelNotCapable) {
			t.Fatalf("%s: err = %v, want ErrModelNotCapable", flavor, err)
		}
	}
}

// Review Focus 2: one name served by a native mapping (verdicts yes, auto) and
// an emulating one. A token without the opt-in always gets the native one,
// even though the emulating one is faster; an opted-in token may get either,
// and here the faster emulating one wins the ordinary scoring.
func TestEmulateAndNativeSiblings(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "emu", kind: ProviderVLLM, model: "dec-model", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModeEmulate, verdicts: []string{CapabilityDecision, CapabilityDecisionOpenAI}},
		decisionRouteApp{id: "native", kind: ProviderVLLM, model: "dec-model", latency: 900, decisions: EndpointModeAuto, systemOne: EndpointModeAuto, verdicts: []string{CapabilityDecision, CapabilityDecisionOpenAI}},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	for _, flavor := range decisionFlavors {
		for i := range 10 {
			target, err := r.Resolve(context.Background(), auth.Token{ID: "tok_plain_n", UserID: "usr_plain", Active: true}, decisionRequest("dec-model", flavor))
			if err != nil || target.RouteID != "map_native" {
				t.Fatalf("%s #%d, token without the opt-in: Resolve = (%q, %v), want map_native", flavor, i, target.RouteID, err)
			}
		}
		target, err := r.Resolve(context.Background(), auth.Token{ID: "tok_emu_n", UserID: "usr_emu", Active: true, DecisionsEmulation: true}, decisionRequest("dec-model", flavor))
		if err != nil || target.RouteID != "map_emu" {
			t.Fatalf("%s, opted-in token: Resolve = (%q, %v), want the faster map_emu", flavor, target.RouteID, err)
		}
	}
}

// The server override filters candidates with the same token-aware rule.
func TestEmulateServerOverrideFollowsTheToken(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "emu", kind: ProviderVLLM, model: "chat-model", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModeEmulate},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	for _, flavor := range decisionFlavors {
		req := decisionRequest("chat-model", flavor)
		req.ServerOverrideID = "srv_emu"
		target, err := r.Resolve(context.Background(), emuToken, req)
		if err != nil || target.RouteID != "map_emu" {
			t.Fatalf("%s, opted-in token: Resolve = (%q, %v), want map_emu", flavor, target.RouteID, err)
		}
		if _, err := r.Resolve(context.Background(), plainToken, req); !errors.Is(err, ErrServerOverrideModelUnavailable) {
			t.Fatalf("%s, token without the opt-in: err = %v, want ErrServerOverrideModelUnavailable", flavor, err)
		}
	}
}

// The group member pool filters candidates with the same token-aware rule: a
// first member served only by an emulate mapping is skipped for a token
// without the opt-in and chosen for an opted-in one.
func TestEmulateGroupPoolFollowsTheToken(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "emu", kind: ProviderVLLM, model: "dec-a", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModeEmulate},
		decisionRouteApp{id: "native", kind: ProviderVLLM, model: "dec-b", latency: 900, decisions: EndpointModeAuto, systemOne: EndpointModeAuto, verdicts: []string{CapabilityDecision}},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	r.SetGroupResolver(&fakeGroups{groups: map[string]fakeGroup{
		"dec-group": {members: []GroupMember{
			{ID: "gm_a", GroupID: "grp_dec", MemberGatewayName: "dec-a", Priority: 0},
			{ID: "gm_b", GroupID: "grp_dec", MemberGatewayName: "dec-b", Priority: 1},
		}},
	}})
	for _, flavor := range decisionFlavors {
		target, err := r.Resolve(context.Background(), auth.Token{ID: "tok_g_plain", Active: true}, decisionRequest("dec-group", flavor))
		if err != nil || target.RouteID != "map_native" {
			t.Fatalf("%s, token without the opt-in: Resolve = (%q, %v), want map_native", flavor, target.RouteID, err)
		}
		target, err = r.Resolve(context.Background(), auth.Token{ID: "tok_g_emu", Active: true, DecisionsEmulation: true}, decisionRequest("dec-group", flavor))
		if err != nil || target.RouteID != "map_emu" {
			t.Fatalf("%s, opted-in token: Resolve = (%q, %v), want map_emu", flavor, target.RouteID, err)
		}
	}
}

// The session-pin gate judges a pinned emulate mapping like a fresh candidate.
func TestEmulateAffinityGateFollowsTheToken(t *testing.T) {
	store := seedDecisionRouteStore(t, emulationNow,
		decisionRouteApp{id: "emu", kind: ProviderVLLM, model: "chat-model", latency: 100, decisions: EndpointModeEmulate, systemOne: EndpointModeEmulate},
	)
	r := NewResolver(store, func() time.Time { return emulationNow }, nil)
	app := Application{ID: "app_emu", Type: ProviderVLLM, DecisionsMode: EndpointModeEmulate, SystemOneMode: EndpointModeEmulate}
	required := []string{CapabilityAnyDecision}
	for _, flavor := range decisionFlavors {
		if _, ok := r.affinityCapabilityVerdict(context.Background(), "map_emu", app, required, flavor, true); !ok {
			t.Errorf("%s: an opted-in token was refused the pinned emulate mapping", flavor)
		}
		if _, ok := r.affinityCapabilityVerdict(context.Background(), "map_emu", app, required, flavor, false); ok {
			t.Errorf("%s: a token without the opt-in passed the gate on a pinned emulate mapping", flavor)
		}
	}
}

// The listings' served rule treats an emulate endpoint as served only when
// emulation is allowed (an opted-in token) and the effective kind can emulate:
// the application type for an ordinary application, the spec type for a
// server_agent mapping with a spec.
func TestMappingServesDecisionEndpointEmulate(t *testing.T) {
	flavors := []string{APIFlavorOpenAI, APIFlavorDecisions}
	vllm := Application{Type: ProviderVLLM, APIFlavors: flavors, SystemOneMode: EndpointModeEmulate, DecisionsMode: EndpointModeEmulate}
	sr := Application{Type: ProviderVllmSR, APIFlavors: flavors, SystemOneMode: EndpointModeEmulate, DecisionsMode: EndpointModeEmulate}
	agent := Application{Type: ProviderServerAgent, APIFlavors: flavors, SystemOneMode: EndpointModePassthrough, DecisionsMode: EndpointModePassthrough}
	vllmSpec := RuntimeSpec{Type: string(RuntimeSpecTypeVLLM), APIFlavors: flavors, SystemOneMode: EndpointModeEmulate, DecisionsMode: EndpointModeEmulate}
	srSpec := vllmSpec
	srSpec.Type = string(RuntimeSpecTypeVllmSR)
	for _, tc := range []struct {
		name    string
		app     Application
		eff     EffectiveSpecFields
		capable bool
	}{
		{"vllm application", vllm, EffectiveFields(vllm, RuntimeSpec{}, false), true},
		{"vllm_sr application", sr, EffectiveFields(sr, RuntimeSpec{}, false), false},
		{"server_agent vllm spec", agent, EffectiveFields(agent, vllmSpec, true), true},
		{"server_agent vllm_sr spec", agent, EffectiveFields(agent, srSpec, true), false},
	} {
		for _, flavor := range decisionFlavors {
			if got := MappingServesDecisionEndpoint(tc.app, tc.eff, flavor, true); got != tc.capable {
				t.Errorf("%s, %s, emulation allowed: served = %v, want %v", tc.name, flavor, got, tc.capable)
			}
			if MappingServesDecisionEndpoint(tc.app, tc.eff, flavor, false) {
				t.Errorf("%s, %s, emulation not allowed: served", tc.name, flavor)
			}
		}
		if got := MappingServesAPIFlavor(tc.app, tc.eff, APIFlavorDecisions, true); got != tc.capable {
			t.Errorf("%s: MappingServesAPIFlavor(decisions, allowed) = %v, want %v", tc.name, got, tc.capable)
		}
		if MappingServesAPIFlavor(tc.app, tc.eff, APIFlavorDecisions, false) {
			t.Errorf("%s: MappingServesAPIFlavor(decisions, not allowed) = true", tc.name)
		}
	}
}

// specErrStore is fixedCapsStore whose runtime-spec read fails.
type specErrStore struct {
	fixedCapsStore
}

var errSpecRead = errors.New("spec read failed")

func (specErrStore) RuntimeSpecByMapping(context.Context, string) (RuntimeSpec, bool, error) {
	return RuntimeSpec{}, false, errSpecRead
}

func (s specErrStore) MappingCapabilities(_ context.Context, mappingID string) ([]CapabilityRow, error) {
	return s.caps[mappingID], nil
}

// A server_agent candidate of a decision request whose runtime spec cannot be
// read fails closed: filterCapable returns the error (as for a capability-read
// error), and the session pin's affinity verdict is not satisfied, for an
// opted-in token as for any other, verdicts on file or not.
func TestEmulateServerAgentSpecReadErrorFailsClosed(t *testing.T) {
	rows := []CapabilityRow{{Capability: CapabilityDecision, Verdict: CapabilityYes}}
	store := specErrStore{fixedCapsStore{caps: map[string][]CapabilityRow{"agent": rows}}}
	r := NewResolver(store, time.Now, nil)
	app := Application{ID: "app_agent", Type: ProviderServerAgent, DecisionsMode: EndpointModeEmulate, SystemOneMode: EndpointModeEmulate}
	cand := MappingCandidate{Server: AIServer{ID: "srv_agent"}, Application: app, Mapping: ModelMapping{ID: "agent"}}
	for _, flavor := range decisionFlavors {
		got, err := r.filterCapable(context.Background(), []MappingCandidate{cand}, []string{CapabilityAnyDecision}, flavor, true)
		if !errors.Is(err, errSpecRead) || got != nil {
			t.Fatalf("%s: filterCapable = (%v, %v), want the spec-read error and no candidate", flavor, got, err)
		}
		if _, satisfied := r.affinityCapabilityVerdict(context.Background(), "agent", app, []string{CapabilityAnyDecision}, flavor, true); satisfied {
			t.Fatalf("%s: affinity verdict satisfied, want not satisfied on a spec-read error", flavor)
		}
	}
}

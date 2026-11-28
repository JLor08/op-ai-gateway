// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

// The stored emulate mode of the two decision endpoints (#380 part 2): the
// validators, the save guards, the mapping DTO and the token-aware listings.

// Create and update accept emulate on both decision modes for a capable type,
// and the responses/messages modes keep rejecting it.
func TestApplicationDecisionModesAcceptEmulate(t *testing.T) {
	ctx := context.Background()
	svc, _, serverID := decisionModesFixture(t)
	port := 8500
	for _, kind := range []string{routing.ProviderVLLM, routing.ProviderLlamaCPP, routing.ProviderLlamaSwap, routing.ProviderLiteLLM, routing.ProviderOllama} {
		port++
		dto, err := svc.CreateApplication(ctx, ownerToken(), serverID, CreateApplicationRequest{
			Type: kind, Port: port, Scheme: "http", DecisionsMode: "emulate", SystemOneMode: "emulate",
		})
		if err != nil || dto.DecisionsMode != "emulate" || dto.SystemOneMode != "emulate" {
			t.Fatalf("create %s emulate: %+v, %v", kind, dto, err)
		}
	}
	app, err := svc.CreateApplication(ctx, ownerToken(), serverID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8520, Scheme: "http"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{DecisionsMode: strPtr("emulate")})
	if err != nil || got.DecisionsMode != "emulate" || got.SystemOneMode != "auto" {
		t.Fatalf("update decisions emulate: %+v, %v", got, err)
	}
	got, err = svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{SystemOneMode: strPtr("emulate")})
	if err != nil || got.DecisionsMode != "emulate" || got.SystemOneMode != "emulate" {
		t.Fatalf("update systemone emulate: %+v, %v", got, err)
	}

	for name, req := range map[string]CreateApplicationRequest{
		"responses emulate": {ResponsesMode: "emulate"},
		"messages emulate":  {MessagesMode: "emulate"},
	} {
		req.Type, req.Port, req.Scheme = routing.ProviderVLLM, 8530, "http"
		if _, err := svc.CreateApplication(ctx, ownerToken(), serverID, req); !errors.Is(err, ErrApplicationEndpointModeInvalid) {
			t.Errorf("create %s: err = %v, want ErrApplicationEndpointModeInvalid", name, err)
		}
	}
	for name, req := range map[string]UpdateApplicationRequest{
		"responses emulate": {ResponsesMode: strPtr("emulate")},
		"messages emulate":  {MessagesMode: strPtr("emulate")},
	} {
		if _, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, req); !errors.Is(err, ErrApplicationEndpointModeInvalid) {
			t.Errorf("update %s: err = %v, want ErrApplicationEndpointModeInvalid", name, err)
		}
	}
}

// An incapable type refuses emulate: 400 decision_emulation_unsupported when the
// request supplies the type (create, update with type), 409
// decision_emulation_conflict when the stored type is kept; nothing is written.
func TestApplicationDecisionEmulationTypeGuard(t *testing.T) {
	ctx := context.Background()
	svc, _, serverID := decisionModesFixture(t)
	port := 8600
	for _, kind := range []string{routing.ProviderVllmSR, routing.ProviderStrata, routing.ProviderStableDiffusionCpp, routing.ProviderAudioCpp} {
		for _, field := range []string{"decisions", "systemone", "both"} {
			port += 2
			create := CreateApplicationRequest{Type: kind, Port: port, Scheme: "http"}
			update := UpdateApplicationRequest{}
			if field != "systemone" {
				create.DecisionsMode, update.DecisionsMode = "emulate", strPtr("emulate")
			}
			if field != "decisions" {
				create.SystemOneMode, update.SystemOneMode = "emulate", strPtr("emulate")
			}
			if _, err := svc.CreateApplication(ctx, ownerToken(), serverID, create); !errors.Is(err, ErrApplicationDecisionEmulationUnsupported) {
				t.Fatalf("create %s %s emulate: %v, want unsupported", kind, field, err)
			}
			app, err := svc.CreateApplication(ctx, ownerToken(), serverID, CreateApplicationRequest{Type: kind, Port: port + 1, Scheme: "http"})
			if err != nil {
				t.Fatalf("create %s: %v", kind, err)
			}
			if _, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, update); !errors.Is(err, ErrApplicationDecisionEmulationConflict) {
				t.Fatalf("update stored %s %s emulate: %v, want conflict", kind, field, err)
			}
			update.Type = strPtr(kind)
			if _, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, update); !errors.Is(err, ErrApplicationDecisionEmulationUnsupported) {
				t.Fatalf("update with type %s %s emulate: %v, want unsupported", kind, field, err)
			}
			got, err := svc.GetApplication(ctx, ownerToken(), app.ID)
			if err != nil || got.DecisionsMode != "auto" || got.SystemOneMode != "auto" {
				t.Fatalf("after refusals: %+v, %v", got, err)
			}
		}
	}
	// Retyping a capable application to an incapable type with an emulate in the
	// same request is the request's own type: 400.
	vllm, err := svc.CreateApplication(ctx, ownerToken(), serverID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8690, Scheme: "http"})
	if err != nil {
		t.Fatalf("create vllm: %v", err)
	}
	if _, err := svc.UpdateApplication(ctx, ownerToken(), vllm.ID, UpdateApplicationRequest{Type: strPtr(routing.ProviderVllmSR), SystemOneMode: strPtr("emulate")}); !errors.Is(err, ErrApplicationDecisionEmulationUnsupported) {
		t.Fatalf("retype with emulate: %v, want unsupported", err)
	}
}

// The server_agent APPLICATION type itself refuses emulate (409 on the stored
// type): emulate on an agent-launched model is set on its runtime spec, where
// the effective kind is known.
func TestServerAgentApplicationRefusesEmulate(t *testing.T) {
	ctx := context.Background()
	svc, _, app, _ := liveTimingsSpecFixture(t)
	for name, req := range map[string]UpdateApplicationRequest{
		"decisions": {DecisionsMode: strPtr("emulate")},
		"systemone": {SystemOneMode: strPtr("emulate")},
	} {
		if _, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, req); !errors.Is(err, ErrApplicationDecisionEmulationConflict) {
			t.Errorf("%s: err = %v, want ErrApplicationDecisionEmulationConflict", name, err)
		}
	}
	if err := refuseIncapableDecisionEmulation(routing.EndpointModeEmulate, "", routing.ProviderServerAgent, "an application of type", ErrApplicationDecisionEmulationUnsupported); !errors.Is(err, ErrApplicationDecisionEmulationUnsupported) {
		t.Fatalf("guard on server_agent: %v, want unsupported", err)
	}
}

// A retype to an incapable type resets a stored emulate to auto (both modes);
// a retype to another capable type keeps it.
func TestApplicationRetypeResetsEmulate(t *testing.T) {
	ctx := context.Background()
	svc, _, serverID := decisionModesFixture(t)
	app, err := svc.CreateApplication(ctx, ownerToken(), serverID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8700, Scheme: "http", DecisionsMode: "emulate", SystemOneMode: "emulate",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	kept, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{Type: strPtr(routing.ProviderOllama)})
	if err != nil || kept.DecisionsMode != "emulate" || kept.SystemOneMode != "emulate" {
		t.Fatalf("retype to ollama keeps emulate: %+v, %v", kept, err)
	}
	reset, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{Type: strPtr(routing.ProviderVllmSR)})
	if err != nil || reset.DecisionsMode != "auto" || reset.SystemOneMode != "auto" {
		t.Fatalf("retype to vllm_sr resets emulate: %+v, %v", reset, err)
	}
}

// A runtime spec accepts emulate on a chat engine and refuses it (400
// runtime_spec.decision_emulation_unsupported) on an effective type that
// cannot emulate, an sglang omni server selected by its args included.
func TestRuntimeSpecDecisionEmulationGuard(t *testing.T) {
	ctx := context.Background()
	svc, _, _, newMapping := liveTimingsSpecFixture(t)
	for name, r := range map[string]PutRuntimeSpecRequest{
		"vllm_sr explicit":       {Binary: "/x/server", Type: "vllm_sr", DecisionsMode: "emulate"},
		"sd-server detected":     {Binary: "/usr/local/bin/sd-server", SystemOneMode: "emulate"},
		"sglang omni by args":    {Binary: "/usr/local/bin/sglang", Args: []string{"serve", "--model-type", "omni"}, DecisionsMode: "emulate"},
		"sglang_omni explicit":   {Binary: "/x/server", Type: "sglang_omni", SystemOneMode: "emulate"},
		"vllm_sr both modes set": {Binary: "/x/server", Type: "vllm_sr", DecisionsMode: "emulate", SystemOneMode: "emulate"},
	} {
		if _, err := svc.PutRuntimeSpec(ctx, ownerToken(), newMapping("emu-"+strings.ReplaceAll(name, " ", "")), r); !errors.Is(err, ErrRuntimeSpecDecisionEmulationUnsupported) {
			t.Errorf("%s: err = %v, want ErrRuntimeSpecDecisionEmulationUnsupported", name, err)
		}
	}
	for name, r := range map[string]PutRuntimeSpecRequest{
		"vllm":               {Binary: "/usr/local/bin/vllm", Type: "vllm", DecisionsMode: "emulate", SystemOneMode: "emulate"},
		"llama_cpp detected": {Binary: "/usr/local/bin/llama-server", DecisionsMode: "emulate", SystemOneMode: "emulate"},
		"sglang":             {Binary: "/usr/local/bin/sglang", Type: "sglang", DecisionsMode: "emulate"},
		"ollama":             {Binary: "/usr/local/bin/ollama", Type: "ollama", SystemOneMode: "emulate"},
	} {
		dto, err := svc.PutRuntimeSpec(ctx, ownerToken(), newMapping("emu-ok-"+strings.ReplaceAll(name, " ", "")), r)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if r.DecisionsMode != "" && dto.DecisionsMode != "emulate" || r.SystemOneMode != "" && dto.SystemOneMode != "emulate" {
			t.Errorf("%s: stored %q/%q, want emulate where sent", name, dto.DecisionsMode, dto.SystemOneMode)
		}
	}
}

// The mapping DTO reports an emulate route as "emulate", without a verdict, on
// a capable kind, and no route for a stale emulate on an incapable one.
func TestMappingDTOEmulateRoute(t *testing.T) {
	app := func(kind string, decisions, systemOne routing.EndpointMode) routing.Application {
		return routing.Application{Type: kind, APIFlavors: []string{routing.APIFlavorDecisions}, DecisionsMode: decisions, SystemOneMode: systemOne}
	}
	for _, tc := range []struct {
		name                string
		app                 routing.Application
		spec                routing.RuntimeSpec
		hasSpec             bool
		wantDecisions, want string
	}{
		{"vllm both emulate", app(routing.ProviderVLLM, routing.EndpointModeEmulate, routing.EndpointModeEmulate), routing.RuntimeSpec{}, false, "emulate", "emulate"},
		{"ollama decisions emulate", app(routing.ProviderOllama, routing.EndpointModeEmulate, routing.EndpointModeAuto), routing.RuntimeSpec{}, false, "emulate", ""},
		{"vllm_sr stale emulate", app(routing.ProviderVllmSR, routing.EndpointModeEmulate, routing.EndpointModeEmulate), routing.RuntimeSpec{}, false, "", ""},
		{
			"server_agent vllm spec emulate", app(routing.ProviderServerAgent, routing.EndpointModeAuto, routing.EndpointModeAuto),
			routing.RuntimeSpec{Type: "vllm", APIFlavors: []string{routing.APIFlavorDecisions}, DecisionsMode: routing.EndpointModeEmulate, SystemOneMode: routing.EndpointModeEmulate},
			true, "emulate", "emulate",
		},
		{"server_agent without spec, stale emulate", app(routing.ProviderServerAgent, routing.EndpointModeEmulate, routing.EndpointModeEmulate), routing.RuntimeSpec{}, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dto := mappingDTO(routing.ModelMapping{ID: "m"}, nil, effectiveFlavorMarkers(tc.app, tc.spec, tc.hasSpec))
			if dto.DecisionsRoute != tc.wantDecisions || dto.SystemOneRoute != tc.want {
				t.Fatalf("routes = decisions %q systemone %q, want %q / %q", dto.DecisionsRoute, dto.SystemOneRoute, tc.wantDecisions, tc.want)
			}
		})
	}
}

// seedEmulationListing stores, on rs, an active vllm application with the
// openai and decisions flavors and the given decision modes, and one mapping
// gateway with no verdict rows.
func seedEmulationListing(t *testing.T, rs *routing.MemoryStore, gateway string, decisions, systemOne routing.EndpointMode) {
	t.Helper()
	ctx := context.Background()
	srv, appID, mapID := "srv_"+gateway, "app_"+gateway, "map_"+gateway
	if err := rs.CreateAIServer(ctx, routing.AIServer{ID: srv, Name: srv, Domain: srv + ".test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatal(err)
	}
	if err := rs.CreateApplication(ctx, routing.Application{ID: appID, ServerID: srv, Type: routing.ProviderVLLM, Port: 8000, Scheme: "http", APIFlavors: []string{routing.APIFlavorDecisions}, SystemOneMode: systemOne, DecisionsMode: decisions, Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatal(err)
	}
	if err := rs.CreateMapping(ctx, routing.ModelMapping{ID: mapID, ApplicationID: appID, GatewayModelName: gateway, AppModelName: gateway, Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatal(err)
	}
}

// Models(ctx, token) lists an emulate mapping's decisions flavor and its
// Decision flag (System One emulate) for an opted-in token only; the
// unknown-model redirect's offering (ModelOfferingFor) names it as Callable
// and Capable for the endpoint it emulates, again only for an opted-in token.
func TestEmulateListingsFollowTheToken(t *testing.T) {
	rs := routing.NewMemoryStore()
	seedEmulationListing(t, rs, "emu-both", routing.EndpointModeEmulate, routing.EndpointModeEmulate)
	seedEmulationListing(t, rs, "emu-dec", routing.EndpointModeEmulate, routing.EndpointModeAuto)
	seedEmulationListing(t, rs, "emu-s1", routing.EndpointModeDisabled, routing.EndpointModeEmulate)
	svc := offerSvc(rs, nil)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		token auth.Token
		optIn bool
	}{
		{"opted in", auth.Token{UserID: "usr_1", DecisionsEmulation: true}, true},
		{"not opted in", auth.Token{UserID: "usr_1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byID := modelsByID(svc.Models(ctx, tc.token))
			// emu-dec's systemone mode is auto, which the flavor half serves
			// for every token (its missing verdict only keeps Decision off).
			listed := map[string]bool{"emu-both": tc.optIn, "emu-dec": true, "emu-s1": tc.optIn}
			for name, wantDecision := range map[string]bool{"emu-both": tc.optIn, "emu-dec": false, "emu-s1": tc.optIn} {
				m := byID[name]
				if got := slices.Contains(m.Flavors, routing.APIFlavorDecisions); got != listed[name] {
					t.Errorf("%s flavors = %v, want decisions listed = %v", name, m.Flavors, listed[name])
				}
				if m.Decision != wantDecision {
					t.Errorf("%s decision = %v, want %v", name, m.Decision, wantDecision)
				}
				if m.DecisionOpenAI {
					t.Errorf("%s decision_openai = true, want false (no native verdict)", name)
				}
			}
			// emulated: the endpoint's mode is emulate (callable and capable
			// only for an opted-in token); for emu-dec on /v1/systemone the
			// mode is auto without a verdict (callable for all, capable for none).
			for _, rc := range []struct {
				requestFlavor string
				emulated      map[string]bool
			}{
				{routing.APIFlavorOpenAIDecisions, map[string]bool{"emu-both": true, "emu-dec": true, "emu-s1": false}},
				{routing.APIFlavorDecisions, map[string]bool{"emu-both": true, "emu-s1": true}},
			} {
				off := svc.ModelOfferingFor(ctx, tc.token, rc.requestFlavor, []string{routing.CapabilityAnyDecision})
				for name, emulated := range rc.emulated {
					want := emulated && tc.optIn
					if _, ok := off.Callable[name]; ok != want {
						t.Errorf("%s %s callable = %v, want %v", rc.requestFlavor, name, ok, want)
					}
					if _, ok := off.Capable[name]; ok != want {
						t.Errorf("%s %s capable = %v, want %v", rc.requestFlavor, name, ok, want)
					}
				}
				if rc.requestFlavor == routing.APIFlavorDecisions {
					_, callable := off.Callable["emu-dec"]
					_, capable := off.Capable["emu-dec"]
					if !callable || capable {
						t.Errorf("systemone emu-dec callable = %v capable = %v, want callable, not capable", callable, capable)
					}
				}
			}
			s1 := svc.ModelOfferingFor(ctx, tc.token, routing.APIFlavorDecisions, []string{routing.CapabilityDecision})
			if _, ok := s1.Capable["emu-s1"]; ok != tc.optIn {
				t.Errorf("systemone decision capable emu-s1 = %v, want %v", ok, tc.optIn)
			}
		})
	}
}

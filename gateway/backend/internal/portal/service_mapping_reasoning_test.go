// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
	"time"
)

// reasoningTestFixture is one server and one application of appType over a
// fresh MemoryStore the test can read back from.
type reasoningTestFixture struct {
	svc    *Service
	routes *routing.MemoryStore
	appID  string
	now    time.Time
}

func newReasoningTestFixture(t *testing.T, appType string) reasoningTestFixture {
	t.Helper()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	routes := routing.NewMemoryStore()
	svc := newServerTestServiceWithRoutes(t, now, routes)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID,
		CreateApplicationRequest{Type: appType, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	return reasoningTestFixture{svc: svc, routes: routes, appID: app.ID, now: now}
}

func (f reasoningTestFixture) createMapping(t *testing.T, name string, reasoning *MappingReasoningInput) ModelMappingDTO {
	t.Helper()
	dto, err := f.svc.CreateMapping(context.Background(), ownerToken(), f.appID, CreateMappingRequest{
		GatewayModelName: name, AppModelName: name + "-up", Reasoning: reasoning,
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	return dto
}

func (f reasoningTestFixture) storedReasoning(t *testing.T, mappingID string) (routing.ReasoningSetting, bool) {
	t.Helper()
	rs, ok, err := f.routes.MappingReasoning(context.Background(), mappingID)
	if err != nil {
		t.Fatalf("MappingReasoning: %v", err)
	}
	return rs, ok
}

func TestCreateMappingWithManualReasoning(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderLlamaCPP)
	dto := f.createMapping(t, "qwen", &MappingReasoningInput{
		Mode: "levels", Levels: []string{"off", "low", "high", "xhigh"}, Default: "high",
	})

	rs, ok := f.storedReasoning(t, dto.ID)
	if !ok {
		t.Fatal("no reasoning row stored for a create with mode levels")
	}
	if !slices.Equal(rs.Levels, []string{"off", "low", "high", "xhigh"}) || rs.Default != "high" || rs.Source != routing.CapabilitySourceManual {
		t.Fatalf("stored reasoning = %+v, want manual off/low/high/xhigh default high", rs)
	}
	if dto.Reasoning == nil {
		t.Fatal("create response carries no reasoning")
	}
	if !slices.Equal(dto.Reasoning.Levels, rs.Levels) || dto.Reasoning.Default != "high" || dto.Reasoning.Source != routing.CapabilitySourceManual {
		t.Fatalf("create response reasoning = %+v, want the stored row", dto.Reasoning)
	}
	if dto.Reasoning.CheckedAt == nil || !dto.Reasoning.CheckedAt.Equal(f.now) {
		t.Fatalf("create response checked_at = %v, want %v", dto.Reasoning.CheckedAt, f.now)
	}

	// A create without the field writes nothing and reports nothing.
	plain := f.createMapping(t, "plain", nil)
	if _, ok := f.storedReasoning(t, plain.ID); ok {
		t.Fatal("a create without reasoning stored a row")
	}
	if plain.Reasoning != nil {
		t.Fatalf("a create without reasoning reports %+v, want nil", plain.Reasoning)
	}
}

// A manual row's default is optional ("Wie Vorlage (nicht gesetzt)"): levels
// without a default are stored and reported with an empty default, so a
// request naming no effort sends none.
func TestCreateMappingWithManualLevelsWithoutDefault(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderLlamaCPP)
	dto := f.createMapping(t, "qwen", &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}})
	rs, ok := f.storedReasoning(t, dto.ID)
	if !ok || !slices.Equal(rs.Levels, []string{"low", "high"}) || rs.Default != "" || rs.Source != routing.CapabilitySourceManual {
		t.Fatalf("stored reasoning = %+v (ok %v), want manual low/high without a default", rs, ok)
	}
	if dto.Reasoning == nil || dto.Reasoning.Default != "" || !slices.Equal(dto.Reasoning.Levels, []string{"low", "high"}) {
		t.Fatalf("create response reasoning = %+v, want low/high without a default", dto.Reasoning)
	}
}

func TestUpdateMappingReasoningAutoDeletesRow(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderVLLM)
	dto := f.createMapping(t, "m", &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}, Default: "low"})

	// An update WITHOUT the field leaves the row untouched and still reports it.
	ctxSize := 8192
	untouched, err := f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{ContextSize: &ctxSize})
	if err != nil {
		t.Fatalf("UpdateMapping (no reasoning): %v", err)
	}
	if _, ok := f.storedReasoning(t, dto.ID); !ok {
		t.Fatal("an update without reasoning deleted the row")
	}
	if untouched.Reasoning == nil || !slices.Equal(untouched.Reasoning.Levels, []string{"low", "high"}) {
		t.Fatalf("update response reasoning = %+v, want the stored row", untouched.Reasoning)
	}

	updated, err := f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{
		Reasoning: &MappingReasoningInput{Mode: "auto"},
	})
	if err != nil {
		t.Fatalf("UpdateMapping (auto): %v", err)
	}
	if _, ok := f.storedReasoning(t, dto.ID); ok {
		t.Fatal("mode auto left the row in place")
	}
	if updated.Reasoning != nil {
		t.Fatalf("update response after auto = %+v, want nil", updated.Reasoning)
	}
}

func TestUpdateMappingReasoningNoneStoresEmpty(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderLlamaSwap)
	dto := f.createMapping(t, "m", nil)
	// A probed row first, so "kein Reasoning" visibly replaces it.
	if err := f.routes.UpsertMappingReasoning(context.Background(), dto.ID, routing.ReasoningSetting{
		Levels: []string{"low", "medium", "high"}, Default: "medium",
		Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: f.now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed probed row: %v", err)
	}

	updated, err := f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{
		// levels and default are read for mode levels only.
		Reasoning: &MappingReasoningInput{Mode: "none", Levels: []string{"high"}, Default: "high"},
	})
	if err != nil {
		t.Fatalf("UpdateMapping (none): %v", err)
	}
	rs, ok := f.storedReasoning(t, dto.ID)
	if !ok {
		t.Fatal("mode none stored no row")
	}
	if len(rs.Levels) != 0 || rs.Default != "" || rs.Source != routing.CapabilitySourceManual {
		t.Fatalf("stored reasoning = %+v, want manual with empty levels and default", rs)
	}
	if updated.Reasoning == nil || len(updated.Reasoning.Levels) != 0 || updated.Reasoning.Source != routing.CapabilitySourceManual {
		t.Fatalf("update response reasoning = %+v, want manual with empty levels", updated.Reasoning)
	}
	if updated.Reasoning.Levels == nil {
		t.Fatal("update response levels is nil, want an empty array on the wire")
	}
}

func TestMappingReasoningInvalidRejected(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderLlamaCPP)
	dto := f.createMapping(t, "m", &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}, Default: "high"})

	for _, tc := range []struct {
		name  string
		input MappingReasoningInput
		want  error
	}{
		{"order", MappingReasoningInput{Mode: "levels", Levels: []string{"high", "low"}, Default: "high"}, routing.ErrReasoningLevelOrder},
		{"duplicate", MappingReasoningInput{Mode: "levels", Levels: []string{"low", "low"}, Default: "low"}, routing.ErrReasoningLevelOrder},
		{"unknown level", MappingReasoningInput{Mode: "levels", Levels: []string{"low", "turbo"}, Default: "low"}, routing.ErrReasoningLevelInvalid},
		{"default not offered", MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}, Default: "medium"}, routing.ErrReasoningDefaultInvalid},
		{"off only", MappingReasoningInput{Mode: "levels", Levels: []string{"off"}, Default: "off"}, routing.ErrReasoningOffOnly},
		{"levels mode without levels", MappingReasoningInput{Mode: "levels"}, ErrMappingReasoningLevelsRequired},
		{"unknown mode", MappingReasoningInput{Mode: "manual"}, ErrMappingReasoningModeInvalid},
		{"empty mode", MappingReasoningInput{}, ErrMappingReasoningModeInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.input
			_, err := f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{Reasoning: &input})
			if !errors.Is(err, tc.want) {
				t.Fatalf("update err = %v, want %v", err, tc.want)
			}
			var verr *routing.ReasoningValidationError
			if !errors.As(err, &verr) || verr.Message == "" {
				t.Fatalf("update err = %v, want a *routing.ReasoningValidationError with a German message", err)
			}
			rs, ok := f.storedReasoning(t, dto.ID)
			if !ok || !slices.Equal(rs.Levels, []string{"low", "high"}) || rs.Default != "high" {
				t.Fatalf("stored reasoning after a rejected update = %+v (ok %v), want it unchanged", rs, ok)
			}

			// The same input on a create is refused before anything is written.
			_, err = f.svc.CreateMapping(context.Background(), ownerToken(), f.appID, CreateMappingRequest{
				GatewayModelName: "new-" + tc.name, AppModelName: "x", Reasoning: &input,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("create err = %v, want %v", err, tc.want)
			}
			list, err := f.svc.ListMappings(context.Background(), ownerToken(), f.appID)
			if err != nil {
				t.Fatalf("ListMappings: %v", err)
			}
			if len(list.Data) != 1 {
				t.Fatalf("a rejected create left %d mappings, want 1", len(list.Data))
			}
		})
	}
}

func TestMappingReasoningUncoveredKindRejected(t *testing.T) {
	for _, appType := range []string{routing.ProviderOllama, routing.ProviderLiteLLM, routing.ProviderServerAgent} {
		t.Run(appType, func(t *testing.T) {
			f := newReasoningTestFixture(t, appType)
			input := &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}, Default: "high"}
			_, err := f.svc.CreateMapping(context.Background(), ownerToken(), f.appID, CreateMappingRequest{
				GatewayModelName: "g", AppModelName: "a", Reasoning: input,
			})
			if !errors.Is(err, ErrMappingReasoningUnsupportedKind) {
				t.Fatalf("create err = %v, want ErrMappingReasoningUnsupportedKind", err)
			}
			dto := f.createMapping(t, "g", nil)
			for _, mode := range []string{"levels", "none"} {
				in := *input
				in.Mode = mode
				_, err = f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{Reasoning: &in})
				if !errors.Is(err, ErrMappingReasoningUnsupportedKind) {
					t.Fatalf("update mode %s err = %v, want ErrMappingReasoningUnsupportedKind", mode, err)
				}
			}
			if _, ok := f.storedReasoning(t, dto.ID); ok {
				t.Fatal("a refused reasoning input stored a row")
			}
		})
	}

	// A server_agent mapping whose runtime spec is a covered type is covered.
	f := newReasoningTestFixture(t, routing.ProviderServerAgent)
	dto := f.createMapping(t, "agent-llama", nil)
	if err := f.routes.UpsertRuntimeSpec(context.Background(), routing.RuntimeSpec{
		ID: "spec_agent_llama", MappingID: dto.ID, Type: string(routing.RuntimeSpecTypeLlamaCpp), Binary: "/opt/llama-server",
	}); err != nil {
		t.Fatalf("UpsertRuntimeSpec: %v", err)
	}
	updated, err := f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{
		Reasoning: &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}, Default: "high"},
	})
	if err != nil {
		t.Fatalf("update a llama_cpp-spec server_agent mapping: %v", err)
	}
	if updated.Reasoning == nil || updated.Reasoning.Source != routing.CapabilitySourceManual {
		t.Fatalf("update response reasoning = %+v, want the manual row", updated.Reasoning)
	}
}

// TestMappingReasoningAutoClearsOnUncoveredKind pins that clearing is never
// refused: a row left behind after a mapping's kind changed away from a
// covered one (seeded straight into the store here) is removed by mode auto
// on an uncovered kind, with a 200 and no reasoning in the response.
func TestMappingReasoningAutoClearsOnUncoveredKind(t *testing.T) {
	for _, appType := range []string{routing.ProviderOllama, routing.ProviderServerAgent} {
		t.Run(appType, func(t *testing.T) {
			f := newReasoningTestFixture(t, appType)
			dto := f.createMapping(t, "stale", nil)
			if err := f.routes.UpsertMappingReasoning(context.Background(), dto.ID, routing.ReasoningSetting{
				Levels: []string{"low", "high"}, Default: "high",
				Source: routing.CapabilitySourceManual, CheckedAt: f.now,
			}); err != nil {
				t.Fatalf("seed stale row: %v", err)
			}
			updated, err := f.svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{
				Reasoning: &MappingReasoningInput{Mode: "auto"},
			})
			if err != nil {
				t.Fatalf("UpdateMapping (auto on %s): %v", appType, err)
			}
			if _, ok := f.storedReasoning(t, dto.ID); ok {
				t.Fatal("mode auto left the stale row in place")
			}
			if updated.Reasoning != nil {
				t.Fatalf("update response reasoning = %+v, want nil", updated.Reasoning)
			}
			// auto on create is a no-op on any kind, not a refusal.
			created, err := f.svc.CreateMapping(context.Background(), ownerToken(), f.appID, CreateMappingRequest{
				GatewayModelName: "fresh", AppModelName: "fresh-up", Reasoning: &MappingReasoningInput{Mode: "auto"},
			})
			if err != nil {
				t.Fatalf("CreateMapping (auto on %s): %v", appType, err)
			}
			if created.Reasoning != nil {
				t.Fatalf("create response reasoning = %+v, want nil", created.Reasoning)
			}
		})
	}
}

func TestMappingDTOShowsReasoningSource(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderLlamaCPP)
	probed := f.createMapping(t, "probed", nil)
	manual := f.createMapping(t, "manual", &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}, Default: "low"})
	unknown := f.createMapping(t, "unknown", nil)
	checked := f.now.Add(-2 * time.Hour)
	if err := f.routes.UpsertMappingReasoning(context.Background(), probed.ID, routing.ReasoningSetting{
		Levels: []string{"low", "medium", "high"}, Default: "high",
		Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: checked,
	}); err != nil {
		t.Fatalf("seed probed row: %v", err)
	}

	list, err := f.svc.ListMappings(context.Background(), ownerToken(), f.appID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	byID := map[string]ModelMappingDTO{}
	for _, dto := range list.Data {
		byID[dto.ID] = dto
	}
	got := byID[probed.ID].Reasoning
	if got == nil || got.Source != routing.CapabilitySourceLlamaCppProps || got.Default != "high" ||
		!slices.Equal(got.Levels, []string{"low", "medium", "high"}) {
		t.Fatalf("probed mapping reasoning = %+v, want llama_cpp_props low/medium/high default high", got)
	}
	if got.CheckedAt == nil || !got.CheckedAt.Equal(checked) {
		t.Fatalf("probed mapping checked_at = %v, want %v", got.CheckedAt, checked)
	}
	if got := byID[manual.ID].Reasoning; got == nil || got.Source != routing.CapabilitySourceManual {
		t.Fatalf("manual mapping reasoning = %+v, want source manual", got)
	}
	if got := byID[unknown.ID].Reasoning; got != nil {
		t.Fatalf("mapping without a row reports %+v, want nil", got)
	}
}

// TestMappingDTOShowsStrataBuiltinReasoning: a Strata mapping without a row
// reads the built-in Strata levels with source builtin and no default -- in
// the listing, the create response and the update responses (untouched, and
// after mode auto deleted a manual row) -- and the store holds no row for
// it, since builtin is a read vocabulary only. A manual row wins.
func TestMappingDTOShowsStrataBuiltinReasoning(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderStrata)
	requireBuiltin := func(t *testing.T, what string, got *MappingReasoningDTO) {
		t.Helper()
		if got == nil || got.Source != routing.ReasoningSourceBuiltin || got.Default != "" || got.CheckedAt != nil ||
			!slices.Equal(got.Levels, []string{"off", "low", "medium", "high"}) {
			t.Fatalf("%s reasoning = %+v, want builtin off/low/medium/high without a default", what, got)
		}
	}
	created := f.createMapping(t, "inkling", nil)
	requireBuiltin(t, "create response", created.Reasoning)
	if _, ok := f.storedReasoning(t, created.ID); ok {
		t.Fatal("the built-in setting was stored")
	}
	ctxSize := 8192
	untouched, err := f.svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{ContextSize: &ctxSize})
	if err != nil {
		t.Fatalf("UpdateMapping: %v", err)
	}
	requireBuiltin(t, "update response", untouched.Reasoning)

	manual, err := f.svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{
		Reasoning: &MappingReasoningInput{Mode: "levels", Levels: []string{"low", "high"}},
	})
	if err != nil {
		t.Fatalf("UpdateMapping (levels on strata): %v", err)
	}
	if manual.Reasoning == nil || manual.Reasoning.Source != routing.CapabilitySourceManual {
		t.Fatalf("update response reasoning = %+v, want the manual row", manual.Reasoning)
	}
	list, err := f.svc.ListMappings(context.Background(), ownerToken(), f.appID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	if got := list.Data[0].Reasoning; got == nil || got.Source != routing.CapabilitySourceManual {
		t.Fatalf("listed reasoning = %+v, want the manual row", got)
	}

	auto, err := f.svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{
		Reasoning: &MappingReasoningInput{Mode: "auto"},
	})
	if err != nil {
		t.Fatalf("UpdateMapping (auto): %v", err)
	}
	requireBuiltin(t, "update response after auto", auto.Reasoning)
	list, err = f.svc.ListMappings(context.Background(), ownerToken(), f.appID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	requireBuiltin(t, "listed", list.Data[0].Reasoning)
}

// TestMappingDTOShowsAgentStrataBuiltinReasoning: a server_agent mapping whose
// runtime spec is strata reads the built-in levels in the listing; one with
// another spec type does not.
func TestMappingDTOShowsAgentStrataBuiltinReasoning(t *testing.T) {
	f := newReasoningTestFixture(t, routing.ProviderServerAgent)
	strata := f.createMapping(t, "inkling", nil)
	custom := f.createMapping(t, "other", nil)
	if err := f.routes.UpsertRuntimeSpec(context.Background(), routing.RuntimeSpec{
		ID: "spec_strata", MappingID: strata.ID, Type: string(routing.RuntimeSpecTypeStrata),
	}); err != nil {
		t.Fatalf("UpsertRuntimeSpec: %v", err)
	}
	list, err := f.svc.ListMappings(context.Background(), ownerToken(), f.appID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	byID := map[string]ModelMappingDTO{}
	for _, dto := range list.Data {
		byID[dto.ID] = dto
	}
	if got := byID[strata.ID].Reasoning; got == nil || got.Source != routing.ReasoningSourceBuiltin {
		t.Fatalf("agent strata reasoning = %+v, want builtin", got)
	}
	if got := byID[custom.ID].Reasoning; got != nil {
		t.Fatalf("agent custom reasoning = %+v, want nil", got)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"reflect"
	"testing"
	"time"
)

// newReasoningListingServer serves three openai-flavored vLLM models:
// "with-levels" carries a manual reasoning row with a default, "no-default" one
// without a default, and "plain" has none and so (a covered mapping without a
// row) advertises no reasoning. "strata" is a Strata application without a
// row, which advertises the built-in Strata levels with no default.
func newReasoningListingServer(t *testing.T) *Server {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	directory.AddUser(store.User{ID: "usr_r", Email: "r@example.test", DisplayName: "R", Role: "member", Status: store.UserStatusActive, CreatedAt: now, UpdatedAt: now})
	if err := directory.CreatePlainToken(ctx, store.TokenRecord{
		ID: "tok_r", UserID: "usr_r", Name: "tok_r", Status: store.TokenStatusActive,
		Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now,
	}, "reasoning-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	routeStore := routing.NewMemoryStore()
	for _, name := range []string{"with-levels", "no-default", "plain", "strata"} {
		appType := routing.ProviderVLLM
		if name == "strata" {
			appType = routing.ProviderStrata
		}
		if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv_" + name, Name: name, Domain: name + ".example.test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateAIServer: %v", err)
		}
		if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app_" + name, ServerID: "srv_" + name, Type: appType, Port: 8000, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateApplication: %v", err)
		}
		if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: "map_" + name, ApplicationID: "app_" + name, GatewayModelName: name, AppModelName: name, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateMapping: %v", err)
		}
	}
	if err := routeStore.UpsertMappingReasoning(ctx, "map_with-levels", routing.ReasoningSetting{
		Levels: []string{"off", "low", "high", "xhigh"}, Default: "high", Source: routing.CapabilitySourceManual, CheckedAt: now,
	}); err != nil {
		t.Fatalf("UpsertMappingReasoning: %v", err)
	}
	if err := routeStore.UpsertMappingReasoning(ctx, "map_no-default", routing.ReasoningSetting{
		Levels: []string{"low", "high"}, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now,
	}); err != nil {
		t.Fatalf("UpsertMappingReasoning: %v", err)
	}
	recorder := usage.NewRecorder()
	return New(ServerDeps{
		Tokens: tokens, Usage: recorder, Provider: provider.NewMock(), Routes: routeStore,
		Portal: portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
	})
}

// TestOpenAIModelsCarriesReasoning pins the exact wire object, that a model
// without a default publishes its levels alone (no default key), and that a
// model without levels has no reasoning key at all.
func TestOpenAIModelsCarriesReasoning(t *testing.T) {
	for _, path := range openAIModelsPaths {
		t.Run(path, func(t *testing.T) {
			byID := openAIModelEntryByID(t, openAIModelEntries(t, newReasoningListingServer(t), "reasoning-secret", path))
			if got, want := string(byID["with-levels"]["reasoning"]), `{"levels":["off","low","high","xhigh"],"default":"high"}`; got != want {
				t.Fatalf("reasoning = %s, want %s", got, want)
			}
			if got, want := string(byID["no-default"]["reasoning"]), `{"levels":["low","high"]}`; got != want {
				t.Fatalf("reasoning without a default = %s, want %s", got, want)
			}
			if raw, present := byID["plain"]["reasoning"]; present {
				t.Fatalf("model without levels carries reasoning %s", raw)
			}
			if got, want := string(byID["strata"]["reasoning"]), `{"levels":["off","low","medium","high"]}`; got != want {
				t.Fatalf("strata reasoning = %s, want the built-in %s", got, want)
			}
		})
	}
}

// TestLMStudioModelsCarriesReasoning: the LM Studio listing mirrors it, per
// helper and over the real handler.
func TestLMStudioModelsCarriesReasoning(t *testing.T) {
	got := lmStudioV1ModelsFromDTOs([]portal.ModelDTO{
		{ID: "a", DisplayName: "a", Reasoning: &portal.ModelReasoningDTO{Levels: []string{"low", "high"}, Default: "low"}},
		{ID: "b", DisplayName: "b"},
	})
	if want := (&portal.ModelReasoningDTO{Levels: []string{"low", "high"}, Default: "low"}); !reflect.DeepEqual(got[0]["reasoning"], want) {
		t.Fatalf("reasoning = %#v, want %#v", got[0]["reasoning"], want)
	}
	if _, present := got[1]["reasoning"]; present {
		t.Fatalf("model without levels carries reasoning: %#v", got[1])
	}

	for _, path := range lmStudioV1Paths {
		t.Run(path, func(t *testing.T) {
			entries := lmStudioV1Entries(t, lmStudioV1Body(t, newReasoningListingServer(t), "reasoning-secret", path))
			if got, want := string(entries["with-levels"]["reasoning"]), `{"levels":["off","low","high","xhigh"],"default":"high"}`; got != want {
				t.Fatalf("reasoning = %s, want %s", got, want)
			}
			if got, want := string(entries["no-default"]["reasoning"]), `{"levels":["low","high"]}`; got != want {
				t.Fatalf("reasoning without a default = %s, want %s", got, want)
			}
			if raw, present := entries["plain"]["reasoning"]; present {
				t.Fatalf("model without levels carries reasoning %s", raw)
			}
		})
	}
}

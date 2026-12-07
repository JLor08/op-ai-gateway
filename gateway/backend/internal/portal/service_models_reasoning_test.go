// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
)

// offerReasoningMapping seeds one server+application+mapping of gateway model
// `gateway` under its own ids (several mappings may share a name), with an
// optional manual reasoning row.
func offerReasoningMapping(t *testing.T, rs *routing.MemoryStore, id, gateway, appType string, reasoning *routing.ReasoningSetting) {
	t.Helper()
	ctx := context.Background()
	if err := rs.CreateAIServer(ctx, routing.AIServer{ID: "srv_" + id, Name: "srv_" + id, Domain: id + ".test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("CreateAIServer %s: %v", id, err)
	}
	if err := rs.CreateApplication(ctx, routing.Application{ID: "app_" + id, ServerID: "srv_" + id, Type: appType, Port: 8000, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("CreateApplication %s: %v", id, err)
	}
	if err := rs.CreateMapping(ctx, routing.ModelMapping{ID: "map_" + id, ApplicationID: "app_" + id, GatewayModelName: gateway, AppModelName: gateway, Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("CreateMapping %s: %v", id, err)
	}
	if reasoning != nil {
		r := *reasoning
		r.Source = routing.CapabilitySourceManual
		r.CheckedAt = offeringTime
		if err := rs.UpsertMappingReasoning(ctx, "map_"+id, r); err != nil {
			t.Fatalf("UpsertMappingReasoning %s: %v", id, err)
		}
	}
}

func reasoningModels(t *testing.T, rs *routing.MemoryStore) map[string]ModelDTO {
	t.Helper()
	return modelsByID(offerSvc(rs, nil).Models(context.Background(), auth.Token{UserID: "usr_1"}))
}

func levels(l ...string) []string { return l }

func TestModelsReasoningSingleMapping(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "qwen", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("off", "low", "high", "xhigh"), Default: "high"})
	got := reasoningModels(t, rs)["qwen"].Reasoning
	want := &ModelReasoningDTO{Levels: levels("off", "low", "high", "xhigh"), Default: "high"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning = %#v, want %#v", got, want)
	}
}

func TestModelsReasoningIntersectsMappings(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "qwen", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("off", "low", "high", "xhigh"), Default: "high"})
	offerReasoningMapping(t, rs, "b", "qwen", routing.ProviderVLLM, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "low"})
	// The lowest mapping id (a) says high; the intersection is [low high].
	got := reasoningModels(t, rs)["qwen"].Reasoning
	want := &ModelReasoningDTO{Levels: levels("low", "high"), Default: "high"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning = %#v, want %#v", got, want)
	}
}

func TestModelsReasoningFailClosedOnUnknownMapping(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "qwen", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "high"})
	offerReasoningMapping(t, rs, "b", "qwen", routing.ProviderLlamaCPP, nil) // never probed
	offerReasoningMapping(t, rs, "c", "other", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "high"})
	offerReasoningMapping(t, rs, "d", "other", routing.ProviderLlamaCPP, &routing.ReasoningSetting{}) // "none"
	byID := reasoningModels(t, rs)
	for _, name := range []string{"qwen", "other"} {
		if r := byID[name].Reasoning; r != nil {
			t.Errorf("%s reasoning = %#v, want nil (fail-closed)", name, r)
		}
	}
}

func TestModelsReasoningIgnoresVendorMapping(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "qwen", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "high"})
	// An uncovered kind is skipped, with or without a row.
	offerReasoningMapping(t, rs, "b", "qwen", routing.ProviderOllama, nil)
	offerReasoningMapping(t, rs, "c", "vendor-only", routing.ProviderOllama, nil)
	byID := reasoningModels(t, rs)
	if got, want := byID["qwen"].Reasoning, (&ModelReasoningDTO{Levels: levels("low", "high"), Default: "high"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("qwen reasoning = %#v, want %#v", got, want)
	}
	if r := byID["vendor-only"].Reasoning; r != nil {
		t.Fatalf("vendor-only reasoning = %#v, want nil", r)
	}
}

func TestModelsReasoningGroupIntersectsMembers(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "m1", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("off", "low", "high"), Default: "high"})
	offerReasoningMapping(t, rs, "b", "m2", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high", "xhigh"), Default: "high"})
	offerReasoningMapping(t, rs, "c", "m3", routing.ProviderOllama, nil)
	offerGroup(t, rs, "grp_ok", "g-ok", "m1", "m2")
	offerGroup(t, rs, "grp_bad", "g-bad", "m1", "m3")
	byID := reasoningModels(t, rs)
	if got, want := byID["g-ok"].Reasoning, (&ModelReasoningDTO{Levels: levels("low", "high"), Default: "high"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("g-ok reasoning = %#v, want %#v", got, want)
	}
	if r := byID["g-bad"].Reasoning; r != nil {
		t.Fatalf("g-bad reasoning = %#v, want nil (a member without levels)", r)
	}
}

// A group's default follows its member priority, not the member names: zz is
// first in priority (default low), aa second (default high).
func TestModelsReasoningGroupDefaultFollowsPriority(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "zz", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "low"})
	offerReasoningMapping(t, rs, "b", "aa", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "high"})
	offerGroup(t, rs, "grp_p", "g-prio", "zz", "aa")
	got := reasoningModels(t, rs)["g-prio"].Reasoning
	want := &ModelReasoningDTO{Levels: levels("low", "high"), Default: "low"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning = %#v, want %#v", got, want)
	}
}

type failingReasoningStore struct {
	*routing.MemoryStore
	err error
}

func (f *failingReasoningStore) MappingReasoningForMappings(context.Context, []string) (map[string]routing.ReasoningSetting, error) {
	return nil, f.err
}

// A failing reasoning read still lists the models, with no reasoning anywhere.
func TestModelsReasoningReadFailureIsFailClosed(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "qwen", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "high"})
	svc := offerSvc(&failingReasoningStore{MemoryStore: rs, err: errors.New("reasoning store down")}, nil)
	got, ok := modelsByID(svc.Models(context.Background(), auth.Token{UserID: "usr_1"}))["qwen"]
	if !ok {
		t.Fatal("qwen missing from the listing")
	}
	if got.Reasoning != nil {
		t.Fatalf("reasoning = %#v, want nil", got.Reasoning)
	}
}

// A default means "what runs when no effort is requested", so the lowest
// mapping id (a) having none publishes none even though b has one, and the
// /api/portal/models wire object then carries the levels alone.
func TestModelsReasoningWithoutDefaultOmitsIt(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "qwen", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("low", "high", "xhigh")})
	offerReasoningMapping(t, rs, "b", "qwen", routing.ProviderVLLM, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "high"})
	got := reasoningModels(t, rs)["qwen"].Reasoning
	want := &ModelReasoningDTO{Levels: levels("low", "high")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning = %#v, want %#v", got, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"levels":["low","high"]}` {
		t.Fatalf("wire = %s, want the levels without a default key", raw)
	}
}

// A Strata mapping without a row offers the built-in Strata levels (off, low,
// medium, high) with no default, so Strata decides what runs when nothing is
// requested, and the wire object carries no default key. A manual row wins
// over the built-in setting, and the built-in levels take part in the
// intersection like any other mapping's.
func TestModelsReasoningStrataBuiltinLevels(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "inkling", routing.ProviderStrata, nil)
	offerReasoningMapping(t, rs, "b", "manual", routing.ProviderStrata, &routing.ReasoningSetting{Levels: levels("low", "high"), Default: "low"})
	offerReasoningMapping(t, rs, "c", "mixed", routing.ProviderStrata, nil)
	offerReasoningMapping(t, rs, "d", "mixed", routing.ProviderLlamaCPP, &routing.ReasoningSetting{Levels: levels("off", "low", "high", "xhigh")})
	offerReasoningMapping(t, rs, "e", "none", routing.ProviderStrata, &routing.ReasoningSetting{})
	byID := reasoningModels(t, rs)

	got := byID["inkling"].Reasoning
	if want := (&ModelReasoningDTO{Levels: levels("off", "low", "medium", "high")}); !reflect.DeepEqual(got, want) {
		t.Fatalf("inkling reasoning = %#v, want %#v", got, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"levels":["off","low","medium","high"]}` {
		t.Fatalf("wire = %s, want the built-in levels without a default key", raw)
	}
	if got, want := byID["manual"].Reasoning, (&ModelReasoningDTO{Levels: levels("low", "high"), Default: "low"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("manual reasoning = %#v, want the manual row %#v", got, want)
	}
	if got, want := byID["mixed"].Reasoning, (&ModelReasoningDTO{Levels: levels("off", "low", "high")}); !reflect.DeepEqual(got, want) {
		t.Fatalf("mixed reasoning = %#v, want the intersection %#v", got, want)
	}
	if got := byID["none"].Reasoning; got != nil {
		t.Fatalf("none reasoning = %#v, want nil: an explicit kein Reasoning row wins over the built-in levels", got)
	}
}

// An agent-launched Strata runtime (a server_agent mapping whose spec type is
// strata) gets the same built-in levels.
func TestModelsReasoningAgentStrataBuiltinLevels(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "inkling", routing.ProviderServerAgent, nil)
	if err := rs.UpsertRuntimeSpec(context.Background(), routing.RuntimeSpec{ID: "spec_a", MappingID: "map_a", Type: string(routing.RuntimeSpecTypeStrata), Enabled: true, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("UpsertRuntimeSpec: %v", err)
	}
	got := reasoningModels(t, rs)["inkling"].Reasoning
	if want := (&ModelReasoningDTO{Levels: levels("off", "low", "medium", "high")}); !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning = %#v, want %#v", got, want)
	}
}

// A failed reasoning read withholds the built-in levels too: the read cannot
// say whether a manual "kein Reasoning" row is on file, so the listing stays
// fail-closed.
func TestModelsReasoningReadFailureWithholdsStrataBuiltin(t *testing.T) {
	rs := routing.NewMemoryStore()
	offerReasoningMapping(t, rs, "a", "inkling", routing.ProviderStrata, nil)
	svc := offerSvc(&failingReasoningStore{MemoryStore: rs, err: errors.New("reasoning store down")}, nil)
	got, ok := modelsByID(svc.Models(context.Background(), auth.Token{UserID: "usr_1"}))["inkling"]
	if !ok {
		t.Fatal("inkling missing from the listing")
	}
	if got.Reasoning != nil {
		t.Fatalf("reasoning = %#v, want nil", got.Reasoning)
	}
}

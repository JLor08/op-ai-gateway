// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"reflect"
	"strings"
	"testing"
	"time"
)

// seedVendorAccount creates an active vendor account owned by ownerUserID, served
// under ModelPrefix prefix, and gives it one model row for slug in the given
// coarse flavor. The row has the shape the portal always stores
// (GatewayModel = prefix + UpstreamModel), because the resolver reverse-maps the
// token-effective prefix onto UpstreamModel rather than reading GatewayModel.
// Mirrors how portal.CreateVendorAccount + the catalog seed populate the store,
// but kept local so the resolver tests do not depend on the portal layer.
func seedVendorAccount(t *testing.T, store *MemoryStore, now time.Time, id, ownerUserID, vendor, sealedKey, prefix, slug, flavor string) {
	t.Helper()
	ctx := context.Background()
	must(t, store.CreateVendorAccount(ctx, VendorAccount{
		ID: id, OwnerUserID: ownerUserID, Vendor: vendor, AuthType: VendorAuthAPIKey,
		Name: id, Status: VendorAccountStatusActive, APIKey: sealedKey, ModelPrefix: prefix,
		CreatedAt: now, UpdatedAt: now,
	}))
	must(t, store.SetVendorAccountModels(ctx, id, []VendorAccountModel{
		{AccountID: id, GatewayModel: prefix + slug, UpstreamModel: slug, APIFlavor: flavor},
	}))
}

// vendorResolver builds a Resolver over store with the vendor accessors wired to
// the given enabled flag and routing mode, so a test states precisely which gate
// state it exercises.
func vendorResolver(store resolverStore, now time.Time, enabled bool, mode string) *Resolver {
	r := NewResolver(store, func() time.Time { return now }, nil)
	r.SetVendorAccountAccessors(func() bool { return enabled }, func() string { return mode }, nil)
	return r
}

const (
	vendorOwner   = "usr_owner"
	vendorTokenID = "tok_owner"
	vendorKey     = "enc:owner-openai-key"
)

// ownerToken is the owner using their own vendor accounts: it carries
// VendorAccess{All: true}, the same semantics a logged-in session principal has.
// The zero VendorAccess is the strict default (no vendor account reachable), so
// tests that exercise vendor routing in general need this explicit grant; tests of
// the per-token policy itself override it (see tokenWithAccess).
func ownerToken() auth.Token {
	return auth.Token{ID: vendorTokenID, UserID: vendorOwner, Active: true, VendorAccess: auth.VendorAccess{All: true}}
}

// TestVendorAccountOwnerResolvesToVendorTarget is the core proof: the OWNER's
// request for a model only their vendor account serves resolves to a vendor
// Target with the OpenAI provider/endpoint/auth, the sealed key carried verbatim,
// and the translate-both-flavors shape.
func TestVendorAccountOwnerResolvesToVendorTarget(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "gpt-4o", APIFlavorOpenAI)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_chat"})
	if err != nil {
		t.Fatalf("Resolve returned %v, want a vendor target", err)
	}
	if target.Provider != ProviderVendorOpenAI {
		t.Errorf("Provider = %q, want %q", target.Provider, ProviderVendorOpenAI)
	}
	if target.Endpoint != "https://api.openai.com" {
		t.Errorf("Endpoint = %q, want https://api.openai.com", target.Endpoint)
	}
	if target.ProviderModel != "gpt-4o" {
		t.Errorf("ProviderModel = %q, want gpt-4o (the UpstreamModel)", target.ProviderModel)
	}
	if target.APIToken != vendorKey {
		t.Errorf("APIToken = %q, want the sealed account key %q", target.APIToken, vendorKey)
	}
	if target.APITokenHeader != "" {
		t.Errorf("APITokenHeader = %q, want \"\" (Authorization: Bearer default) for an OpenAI vendor", target.APITokenHeader)
	}
	if target.RouteID != "vendor:acc_openai:gpt-4o" {
		t.Errorf("RouteID = %q, want vendor:acc_openai:gpt-4o", target.RouteID)
	}
	// M6a: every vendor target carries its account id for usage attribution, but an
	// api-key target is NOT a subscription target -- its bearer rides in APIToken.
	if target.VendorAccountID != "acc_openai" {
		t.Errorf("VendorAccountID = %q, want acc_openai (usage attribution on every vendor target)", target.VendorAccountID)
	}
	if target.Subscription {
		t.Error("Subscription = true, want false for an api-key vendor target (no dispatch-time OAuth bearer)")
	}
}

// TestVendorAccountAnthropicTargetShape proves the native-Anthropic vendor kind
// gets its own provider, endpoint and x-api-key auth header.
func TestVendorAccountAnthropicTargetShape(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_anthropic", vendorOwner, VendorAnthropic, "enc:owner-anthropic-key", "", "claude-sonnet", APIFlavorAnthropic)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	// Reach it over BOTH inbound dialects: the Target serves either via translate.
	for _, flavor := range []string{"anthropic_messages", "openai_chat"} {
		target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "claude-sonnet", APIFlavor: flavor})
		if err != nil {
			t.Fatalf("Resolve(flavor=%q) returned %v, want a vendor target", flavor, err)
		}
		if target.Provider != ProviderVendorAnthropic {
			t.Errorf("flavor=%q: Provider = %q, want %q", flavor, target.Provider, ProviderVendorAnthropic)
		}
		if target.Endpoint != "https://api.anthropic.com" {
			t.Errorf("flavor=%q: Endpoint = %q, want https://api.anthropic.com", flavor, target.Endpoint)
		}
		if target.APITokenHeader != "x-api-key" {
			t.Errorf("flavor=%q: APITokenHeader = %q, want x-api-key", flavor, target.APITokenHeader)
		}
		if target.APIFlavor != NormalizeAPIFlavor(flavor) {
			t.Errorf("flavor=%q: Target.APIFlavor = %q, want the request's coarse flavor %q", flavor, target.APIFlavor, NormalizeAPIFlavor(flavor))
		}
	}
}

// TestVendorAccountDoesNotLeakAcrossPrincipals covers the two non-owner cases: a
// DIFFERENT user, and a SERVICE token (UserID==""). Neither may borrow the
// owner's account, so both get ErrNoModelRoute (no self-hosted route exists).
func TestVendorAccountDoesNotLeakAcrossPrincipals(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "gpt-4o", APIFlavorOpenAI)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	cases := []struct {
		name  string
		token auth.Token
	}{
		{"other user", auth.Token{ID: "tok_other", UserID: "usr_other", Active: true}},
		{"service token (no UserID)", auth.Token{ID: "svc_tok", UserID: "", Active: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := resolver.Resolve(ctx, tc.token, inference.Request{Model: "gpt-4o", APIFlavor: "openai_chat"}); !errors.Is(err, ErrNoModelRoute) {
				t.Fatalf("Resolve for %s = %v, want ErrNoModelRoute (the owner's account must not be borrowed)", tc.name, err)
			}
		})
	}
}

// TestVendorAccountDisabledFlagSkipsBranch proves the master flag gates the whole
// branch: with vendorEnabled()==false the owner's own request falls through to
// ErrNoModelRoute, exactly as a resolver that never had the accessors wired.
func TestVendorAccountDisabledFlagSkipsBranch(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "gpt-4o", APIFlavorOpenAI)

	// Flag off via the accessor, and also the nil-accessor path (never wired).
	for _, name := range []string{"flag off", "accessors never wired"} {
		t.Run(name, func(t *testing.T) {
			resolver := NewResolver(store, func() time.Time { return now }, nil)
			if name == "flag off" {
				resolver.SetVendorAccountAccessors(func() bool { return false }, func() string { return vendorRoutingModeVendorFirst }, nil)
			}
			if _, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_chat"}); !errors.Is(err, ErrNoModelRoute) {
				t.Fatalf("Resolve = %v, want ErrNoModelRoute (vendor branch must be off)", err)
			}
		})
	}
}

// TestVendorAccountPrecedenceAgainstSelfHostedMapping pins the vendor_first vs
// fallback_only semantics against a SAME-NAMED self-hosted mapping, and the
// fallback case where no self-hosted route exists at all.
func TestVendorAccountPrecedenceAgainstSelfHostedMapping(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

	// A store with a self-hosted mapping for "shared-model" on srv_fast AND the
	// owner's vendor account serving the same name.
	withSelfHosted := func() *MemoryStore {
		store := NewMemoryStore()
		must(t, store.CreateAIServer(ctx, AIServer{ID: "srv_fast", Name: "srv_fast", Domain: "srv_fast.test", Status: ServerStatusActive, HealthStatus: HealthHealthy, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateApplication(ctx, Application{ID: "app_fast", ServerID: "srv_fast", Type: ProviderMock, Port: 8000, Scheme: "http", APIFlavors: []string{APIFlavorOpenAI}, Priority: 10, Weight: 50, TimeoutMS: 30000, AffinityTTLSeconds: 1800, Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateMapping(ctx, ModelMapping{ID: "map_fast", ApplicationID: "app_fast", GatewayModelName: "shared-model", AppModelName: "self-hosted-7b", Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.UpsertTelemetry(ctx, ServerTelemetry{ServerID: "srv_fast", ReportedAt: now, LatencyMS: 100, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: now}))
		seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "shared-model", APIFlavorOpenAI)
		return store
	}

	t.Run("vendor_first wins over self-hosted", func(t *testing.T) {
		resolver := vendorResolver(withSelfHosted(), now, true, vendorRoutingModeVendorFirst)
		target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "shared-model", APIFlavor: "openai_chat"})
		if err != nil {
			t.Fatalf("Resolve = %v", err)
		}
		if target.Provider != ProviderVendorOpenAI || target.ServerID != "" {
			t.Fatalf("target = %#v, want the vendor Target (vendor_first wins)", target)
		}
	})

	t.Run("fallback_only prefers self-hosted", func(t *testing.T) {
		resolver := vendorResolver(withSelfHosted(), now, true, vendorRoutingModeFallbackOnly)
		target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "shared-model", APIFlavor: "openai_chat"})
		if err != nil {
			t.Fatalf("Resolve = %v", err)
		}
		if target.ServerID != "srv_fast" || target.RouteID != "map_fast" {
			t.Fatalf("target = %#v, want the self-hosted srv_fast/map_fast target (fallback_only prefers self-hosted)", target)
		}
	})

	t.Run("fallback_only uses vendor when no self-hosted route", func(t *testing.T) {
		store := NewMemoryStore()
		seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "shared-model", APIFlavorOpenAI)
		resolver := vendorResolver(store, now, true, vendorRoutingModeFallbackOnly)
		target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "shared-model", APIFlavor: "openai_chat"})
		if err != nil {
			t.Fatalf("Resolve = %v, want the vendor fallback target", err)
		}
		if target.Provider != ProviderVendorOpenAI {
			t.Fatalf("target = %#v, want the vendor Target (fallback when no self-hosted route)", target)
		}
	})
}

// TestVendorAccountSkippedForImagesCapabilityAndOverride proves the three request
// shapes the branch deliberately declines: an images request, a capability-gated
// request, and a server-override request.
func TestVendorAccountSkippedForImagesCapabilityAndOverride(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "gpt-4o", APIFlavorOpenAI)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	t.Run("images request skips vendor", func(t *testing.T) {
		if _, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_images"}); !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve(images) = %v, want ErrNoModelRoute (vendor branch declines images)", err)
		}
	})

	t.Run("capability request skips vendor", func(t *testing.T) {
		if _, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_chat", RequiredCapabilities: []string{"vision"}}); !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve(capability) = %v, want ErrNoModelRoute (vendor branch declines capability-gated requests)", err)
		}
	})

	t.Run("server-override request never lands on vendor", func(t *testing.T) {
		// No self-hosted server offers the model, so the override path refuses with
		// its own sentinel — crucially NOT a vendor Target.
		_, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_chat", ServerOverrideID: "srv_missing"})
		if err == nil {
			t.Fatal("Resolve(server-override) returned a target, want an override refusal (never a vendor Target)")
		}
		if errors.Is(err, ErrNoModelRoute) {
			return // acceptable: no override server/model at all
		}
		if !errors.Is(err, ErrServerOverrideModelUnavailable) && !errors.Is(err, ErrServerOverrideServerUnavailable) {
			t.Fatalf("Resolve(server-override) = %v, want an override refusal", err)
		}
	})
}

// TestVendorAccountOpenAIAPIKeyResponsesResolvesToPassthroughTarget is the core
// proof of the api-key Responses passthrough: an OpenAI API-KEY account reached
// over the FINE openai_responses flavor resolves to a NATIVE-PASSTHROUGH target at
// api.openai.com (ResponsesMode passthrough, so the dispatch layer relays the
// inbound Responses body/SSE verbatim to /v1/responses instead of translating it
// to /v1/chat/completions). It is still an api-key target: the sealed key rides in
// APIToken, Subscription stays false, and the bare slug is the upstream model.
func TestVendorAccountOpenAIAPIKeyResponsesResolvesToPassthroughTarget(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "gpt-4o", APIFlavorOpenAI)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_responses"})
	if err != nil {
		t.Fatalf("Resolve(openai_responses) = %v, want a passthrough target", err)
	}
	if target.Provider != ProviderVendorOpenAI {
		t.Errorf("Provider = %q, want %q", target.Provider, ProviderVendorOpenAI)
	}
	if target.Endpoint != "https://api.openai.com" {
		t.Errorf("Endpoint = %q, want https://api.openai.com", target.Endpoint)
	}
	if target.ResponsesMode != EndpointModePassthrough {
		t.Errorf("ResponsesMode = %q, want %q (lossless native passthrough to /v1/responses)", target.ResponsesMode, EndpointModePassthrough)
	}
	if target.Subscription {
		t.Error("Subscription = true, want false for an api-key target (the bearer rides in APIToken)")
	}
	if target.APIToken != vendorKey {
		t.Errorf("APIToken = %q, want the sealed account key %q", target.APIToken, vendorKey)
	}
	if target.ProviderModel != "gpt-4o" {
		t.Errorf("ProviderModel = %q, want gpt-4o (the bare upstream slug)", target.ProviderModel)
	}
	if target.VendorAccountID != "acc_openai" {
		t.Errorf("VendorAccountID = %q, want acc_openai", target.VendorAccountID)
	}
	if target.MessagesMode != "" {
		t.Errorf("MessagesMode = %q, want zero (the api-key target has no messages passthrough)", target.MessagesMode)
	}
	if len(target.APIFlavors) != 2 || target.APIFlavors[0] != APIFlavorOpenAI || target.APIFlavors[1] != APIFlavorAnthropic {
		t.Errorf("APIFlavors = %v, want [openai anthropic] unchanged", target.APIFlavors)
	}
}

// TestVendorAccountAnthropicAPIKeyMessagesResolvesToPassthroughTarget is the core
// proof of the api-key Messages passthrough: an ANTHROPIC API-KEY account reached
// over the FINE anthropic_messages flavor resolves to a NATIVE-PASSTHROUGH target
// at api.anthropic.com (MessagesMode passthrough, so the dispatch layer relays the
// inbound Messages body/SSE verbatim to /v1/messages instead of translating it
// through the compat parser, which would drop everything it cannot carry). It is
// still an api-key target: the sealed key rides in APIToken as x-api-key,
// Subscription stays false, and no masquerade / OAuth header is set. It also sets
// NO ExtraHeaders: anthropic-version is guaranteed by AnthropicClient.ProxyNative
// itself, so the target stays minimal.
func TestVendorAccountAnthropicAPIKeyMessagesResolvesToPassthroughTarget(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedVendorAccount(t, store, now, "acc_anthropic", vendorOwner, VendorAnthropic, vendorKey, "", "claude-sonnet", APIFlavorAnthropic)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "claude-sonnet", APIFlavor: "anthropic_messages"})
	if err != nil {
		t.Fatalf("Resolve(anthropic_messages) = %v, want a passthrough target", err)
	}
	if target.Provider != ProviderVendorAnthropic {
		t.Errorf("Provider = %q, want %q", target.Provider, ProviderVendorAnthropic)
	}
	if target.Endpoint != "https://api.anthropic.com" {
		t.Errorf("Endpoint = %q, want https://api.anthropic.com", target.Endpoint)
	}
	if target.MessagesMode != EndpointModePassthrough {
		t.Errorf("MessagesMode = %q, want %q (lossless native passthrough to /v1/messages)", target.MessagesMode, EndpointModePassthrough)
	}
	if target.APITokenHeader != "x-api-key" {
		t.Errorf("APITokenHeader = %q, want x-api-key", target.APITokenHeader)
	}
	if target.APIToken != vendorKey {
		t.Errorf("APIToken = %q, want the sealed account key %q", target.APIToken, vendorKey)
	}
	if target.Subscription {
		t.Error("Subscription = true, want false for an api-key target (the key rides in APIToken as x-api-key)")
	}
	if target.Masquerade != "" {
		t.Errorf("Masquerade = %q, want none: the api-key passthrough relays the client's own body verbatim", target.Masquerade)
	}
	if len(target.ExtraHeaders) != 0 {
		t.Errorf("ExtraHeaders = %v, want none (ProxyNative guarantees anthropic-version itself)", target.ExtraHeaders)
	}
	if target.ProviderModel != "claude-sonnet" {
		t.Errorf("ProviderModel = %q, want the bare upstream slug", target.ProviderModel)
	}
	if target.VendorAccountID != "acc_anthropic" {
		t.Errorf("VendorAccountID = %q, want acc_anthropic", target.VendorAccountID)
	}
	if target.ResponsesMode != "" {
		t.Errorf("ResponsesMode = %q, want zero (an Anthropic upstream has no Responses surface)", target.ResponsesMode)
	}
	if len(target.APIFlavors) != 2 || target.APIFlavors[0] != APIFlavorOpenAI || target.APIFlavors[1] != APIFlavorAnthropic {
		t.Errorf("APIFlavors = %v, want [openai anthropic] unchanged", target.APIFlavors)
	}
}

// TestVendorAccountTranslateFlavorsLeaveMessagesModeZero pins the scope of the
// Messages passthrough: it is an ANTHROPIC account (api-key or subscription) +
// anthropic_messages ONLY. Every openai_* flavor to the same Anthropic account
// stays TRANSLATE (MessagesMode zero), and anthropic_messages to an OpenAI api-key
// account stays translate (its upstream has no Messages surface). The two
// passthrough cases are pinned in
// TestVendorAccountAnthropicAPIKeyMessagesResolvesToPassthroughTarget and
// TestVendorSubscriptionAnthropicMessagesResolvesToPassthroughTarget.
func TestVendorAccountTranslateFlavorsLeaveMessagesModeZero(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name         string
		vendor       string
		subscription bool
		model        string
		modelFlavor  string
		reqFlavor    string
		wantProvider string
	}{
		{"anthropic api-key, openai_chat_completions", VendorAnthropic, false, "claude-sonnet", APIFlavorAnthropic, "openai_chat_completions", ProviderVendorAnthropic},
		{"anthropic api-key, openai_responses", VendorAnthropic, false, "claude-sonnet", APIFlavorAnthropic, "openai_responses", ProviderVendorAnthropic},
		{"openai api-key, anthropic_messages", VendorOpenAI, false, "gpt-4o", APIFlavorOpenAI, "anthropic_messages", ProviderVendorOpenAI},
		{"openai api-key, openai_chat_completions", VendorOpenAI, false, "gpt-4o", APIFlavorOpenAI, "openai_chat_completions", ProviderVendorOpenAI},
		{"openai api-key, openai_responses", VendorOpenAI, false, "gpt-4o", APIFlavorOpenAI, "openai_responses", ProviderVendorOpenAI},
		{"anthropic subscription, openai_chat_completions", VendorAnthropic, true, "claude-sonnet", APIFlavorAnthropic, "openai_chat_completions", ProviderVendorAnthropic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			if tc.subscription {
				seedVendorSubscriptionAccount(t, store, now, "acc_sub", tc.vendor, "enc:sealed-tokens", VendorAccountStatusActive, "", tc.model, tc.modelFlavor)
			} else {
				seedVendorAccount(t, store, now, "acc_key", vendorOwner, tc.vendor, vendorKey, "", tc.model, tc.modelFlavor)
			}
			resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

			target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: tc.model, APIFlavor: tc.reqFlavor})
			if err != nil {
				t.Fatalf("Resolve(%s) = %v, want a vendor target", tc.reqFlavor, err)
			}
			if target.Provider != tc.wantProvider {
				t.Errorf("Provider = %q, want %q", target.Provider, tc.wantProvider)
			}
			if target.MessagesMode != "" {
				t.Errorf("MessagesMode = %q, want zero (translate) for %s", target.MessagesMode, tc.name)
			}
			if target.Subscription != tc.subscription {
				t.Errorf("Subscription = %v, want %v", target.Subscription, tc.subscription)
			}
		})
	}
}

// TestVendorAccountAPIKeyTranslateFlavorsLeaveResponsesModeZero pins the scope of
// the Responses passthrough: it is OpenAI api-key + openai_responses ONLY. Chat and
// anthropic_messages to the same OpenAI account stay TRANSLATE (ResponsesMode
// zero), and an ANTHROPIC api-key account leaves ResponsesMode zero for EVERY
// inbound dialect, openai_responses included (its upstream is /v1/messages, which
// has no Responses surface to pass through to). Its anthropic_messages case DOES
// get a MessagesMode passthrough, pinned separately in
// TestVendorAccountAnthropicAPIKeyMessagesResolvesToPassthroughTarget.
func TestVendorAccountAPIKeyTranslateFlavorsLeaveResponsesModeZero(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name         string
		vendor       string
		model        string
		modelFlavor  string
		reqFlavor    string
		wantProvider string
	}{
		{"openai account, openai_chat_completions", VendorOpenAI, "gpt-4o", APIFlavorOpenAI, "openai_chat_completions", ProviderVendorOpenAI},
		{"openai account, anthropic_messages", VendorOpenAI, "gpt-4o", APIFlavorOpenAI, "anthropic_messages", ProviderVendorOpenAI},
		{"anthropic account, openai_responses", VendorAnthropic, "claude-sonnet", APIFlavorAnthropic, "openai_responses", ProviderVendorAnthropic},
		{"anthropic account, openai_chat_completions", VendorAnthropic, "claude-sonnet", APIFlavorAnthropic, "openai_chat_completions", ProviderVendorAnthropic},
		{"anthropic account, anthropic_messages", VendorAnthropic, "claude-sonnet", APIFlavorAnthropic, "anthropic_messages", ProviderVendorAnthropic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			seedVendorAccount(t, store, now, "acc_key", vendorOwner, tc.vendor, vendorKey, "", tc.model, tc.modelFlavor)
			resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

			target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: tc.model, APIFlavor: tc.reqFlavor})
			if err != nil {
				t.Fatalf("Resolve(%s) = %v, want a vendor target", tc.reqFlavor, err)
			}
			if target.Provider != tc.wantProvider {
				t.Errorf("Provider = %q, want %q", target.Provider, tc.wantProvider)
			}
			if target.ResponsesMode != "" {
				t.Errorf("ResponsesMode = %q, want zero (translate) for %s", target.ResponsesMode, tc.name)
			}
			if target.Subscription {
				t.Error("Subscription = true, want false for an api-key target")
			}
		})
	}
}

// vendorTargetMayBeZero names the Target fields the hand-built vendor Target
// legitimately leaves at their zero value, each with a reason — the vendor
// analogue of targetFromMayLeaveZero. The assertion below fails on any OTHER
// zero field, so a field added to Target that a vendor Target should carry
// cannot be silently forgotten here. It describes the openai_responses
// (passthrough) shape, so ResponsesMode is deliberately absent.
var vendorTargetMayBeZero = map[string]bool{
	"VendorGroupID":               true, // set only by the group resolver after it picks a member; an account-built target never carries it
	"DecisionsMode":               true, // only a decision request's target serves the decision endpoints (vendorDecisionTargetMayBeZero)
	"SystemOneMode":               true, // only a decision request's target serves the decision endpoints (vendorDecisionTargetMayBeZero)
	"VendorDecisionModel":         true, // set only on a decision request's target
	"DecisionEmulated":            true, // only an OpenAI subscription account emulating decisions sets it (#380), never an api-key target
	"ServerID":                    true, // a vendor target has no on-prem server
	"MessagesMode":                true, // zero == translate (the OpenAI shape has no messages passthrough)
	"OpportunisticMetrics":        true, // no per-app opportunistic-metrics toggle for a vendor
	"ResponsesLiveTimingsEnabled": true, // llama.cpp-only timings injection; N/A for a vendor
	"LiveProgressSupport":         true, // mapping-persisted verdict; a vendor carries none
	"LiveProgressSpecType":        true, // server_agent-only; N/A for a vendor
	"InstanceKey":                 true, // names an instance of a mapping; a vendor target addresses none
	"InstanceCapable":             true, // a vendor target runs no instances
	"InstancePool":                true, // a vendor target is not selected from a pool of instances
	"APITokenHeader":              true, // "" for an OpenAI vendor (Bearer default); set for Anthropic
	"ExtraHeaders":                true, // an API-KEY vendor target needs no static extra headers (subscription-only)
	"Masquerade":                  true, // no Claude-Code disguise on the API-KEY path (subscription-only)
	"VendorShareUsageWithMembers": true, // the owner's opt-in; these fixtures leave it off
	"Subscription":                true, // false on the API-KEY path -- its bearer rides in APIToken, not resolved at dispatch
	"OpenAIPathPrefix":            true, // empty => /v1; the api.openai.com vendor target uses the default (only an OpenAI-compatible preset sets it)
}

// vendorAnthropicMessagesTargetMayBeZero is the Anthropic api-key analogue for the
// anthropic_messages (passthrough) shape. It differs from the OpenAI set in exactly
// the places the two shapes differ: MessagesMode is non-zero (lossless native
// passthrough to /v1/messages — the whole point), so it is NOT listed, and
// APITokenHeader is non-zero (x-api-key), so it is NOT listed either; ResponsesMode
// is zero-OK (an Anthropic upstream has no Responses surface). ExtraHeaders stays
// zero-OK: AnthropicClient.ProxyNative guarantees anthropic-version itself.
var vendorAnthropicMessagesTargetMayBeZero = map[string]bool{
	"VendorGroupID":               true, // set only by the group resolver after it picks a member; an account-built target never carries it
	"DecisionsMode":               true, // only a decision request's target serves the decision endpoints (vendorDecisionTargetMayBeZero)
	"SystemOneMode":               true, // only a decision request's target serves the decision endpoints (vendorDecisionTargetMayBeZero)
	"VendorDecisionModel":         true, // set only on a decision request's target
	"DecisionEmulated":            true, // only an OpenAI subscription account emulating decisions sets it (#380), never an api-key target
	"ServerID":                    true, // a vendor target has no on-prem server
	"ResponsesMode":               true, // zero == translate; Anthropic has no Responses surface
	"OpportunisticMetrics":        true, // no per-app opportunistic-metrics toggle for a vendor
	"ResponsesLiveTimingsEnabled": true, // llama.cpp-only timings injection; N/A for a vendor
	"LiveProgressSupport":         true, // mapping-persisted verdict; a vendor carries none
	"LiveProgressSpecType":        true, // server_agent-only; N/A for a vendor
	"InstanceKey":                 true, // names an instance of a mapping; a vendor target addresses none
	"InstanceCapable":             true, // a vendor target runs no instances
	"InstancePool":                true, // a vendor target is not selected from a pool of instances
	"ExtraHeaders":                true, // ProxyNative sets anthropic-version itself; an API-KEY target carries no static headers
	"Masquerade":                  true, // no Claude-Code disguise on the API-KEY path (subscription-only); the relay is verbatim
	"VendorShareUsageWithMembers": true, // the owner's opt-in; these fixtures leave it off
	"Subscription":                true, // false on the API-KEY path -- its x-api-key rides in APIToken, not resolved at dispatch
	"OpenAIPathPrefix":            true, // an Anthropic upstream speaks /v1/messages, not the OpenAI dialect; the prefix is N/A
}

// vendorOpenAICompatibleTargetMayBeZero is the OpenAI-compatible (x.ai / OpenRouter /
// Kilo / Gemini shim / custom) api-key analogue. It differs from the other two sets
// in what is NON-zero: Endpoint (the account's own root URL, not api.openai.com)
// and OpenAIPathPrefix (from the preset) are carried, so neither is listed. Both
// endpoint modes are zero by design: the compat vendors are translate-only and never
// enter the OpenAI-Responses / Anthropic-Messages passthrough branches.
var vendorOpenAICompatibleTargetMayBeZero = map[string]bool{
	"VendorGroupID":               true, // set only by the group resolver after it picks a member; an account-built target never carries it
	"DecisionsMode":               true, // only a decision request's target serves the decision endpoints (vendorDecisionTargetMayBeZero)
	"SystemOneMode":               true, // only a decision request's target serves the decision endpoints (vendorDecisionTargetMayBeZero)
	"VendorDecisionModel":         true, // set only on a decision request's target
	"DecisionEmulated":            true, // only an OpenAI subscription account emulating decisions sets it (#380), never an api-key target
	"ServerID":                    true, // a vendor target has no on-prem server
	"ResponsesMode":               true, // zero == translate; the compat vendors never pass Responses through
	"MessagesMode":                true, // zero == translate; the compat vendors never pass Messages through
	"OpportunisticMetrics":        true, // no per-app opportunistic-metrics toggle for a vendor
	"ResponsesLiveTimingsEnabled": true, // llama.cpp-only timings injection; N/A for a vendor
	"LiveProgressSupport":         true, // mapping-persisted verdict; a vendor carries none
	"LiveProgressSpecType":        true, // server_agent-only; N/A for a vendor
	"InstanceKey":                 true, // names an instance of a mapping; a vendor target addresses none
	"InstanceCapable":             true, // a vendor target runs no instances
	"InstancePool":                true, // a vendor target is not selected from a pool of instances
	"APITokenHeader":              true, // "" == Authorization: Bearer, which every compat vendor uses
	"ExtraHeaders":                true, // an API-KEY vendor target needs no static extra headers (subscription-only)
	"Masquerade":                  true, // no Claude-Code disguise on the API-KEY path (subscription-only)
	"VendorShareUsageWithMembers": true, // the owner's opt-in; these fixtures leave it off
	"Subscription":                true, // false on the API-KEY path -- its bearer rides in APIToken, not resolved at dispatch
}

// vendorDecisionTargetMayBeZero is the shape of an OpenAI api-key account's
// target for a DECISION request (ADR-100): its decision modes and the decision
// model mark are non-zero (the whole point), so they are NOT listed;
// ResponsesMode is zero-OK (a decision request is no Responses request).
var vendorDecisionTargetMayBeZero = map[string]bool{
	"DecisionEmulated":            true, // the native ADR-100 decision target; emulation is subscription-only (#380)
	"VendorGroupID":               true, // set only by the group resolver after it picks a member; an account-built target never carries it
	"ServerID":                    true, // a vendor target has no on-prem server
	"ResponsesMode":               true, // zero == translate; a decision request is no Responses request
	"MessagesMode":                true, // zero == translate (the OpenAI shape has no messages passthrough)
	"OpportunisticMetrics":        true, // no per-app opportunistic-metrics toggle for a vendor
	"ResponsesLiveTimingsEnabled": true, // llama.cpp-only timings injection; N/A for a vendor
	"LiveProgressSupport":         true, // mapping-persisted verdict; a vendor carries none
	"LiveProgressSpecType":        true, // server_agent-only; N/A for a vendor
	"InstanceKey":                 true, // names an instance of a mapping; a vendor target addresses none
	"InstanceCapable":             true, // a vendor target runs no instances
	"InstancePool":                true, // a vendor target is not selected from a pool of instances
	"APITokenHeader":              true, // "" for an OpenAI vendor (Bearer default)
	"ExtraHeaders":                true, // an API-KEY vendor target needs no static extra headers (subscription-only)
	"Masquerade":                  true, // no Claude-Code disguise on the API-KEY path (subscription-only)
	"VendorShareUsageWithMembers": true, // the owner's opt-in; these fixtures leave it off
	"Subscription":                true, // false on the API-KEY path -- its bearer rides in APIToken, not resolved at dispatch
	"OpenAIPathPrefix":            true, // empty => /v1; the api.openai.com vendor target uses the default
}

// TestVendorAccountTargetCompleteness is the vendor-Target analogue of
// TestTargetFromPopulatesEveryField: it reflects over the built Target and
// requires every field not named in the shape's may-be-zero set to be non-zero,
// so a new Target field that a vendor target should populate is caught here too.
// The openai_responses and anthropic_messages cases are the api-key shapes whose
// endpoint mode is non-zero (lossless native passthrough), so the mode is NOT in
// that shape's may-be-zero set; the openai_compatible case is translate-only, so
// both modes ARE in its set but Endpoint and OpenAIPathPrefix are not. The
// translate shapes leave the mode zero by design and are pinned in
// TestVendorAccountAPIKeyTranslateFlavorsLeaveResponsesModeZero and
// TestVendorAccountTranslateFlavorsLeaveMessagesModeZero.
func TestVendorAccountTargetCompleteness(t *testing.T) {
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	openAIAcc := VendorAccount{ID: "acc_openai", OwnerUserID: vendorOwner, Vendor: VendorOpenAI, AuthType: VendorAuthAPIKey, Status: VendorAccountStatusActive, APIKey: vendorKey, CreatedAt: now, UpdatedAt: now}
	openAIModel := VendorAccountModel{AccountID: "acc_openai", GatewayModel: "gpt-4o", UpstreamModel: "gpt-4o-2024", APIFlavor: APIFlavorOpenAI}
	anthropicAcc := VendorAccount{ID: "acc_anthropic", OwnerUserID: vendorOwner, Vendor: VendorAnthropic, AuthType: VendorAuthAPIKey, Status: VendorAccountStatusActive, APIKey: vendorKey, CreatedAt: now, UpdatedAt: now}
	anthropicModel := VendorAccountModel{AccountID: "acc_anthropic", GatewayModel: "claude-sonnet", UpstreamModel: "claude-sonnet-4-5", APIFlavor: APIFlavorAnthropic}
	xaiAcc := VendorAccount{ID: "acc_xai", OwnerUserID: vendorOwner, Vendor: VendorXAI, AuthType: VendorAuthAPIKey, Status: VendorAccountStatusActive, APIKey: vendorKey, BaseURL: "https://api.x.ai", CreatedAt: now, UpdatedAt: now}
	xaiModel := VendorAccountModel{AccountID: "acc_xai", GatewayModel: "grok-4", UpstreamModel: "grok-4", APIFlavor: APIFlavorOpenAI}

	cases := []struct {
		name      string
		target    Target
		mayBeZero map[string]bool
	}{
		// OpenAI api-key + openai_responses: ResponsesMode passthrough.
		{"openai_responses", vendorAccountTarget(openAIAcc, openAIModel, "gpt-4o", APIFlavorOpenAI, "openai_responses"), vendorTargetMayBeZero},
		// Anthropic api-key + anthropic_messages: MessagesMode passthrough.
		{"anthropic_messages", vendorAccountTarget(anthropicAcc, anthropicModel, "claude-sonnet", APIFlavorAnthropic, "anthropic_messages"), vendorAnthropicMessagesTargetMayBeZero},
		// OpenAI-compatible (x.ai) api-key: translate-only, Endpoint + OpenAIPathPrefix carried.
		{"openai_compatible", vendorAccountTarget(xaiAcc, xaiModel, "grok-4", APIFlavorOpenAI, "openai_chat"), vendorOpenAICompatibleTargetMayBeZero},
		// OpenAI api-key + a decision request for the decision model: the decision modes and mark.
		{"decisions", vendorDecisionTarget(t, openAIAcc), vendorDecisionTargetMayBeZero},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tv := reflect.ValueOf(tc.target)
			tt := tv.Type()
			for i := 0; i < tt.NumField(); i++ {
				name := tt.Field(i).Name
				if tc.mayBeZero[name] {
					continue
				}
				if tv.Field(i).IsZero() {
					t.Fatalf("vendorAccountTarget left Target.%s at its zero value. If a vendor Target should carry it, wire it in vendorAccountTarget (internal/routing/resolver.go); if it is legitimately zero, add %q to the %s may-be-zero set with a reason.", name, name, tc.name)
				}
			}
		})
	}
}

// vendorDecisionTarget builds acc's target for a /v1/decisions request for the
// decision model through the builder Resolve uses.
func vendorDecisionTarget(t *testing.T, acc VendorAccount) Target {
	t.Helper()
	m := VendorAccountModel{AccountID: acc.ID, GatewayModel: "oa/gpt-6-luna", UpstreamModel: "gpt-6-luna", APIFlavor: APIFlavorOpenAI}
	req := inference.Request{Model: "oa/gpt-6-luna", APIFlavor: APIFlavorOpenAIDecisions, RequiredCapabilities: []string{CapabilityAnyDecision}}
	target, ok := vendorAccountModelTarget(acc, m, ownerToken(), req, APIFlavorDecisions)
	if !ok {
		t.Fatal("vendorAccountModelTarget built no decision target for the OpenAI api-key decision model")
	}
	return target
}

// TestOpenAICompatibleVendorResolvesToTranslateTarget pins the OpenAI-compatible
// vendor shape end to end through Resolve: the shared vendor_openai provider kind
// against the account's own stored root, the preset's path prefix, Bearer auth,
// and -- for EVERY inbound flavor, openai_responses and anthropic_messages
// included -- translate-only (both endpoint modes empty). The two passthrough
// branches are keyed on VendorOpenAI / VendorAnthropic, so a compat vendor must
// never enter them.
func TestOpenAICompatibleVendorResolvesToTranslateTarget(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	acc := VendorAccount{
		ID: "acc_xai", OwnerUserID: vendorOwner, Vendor: VendorXAI, AuthType: VendorAuthAPIKey,
		Status: VendorAccountStatusActive, APIKey: vendorKey, BaseURL: "https://api.x.ai", CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateVendorAccount(context.Background(), acc); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetVendorAccountModels(context.Background(), acc.ID, []VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "grok-4", UpstreamModel: "grok-4", APIFlavor: APIFlavorOpenAI},
	}); err != nil {
		t.Fatalf("models: %v", err)
	}
	r := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	// Both inbound dialects translate (no passthrough) for every flavor.
	for _, flavor := range []string{"openai_chat", "openai_responses", "anthropic_messages"} {
		target, err := r.Resolve(context.Background(), ownerToken(), inference.Request{Model: "grok-4", APIFlavor: flavor})
		if err != nil {
			t.Fatalf("resolve %s: %v", flavor, err)
		}
		if target.Provider != ProviderVendorOpenAI {
			t.Errorf("%s Provider = %q, want %q", flavor, target.Provider, ProviderVendorOpenAI)
		}
		if target.Endpoint != "https://api.x.ai" {
			t.Errorf("%s Endpoint = %q, want https://api.x.ai", flavor, target.Endpoint)
		}
		if target.OpenAIPathPrefix != "/v1" {
			t.Errorf("%s OpenAIPathPrefix = %q, want /v1", flavor, target.OpenAIPathPrefix)
		}
		if target.APITokenHeader != "" {
			t.Errorf("%s APITokenHeader = %q, want empty (Bearer)", flavor, target.APITokenHeader)
		}
		if target.ResponsesMode != "" || target.MessagesMode != "" {
			t.Errorf("%s modes = (%q,%q), want translate (empty,empty)", flavor, target.ResponsesMode, target.MessagesMode)
		}
		if got := strings.Join(target.APIFlavors, ","); got != APIFlavorOpenAI+","+APIFlavorAnthropic {
			t.Errorf("%s APIFlavors = %q, want openai,anthropic", flavor, got)
		}
		if target.VendorAccountID != acc.ID {
			t.Errorf("%s VendorAccountID = %q, want %q", flavor, target.VendorAccountID, acc.ID)
		}
	}
}

// TestOpenAICompatibleVendorEmptyBaseURLFailsClosed pins the defence in depth for
// a compat account stored without a root URL: it must not build a hostless target
// (which would dial "/v1/chat/completions" with no host) but fall through to a
// no-route error. Create-time validation normally prevents the state.
func TestOpenAICompatibleVendorEmptyBaseURLFailsClosed(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	acc := VendorAccount{
		ID: "acc_custom", OwnerUserID: vendorOwner, Vendor: VendorOpenAICompatible, AuthType: VendorAuthAPIKey,
		Status: VendorAccountStatusActive, APIKey: vendorKey, BaseURL: "", CreatedAt: now, UpdatedAt: now,
	}
	must(t, store.CreateVendorAccount(context.Background(), acc))
	must(t, store.SetVendorAccountModels(context.Background(), acc.ID, []VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "m", UpstreamModel: "m", APIFlavor: APIFlavorOpenAI},
	}))
	r := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
	_, err := r.Resolve(context.Background(), ownerToken(), inference.Request{Model: "m", APIFlavor: "openai_chat"})
	if !errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("resolve with empty BaseURL = %v, want ErrNoModelRoute", err)
	}
}

// TestVendorAccountTargetNativeGemini pins the native Google Gemini target: the
// vendor_gemini provider kind against the account's own root, x-goog-api-key
// auth (not Bearer), and translate-only (both endpoint modes zero).
func TestVendorAccountTargetNativeGemini(t *testing.T) {
	acc := VendorAccount{Vendor: VendorGoogleNative, AuthType: VendorAuthAPIKey, BaseURL: "https://generativelanguage.googleapis.com"}
	tgt := vendorAccountTarget(acc, VendorAccountModel{}, "gemini-2.5-pro", "openai", "openai_chat_completions")
	if tgt.Provider != ProviderVendorGemini {
		t.Fatalf("provider = %q", tgt.Provider)
	}
	if tgt.Endpoint != "https://generativelanguage.googleapis.com" {
		t.Fatalf("endpoint = %q", tgt.Endpoint)
	}
	if tgt.APITokenHeader != "x-goog-api-key" {
		t.Fatalf("token header = %q", tgt.APITokenHeader)
	}
	if tgt.OpenAIPathPrefix != "" {
		t.Fatalf("OpenAIPathPrefix = %q, want empty (the client owns the /v1beta path)", tgt.OpenAIPathPrefix)
	}
	if tgt.MessagesMode != "" || tgt.ResponsesMode != "" {
		t.Fatalf("expected translate modes, got messages=%q responses=%q", tgt.MessagesMode, tgt.ResponsesMode)
	}
	if got := strings.Join(tgt.APIFlavors, ","); got != APIFlavorOpenAI+","+APIFlavorAnthropic {
		t.Fatalf("APIFlavors = %q, want openai,anthropic", got)
	}
}

// TestVendorAccountModelTargetNativeFailClosed pins that a native Gemini account
// stored without a root URL fails closed like every other preset vendor:
// ok == false means "no target, fall through", not an error.
func TestVendorAccountModelTargetNativeFailClosed(t *testing.T) {
	acc := VendorAccount{Vendor: VendorGoogleNative, AuthType: VendorAuthAPIKey, BaseURL: ""}
	if _, ok := vendorAccountModelTarget(acc, VendorAccountModel{}, ownerToken(), inference.Request{Model: "gemini-2.5-pro"}, "openai"); ok {
		t.Fatal("empty BaseURL for a preset vendor must fail closed")
	}
}

// TestVendorAccountTargetShimGoogleUnchanged locks the shim google account from
// the other side: it must keep resolving to the OpenAI-compatible client with
// the "/v1beta/openai" prefix and Bearer auth, never captured by the native
// Gemini branch.
func TestVendorAccountTargetShimGoogleUnchanged(t *testing.T) {
	acc := VendorAccount{Vendor: VendorGoogle, AuthType: VendorAuthAPIKey, BaseURL: "https://generativelanguage.googleapis.com"}
	tgt := vendorAccountTarget(acc, VendorAccountModel{}, "gemini-2.5-pro", "openai", "openai_chat_completions")
	if tgt.Provider != ProviderVendorOpenAI {
		t.Fatalf("provider = %q, want the OpenAI-compatible shim client", tgt.Provider)
	}
	if tgt.OpenAIPathPrefix != "/v1beta/openai" {
		t.Fatalf("path prefix = %q, want /v1beta/openai (the shim)", tgt.OpenAIPathPrefix)
	}
	if tgt.APITokenHeader != "" {
		t.Fatalf("token header = %q, want \"\" (Bearer default)", tgt.APITokenHeader)
	}
	if tgt.Endpoint != acc.BaseURL {
		t.Fatalf("endpoint = %q, want the account base URL", tgt.Endpoint)
	}
}

// TestVendorTargetCarriesUsageSharingFacts pins the two facts every vendor target
// carries so the usage-limit header gate can decide without a store read: the
// owning user and the owner's share-usage opt-in. It holds for the api-key target
// and for both subscription targets.
func TestVendorTargetCarriesUsageSharingFacts(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	base := VendorAccount{
		ID: "acc_su", OwnerUserID: "u-owner", Status: VendorAccountStatusActive,
		ShareUsageWithMembers: true, CreatedAt: now, UpdatedAt: now,
	}
	m := VendorAccountModel{AccountID: "acc_su", GatewayModel: "m", UpstreamModel: "m", APIFlavor: APIFlavorAnthropic}
	apiKey, sub := base, base
	apiKey.Vendor, apiKey.AuthType = VendorAnthropic, VendorAuthAPIKey
	sub.Vendor, sub.AuthType = VendorAnthropic, VendorAuthSubscription
	subOpenAI := sub
	subOpenAI.Vendor = VendorOpenAI

	cases := []struct {
		name   string
		target Target
	}{
		{"api_key", vendorAccountTarget(apiKey, m, "m", APIFlavorAnthropic, "anthropic_messages")},
		{"subscription_anthropic", vendorSubscriptionAnthropicTarget(sub, m, "m", APIFlavorAnthropic, "anthropic_messages")},
		{"subscription_openai", vendorSubscriptionOpenAITarget(subOpenAI, m, "m", APIFlavorOpenAI, "openai_chat")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.target.VendorAccountOwnerUserID != "u-owner" {
				t.Errorf("VendorAccountOwnerUserID = %q, want u-owner", tc.target.VendorAccountOwnerUserID)
			}
			if !tc.target.VendorShareUsageWithMembers {
				t.Error("VendorShareUsageWithMembers = false, want true")
			}
		})
	}
	off := apiKey
	off.ShareUsageWithMembers = false
	if vendorAccountTarget(off, m, "m", APIFlavorAnthropic, "anthropic_messages").VendorShareUsageWithMembers {
		t.Error("an account without the opt-in stamped VendorShareUsageWithMembers = true")
	}
}

// TestResolveSkipVendorAccounts proves SkipVendorAccounts drops the vendor branch
// in both routing modes: with a same-named self-hosted mapping the request goes
// there even under vendor_first, and without one it finds no route (no vendor
// fallback under fallback_only either).
func TestResolveSkipVendorAccounts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	selfHosted := func(store *MemoryStore) {
		must(t, store.CreateAIServer(ctx, AIServer{ID: "srv_fast", Name: "srv_fast", Domain: "srv_fast.test", Status: ServerStatusActive, HealthStatus: HealthHealthy, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateApplication(ctx, Application{ID: "app_fast", ServerID: "srv_fast", Type: ProviderMock, Port: 8000, Scheme: "http", APIFlavors: []string{APIFlavorOpenAI}, Priority: 10, Weight: 50, TimeoutMS: 30000, AffinityTTLSeconds: 1800, Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateMapping(ctx, ModelMapping{ID: "map_fast", ApplicationID: "app_fast", GatewayModelName: "shared-model", AppModelName: "self-hosted-7b", Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.UpsertTelemetry(ctx, ServerTelemetry{ServerID: "srv_fast", ReportedAt: now, LatencyMS: 100, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: now}))
	}
	req := inference.Request{Model: "shared-model", APIFlavor: "openai_chat", SkipVendorAccounts: true}

	t.Run("vendor_first serves the self-hosted mapping", func(t *testing.T) {
		store := NewMemoryStore()
		selfHosted(store)
		seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "shared-model", APIFlavorOpenAI)
		target, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		if err != nil {
			t.Fatalf("Resolve = %v, want the self-hosted target", err)
		}
		if target.VendorAccountID != "" || target.RouteID != "map_fast" {
			t.Fatalf("target = %#v, want the self-hosted map_fast target", target)
		}
	})
	for _, mode := range []string{vendorRoutingModeVendorFirst, vendorRoutingModeFallbackOnly} {
		t.Run(mode+" without a self-hosted route finds none", func(t *testing.T) {
			store := NewMemoryStore()
			seedVendorAccount(t, store, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "shared-model", APIFlavorOpenAI)
			target, err := vendorResolver(store, now, true, mode).Resolve(ctx, ownerToken(), req)
			if !errors.Is(err, ErrNoModelRoute) {
				t.Fatalf("Resolve = %#v, %v; want ErrNoModelRoute (vendor accounts skipped)", target, err)
			}
		})
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// The re-resolves that look for another member of a vendor account group (the 429
// failover and the vendor cost gate) probe first (inference.Request.ProbeVendorAccounts)
// and resolve for real only when the probe found a member. These tests put a
// self-hosted mapping under the group's own model name, which the real re-resolve of an
// exhausted group lands on in vendor_first mode.

// probeWaitBound is how long a request whose group ran out of members may take at
// most in these tests: well under the one-second admission timeout of the busy
// self-hosted mapping, so a request that waited in its queue fails the bound.
const probeWaitBound = 700 * time.Millisecond

// occupySelfHosted takes the one slot of srv_self (seedSelfHostedModelWith with a cap
// of 1), so a resolve that lands on its mapping parks in the admission queue.
func occupySelfHosted(srv *Server) {
	srv.Active.Add(ActiveRequest{ID: "occupier", ServerID: "srv_self", UserID: "usr_other", StartedAt: time.Now()})
}

// groupTokenPinned reports whether the group bearer holds an affinity pin for the
// group's model on the OpenAI flavor (a chat request without a session id).
func groupTokenPinned(t *testing.T, routes *routing.MemoryStore) bool {
	t.Helper()
	_, ok, err := routes.Affinity(context.Background(), routing.AffinityKey{APITokenID: vgToken().ID, Model: vgGroupModel, APIFlavor: routing.APIFlavorOpenAI})
	if err != nil {
		t.Fatalf("Affinity: %v", err)
	}
	return ok
}

// assertRealReResolvePins is the control of the "no pin" tests: the same re-resolve
// without the probe -- every member excluded -- lands on the self-hosted mapping and
// pins the group bearer to it under the key groupTokenPinned reads.
func assertRealReResolvePins(t *testing.T, srv *Server, routes *routing.MemoryStore) {
	t.Helper()
	req := inference.Request{Model: vgGroupModel, APIFlavor: "openai_chat_completions", ExcludeVendorAccountIDs: []string{"acc_a", "acc_b"}}
	target, err := srv.Resolver.Resolve(context.Background(), vgToken(), req)
	if err != nil || target.RouteID != "map_self" {
		t.Fatalf("control: real re-resolve = %q, %v; want the self-hosted map_self", target.RouteID, err)
	}
	if !groupTokenPinned(t, routes) {
		t.Fatal("control: the real re-resolve must pin the self-hosted target")
	}
}

// Every member blocked by its cost limit, and the self-hosted mapping of the group's
// model at its cap: the request is refused with the cost limit's 429 at once. Before
// the probe the last re-resolve parked in the mapping's admission queue and answered
// its 503 timeout.
func TestVendorGateGroupExhaustedAnswers429NotAdmissionTimeout(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	seedSelfHostedModelWith(t, routes, vgGroupModel, 1, 1)
	occupySelfHosted(srv)
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
		"acc_b": {vendorReading(portal.VendorLimitPerUser, "acc_b", portal.VendorLimitBlocked)},
	})

	start := time.Now()
	_, _, err := gateResolve(t, srv, vgGroupModel)
	elapsed := time.Since(start)

	wantVendorCostLimit(t, err, portal.VendorLimitTotal)
	if elapsed > probeWaitBound {
		t.Fatalf("refusal took %s, want it at once (no wait in the self-hosted admission queue)", elapsed)
	}
}

// The same over HTTP: the client gets the 429 limit.vendor_cost_exceeded, never 503.
func TestVendorGateHTTPGroupExhaustedAnswers429(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	seedSelfHostedModelWith(t, routes, vgGroupModel, 1, 1)
	occupySelfHosted(srv)
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
		"acc_b": {vendorReading(portal.VendorLimitTotal, "acc_b", portal.VendorLimitBlocked)},
	})

	rec := vgPost(t, srv, "/v1/chat/completions", vgChatBody)

	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), codeLimitVendorCostExceeded) {
		t.Fatalf("status = %d body = %s, want 429 %s", rec.Code, rec.Body.String(), codeLimitVendorCostExceeded)
	}
}

// Every member blocked by its cost limit, and the self-hosted mapping free: the
// refusal leaves no affinity pin behind. Before the probe the last re-resolve landed on
// the self-hosted mapping, pinned the bearer to it, and was then thrown away.
func TestVendorGateGroupExhaustedWritesNoAffinity(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	seedSelfHostedModel(t, routes, vgGroupModel)
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
		"acc_b": {vendorReading(portal.VendorLimitTotal, "acc_b", portal.VendorLimitBlocked)},
	})

	_, _, err := gateResolve(t, srv, vgGroupModel)

	wantVendorCostLimit(t, err, portal.VendorLimitTotal)
	if groupTokenPinned(t, routes) {
		t.Fatal("the refused request left an affinity pin to the self-hosted mapping")
	}
	assertRealReResolvePins(t, srv, routes)
}

// newCompatGroupServerWithRoutes is newCompatGroupServer that also returns the route
// store.
func newCompatGroupServerWithRoutes(t *testing.T, a, b *chatVendorStub) (*Server, *routing.MemoryStore) {
	t.Helper()
	srv, routes, cipher := newVendorGroupTestServer(t, provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorOpenAI: provider.NewOpenAICompatibleClient(&http.Client{}),
	}, provider.NewMock()))
	seedVendorGroupAccount(t, routes, cipher, "acc_a", routing.VendorOpenAICompatible, a.srv.URL, "a/", "sk-a")
	seedVendorGroupAccount(t, routes, cipher, "acc_b", routing.VendorOpenAICompatible, b.srv.URL, "b/", "sk-b")
	seedVendorGroup(t, routes, vgGroupID, routing.VendorOpenAICompatible, "grp/", "acc_a", "acc_b")
	return srv, routes
}

// Both members answer 429, and the self-hosted mapping of the group's model is at its
// cap: the client gets the last member's answer at once. Before the probe the last
// failover re-resolve parked in the mapping's admission queue first.
func TestFailoverGroupExhaustedDoesNotWaitOnSelfHosted(t *testing.T) {
	a := newChatVendorStub(t, "A", http.StatusTooManyRequests, "")
	b := newChatVendorStub(t, "B", http.StatusTooManyRequests, "")
	srv, routes := newCompatGroupServerWithRoutes(t, a, b)
	seedSelfHostedModelWith(t, routes, vgGroupModel, 1, 1)
	occupySelfHosted(srv)

	start := time.Now()
	rec := vgPost(t, srv, "/v1/chat/completions", vgChatBody)
	elapsed := time.Since(start)

	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "provider.unavailable") {
		t.Fatalf("status = %d body = %s, want the translate path's 502 provider.unavailable", rec.Code, rec.Body.String())
	}
	if a.calls.Load() != 1 || b.calls.Load() != 1 {
		t.Fatalf("upstream calls A=%d B=%d, want exactly one each", a.calls.Load(), b.calls.Load())
	}
	if elapsed > probeWaitBound {
		t.Fatalf("answer took %s, want it at once (no wait in the self-hosted admission queue)", elapsed)
	}
	assertOneVendorUsageRow(t, srv, "acc_b", vgGroupID)
}

// Both members answer 429, and the self-hosted mapping is free: the failover leaves no
// affinity pin behind. Before the probe the last failover re-resolve pinned the bearer
// to the self-hosted mapping, whose target it then discarded.
func TestFailoverGroupExhaustedWritesNoAffinity(t *testing.T) {
	a := newChatVendorStub(t, "A", http.StatusTooManyRequests, "")
	b := newChatVendorStub(t, "B", http.StatusTooManyRequests, "")
	srv, routes := newCompatGroupServerWithRoutes(t, a, b)
	seedSelfHostedModel(t, routes, vgGroupModel)

	rec := vgPost(t, srv, "/v1/chat/completions", vgChatBody)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %s, want 502", rec.Code, rec.Body.String())
	}
	if groupTokenPinned(t, routes) {
		t.Fatal("the failover left an affinity pin to the self-hosted mapping")
	}
	assertRealReResolvePins(t, srv, routes)
}

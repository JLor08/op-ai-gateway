// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// The portal -> gateway seam end to end: usage rows on an api-key vendor account,
// priced at read time by the real portal service (a price override for the model,
// 8 $ per million output tokens), put the account's total cap past its tolerance,
// and a /v1/chat/completions request served by that account is refused with the
// vendor cost limit's 429. Nothing in between is faked: the gate asks the real
// portal.Service for VendorLimitsFor, which reads the limit from the route store
// and the spend from the shared usage recorder.
func TestVendorCostLimitEndToEndPricedSpendRefuses(t *testing.T) {
	ctx := context.Background()
	stub := newChatVendorStub(t, "a", 0, "")
	srv, routes, cipher := newVendorGroupTestServer(t, provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorOpenAI: provider.NewOpenAICompatibleClient(&http.Client{}),
	}, provider.NewMock()))
	if _, ok := srv.Portal.(*portal.Service); !ok {
		t.Fatalf("srv.Portal = %T, want the real *portal.Service", srv.Portal)
	}
	seedVendorGroupAccount(t, routes, cipher, "acc_a", routing.VendorOpenAICompatible, stub.srv.URL, "a/", "sk-a")

	system := auth.Token{UserID: "usr_va_sys", Scopes: []string{"gateway:use", "admin", "system"}}
	prices := `{"` + vgUpstream + `":{"input":2,"output":8}}`
	if _, err := srv.Portal.UpdateSystemSettings(ctx, system, portal.UpdateSystemSettingsRequest{VendorModelPriceOverrides: &prices}); err != nil {
		t.Fatalf("UpdateSystemSettings: %v", err)
	}
	// 1 $ total cap, 10 % tolerance: 2 $ of spend is past the band.
	if err := routes.SetVendorAccountCostLimit(ctx, routing.VendorAccountCostLimit{
		AccountID: "acc_a", Scope: routing.VendorCostLimitTotal, Amount: 1, Currency: "USD", Period: routing.LimitPeriodMonth, TolerancePct: 10,
	}); err != nil {
		t.Fatalf("SetVendorAccountCostLimit: %v", err)
	}
	// Another user's two requests this month, 1 $ each (125 000 output tokens at 8 $/M).
	now := time.Now().UTC()
	for _, id := range []string{"evt_1", "evt_2"} {
		if err := srv.Usage.Record(usage.Event{
			ID: id, UserID: "usr_va_b", AccountID: "acc_a", Model: "a/" + vgUpstream, ProviderModel: vgUpstream,
			OutputTokens: 125000, CreatedAt: now, VendorWindowPct: -1,
		}); err != nil {
			t.Fatalf("Record %s: %v", id, err)
		}
	}

	// The request is the first read: the gate's own VendorLimitsFor call prices
	// the rows, nothing is cached before it.
	rec := vgPost(t, srv, "/v1/chat/completions", `{"model":"a/`+vgUpstream+`","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v; body = %s", err, rec.Body.String())
	}
	// The bearer is the account's owner: the operator sentence (ruling R5).
	if got.Error.Code != "limit.vendor_cost_exceeded" || got.Error.Message != "this vendor account's cost limit is reached; raise it in the account's limits" {
		t.Fatalf("error = %+v", got.Error)
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}
	if n := stub.calls.Load(); n != 0 {
		t.Fatalf("vendor calls = %d, want 0", n)
	}

	// What the gate read: the real portal priced the two rows at 2 $.
	readings, err := srv.Portal.VendorLimitsFor(ctx, vgToken(), "acc_a")
	if err != nil || len(readings) != 1 || readings[0].Kind != portal.VendorLimitTotal || readings[0].Status != portal.VendorLimitBlocked {
		t.Fatalf("VendorLimitsFor = %+v, %v; want one blocked total reading", readings, err)
	}
	if readings[0].Spend < 1.99 || readings[0].Spend > 2.01 {
		t.Fatalf("priced spend = %v, want 2 $", readings[0].Spend)
	}
}

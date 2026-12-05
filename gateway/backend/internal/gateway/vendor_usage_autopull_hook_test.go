// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"sync"
	"testing"
	"time"
)

// autoPullPortalStub records the accounts the traffic hook was called for.
type autoPullPortalStub struct {
	portal.API
	mu    sync.Mutex
	calls []string
}

func (p *autoPullPortalStub) AutoRefreshVendorAccountUsage(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, id)
}

func (p *autoPullPortalStub) recorded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// A served vendor request hands its account to the portal's traffic-coupled usage
// pull exactly once; a self-hosted request never does.
func TestRecordUsageTriggersTheVendorUsageAutoPull(t *testing.T) {
	srv := NewTestServer()
	stub := &autoPullPortalStub{}
	srv.Portal = stub
	tok := auth.Token{ID: "tok", UserID: "usr_auto"}

	vendor := routing.Target{RouteID: "vendor:acc_x:gpt-4o", Provider: routing.ProviderVendorOpenAI, VendorAccountID: "acc_x"}
	srv.recordUsage(time.Now(), tok, inference.Request{Model: "gpt-4o"}, vendor, provider.Response{}, "", "success", usageMeta{}, "req_auto_1", nil, nil)
	if got := stub.recorded(); len(got) != 1 || got[0] != "acc_x" {
		t.Fatalf("hook calls after a vendor request = %v, want [acc_x]", got)
	}

	selfHosted := routing.Target{RouteID: "map_1", Provider: routing.ProviderOllama, ServerID: "srv1"}
	srv.recordUsage(time.Now(), tok, inference.Request{Model: "m"}, selfHosted, provider.Response{}, "", "success", usageMeta{}, "req_auto_2", nil, nil)
	if got := stub.recorded(); len(got) != 1 {
		t.Fatalf("hook calls after a self-hosted request = %v, want still 1", got)
	}
}

// Without a portal (a deployment or test wiring that has none) recordUsage still
// serves a vendor request.
func TestRecordUsageVendorWithoutPortalDoesNotPanic(t *testing.T) {
	srv := NewTestServer()
	srv.Portal = nil
	vendor := routing.Target{RouteID: "vendor:acc_x:gpt-4o", Provider: routing.ProviderVendorOpenAI, VendorAccountID: "acc_x"}
	srv.recordUsage(time.Now(), auth.Token{ID: "tok", UserID: "usr_nop"}, inference.Request{Model: "gpt-4o"}, vendor, provider.Response{}, "", "success", usageMeta{}, "req_auto_3", nil, nil)
}

// Only a served request triggers the pull: an error row does not.
func TestRecordUsageErrorRowDoesNotTriggerTheVendorUsageAutoPull(t *testing.T) {
	srv := NewTestServer()
	stub := &autoPullPortalStub{}
	srv.Portal = stub
	vendor := routing.Target{RouteID: "vendor:acc_x:gpt-4o", Provider: routing.ProviderVendorOpenAI, VendorAccountID: "acc_x"}
	srv.recordUsage(time.Now(), auth.Token{ID: "tok", UserID: "usr_err"}, inference.Request{Model: "gpt-4o"}, vendor, provider.Response{}, "upstream_error", "error", usageMeta{}, "req_auto_err", nil, nil)
	if got := stub.recorded(); len(got) != 0 {
		t.Fatalf("hook calls after an error row = %v, want none", got)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

func TestVendorWindowReadingAnthropic(t *testing.T) {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.4237")
	h.Set("Anthropic-Ratelimit-Unified-7d-Reset", "1780000000")
	r, ok := parseVendorWindowReading(routing.ProviderVendorAnthropic, h)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if r.Pct < 42.36 || r.Pct > 42.38 {
		t.Fatalf("Pct = %v, want 42.37", r.Pct)
	}
	if r.ResetAt == nil || r.ResetAt.Unix() != 1780000000 {
		t.Fatalf("ResetAt = %v, want epoch 1780000000", r.ResetAt)
	}
	if r.Minutes != 10080 || r.FamilyOther {
		t.Fatalf("Minutes/FamilyOther = %d/%v, want 10080/false", r.Minutes, r.FamilyOther)
	}
}

func TestVendorWindowReadingCodex(t *testing.T) {
	h := http.Header{}
	h.Set("x-codex-secondary-used-percent", "61")
	h.Set("x-codex-secondary-reset-at", "1780000000")
	h.Set("x-codex-secondary-window-minutes", "43200")
	r, ok := parseVendorWindowReading(routing.ProviderVendorOpenAI, h)
	if !ok || r.Pct != 61 || r.Minutes != 43200 || r.FamilyOther {
		t.Fatalf("reading = %+v ok=%v, want pct 61 minutes 43200 family-other false", r, ok)
	}
	if r.ResetAt == nil || r.ResetAt.Unix() != 1780000000 {
		t.Fatalf("ResetAt = %v", r.ResetAt)
	}

	h.Del("x-codex-secondary-window-minutes")
	if r, ok = parseVendorWindowReading(routing.ProviderVendorOpenAI, h); !ok || r.Minutes != 0 {
		t.Fatalf("without window-minutes: %+v ok=%v, want Minutes 0", r, ok)
	}

	h.Set("x-codex-gpt-6-luna-primary-used-percent", "5")
	if r, ok = parseVendorWindowReading(routing.ProviderVendorOpenAI, h); !ok || !r.FamilyOther {
		t.Fatalf("with another family: %+v ok=%v, want FamilyOther true", r, ok)
	}
}

func TestVendorWindowReadingNoHeaders(t *testing.T) {
	for _, p := range []string{routing.ProviderVendorAnthropic, routing.ProviderVendorOpenAI} {
		if _, ok := parseVendorWindowReading(p, http.Header{}); ok {
			t.Fatalf("%s: ok = true for no headers", p)
		}
	}
	if _, ok := parseVendorWindowReading(routing.ProviderOllama, http.Header{"X-Codex-Secondary-Used-Percent": {"1"}}); ok {
		t.Fatal("non-vendor provider must not parse")
	}
}

func TestVendorWindowReadingResetNormalisedToWholeSeconds(t *testing.T) {
	h := http.Header{}
	h.Set("x-codex-secondary-used-percent", "10")
	h.Set("x-codex-secondary-reset-at", "1780000000.734")
	r, ok := parseVendorWindowReading(routing.ProviderVendorOpenAI, h)
	if !ok || r.ResetAt == nil {
		t.Fatalf("reading = %+v ok=%v", r, ok)
	}
	if r.ResetAt.Nanosecond() != 0 || r.ResetAt.Location() != time.UTC || r.ResetAt.Unix() != 1780000000 {
		t.Fatalf("ResetAt = %v, want whole second UTC", r.ResetAt)
	}
}

func TestRecordUsageStoresVendorWindowReading(t *testing.T) {
	srv := NewTestServer()
	h := http.Header{}
	h.Set("x-codex-secondary-used-percent", "61")
	h.Set("x-codex-secondary-reset-at", "1780000000")
	h.Set("x-codex-secondary-window-minutes", "43200")
	h.Set("x-codex-gpt-6-luna-primary-used-percent", "5")
	target := routing.Target{RouteID: "vendor:acc_w:gpt-4o", Provider: routing.ProviderVendorOpenAI, VendorAccountID: "acc_w"}
	srv.recordUsage(time.Now(), auth.Token{ID: "tok", UserID: "usr_vw"}, inference.Request{Model: "gpt-4o"}, target, provider.Response{}, "", "success", usageMeta{}, "req_vw", nil, h)
	e := srv.Usage.ByUser("usr_vw")[0]
	if e.VendorWindowPct != 61 || e.VendorWindowMinutes != 43200 || !e.VendorWindowFamilyOther ||
		e.VendorWindowResetAt == nil || e.VendorWindowResetAt.Unix() != 1780000000 {
		t.Fatalf("event window = %v/%v/%v/%v", e.VendorWindowPct, e.VendorWindowResetAt, e.VendorWindowMinutes, e.VendorWindowFamilyOther)
	}
}

func TestRecordUsageUnknownVendorWindowReading(t *testing.T) {
	srv := NewTestServer()
	h := http.Header{}
	h.Set("x-codex-secondary-used-percent", "61")
	cases := map[string]struct {
		target  routing.Target
		headers http.Header
	}{
		"selfhosted":      {routing.Target{RouteID: "map_1", Provider: routing.ProviderOllama, ServerID: "srv1"}, h},
		"vendornoheaders": {routing.Target{RouteID: "v", Provider: routing.ProviderVendorOpenAI, VendorAccountID: "acc_n"}, nil},
	}
	for name, tc := range cases {
		user := "usr_" + name
		srv.recordUsage(time.Now(), auth.Token{ID: "tok", UserID: user}, inference.Request{Model: "m"}, tc.target, provider.Response{}, "", "success", usageMeta{}, "req_"+name, nil, tc.headers)
		e := srv.Usage.ByUser(user)[0]
		if e.VendorWindowPct != -1 || e.VendorWindowResetAt != nil || e.VendorWindowMinutes != 0 || e.VendorWindowFamilyOther {
			t.Fatalf("%s: window = %v/%v/%v/%v, want -1/nil/0/false", name, e.VendorWindowPct, e.VendorWindowResetAt, e.VendorWindowMinutes, e.VendorWindowFamilyOther)
		}
	}
}

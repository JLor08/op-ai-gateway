// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// vendorCostReading is a vendor_cost reading of used against limitCap with a 10 %
// tolerance, resetting at codexTestReset.
func vendorCostReading(used, limitCap float64) LimitReading {
	return LimitReading{Kind: LimitKindVendorCost, Used: used, Cap: limitCap, Period: "month", Reset: codexTestReset, TolerancePct: 10}
}

// hiddenTotalReading is vendorCostReading with HideFigures set: an account total
// a non-operator may see as a status only.
func hiddenTotalReading(used, limitCap float64) LimitReading {
	r := vendorCostReading(used, limitCap)
	r.HideFigures = true
	return r
}

func TestFullestSkipsFailedVendorReading(t *testing.T) {
	energy := LimitReading{Kind: LimitKindTokenQuota, Used: 50, Cap: 100}
	failedVendor := vendorCostReading(0, 10)
	failedVendor.Failed = true

	got, ok := LimitStanding{energy, failedVendor}.Fullest()
	if !ok || got.Kind != LimitKindTokenQuota {
		t.Fatalf("Fullest() = (%v,%v), want the energy reading", got.Kind, ok)
	}
	if _, ok := (LimitStanding{failedVendor}).Fullest(); ok {
		t.Fatal("only a failed vendor reading: ok = true, want false")
	}
	// The energy rule is unchanged: a failed energy reading still hides everything.
	failedEnergy := LimitReading{Kind: LimitKindCostBudget, Cap: 1, Failed: true}
	if _, ok := (LimitStanding{energy, vendorCostReading(9, 10), failedEnergy}).Fullest(); ok {
		t.Fatal("failed energy reading: ok = true, want false")
	}
}

func TestVendorReadingBreachedHonoursTolerance(t *testing.T) {
	cases := []struct {
		name     string
		r        LimitReading
		breached bool
		band     bool
	}{
		{"below the limit", vendorCostReading(9.99, 10), false, false},
		{"at the limit", vendorCostReading(10, 10), false, true},
		{"inside the band", vendorCostReading(10.99, 10), false, true},
		{"at the band edge", vendorCostReading(11, 10), true, false},
		{"past the band", vendorCostReading(15, 10), true, false},
		{"no tolerance", LimitReading{Kind: LimitKindVendorCost, Used: 10, Cap: 10}, true, false},
		{"failed", LimitReading{Kind: LimitKindVendorCost, Used: 15, Cap: 10, TolerancePct: 10, Failed: true}, false, false},
		{"energy at its cap", LimitReading{Kind: LimitKindCostBudget, Used: 10, Cap: 10, TolerancePct: 10}, true, false},
	}
	for _, c := range cases {
		if got := c.r.breached(); got != c.breached {
			t.Errorf("%s: breached() = %v, want %v", c.name, got, c.breached)
		}
		if got := c.r.inWarningBand(); got != c.band {
			t.Errorf("%s: inWarningBand() = %v, want %v", c.name, got, c.band)
		}
	}
	s := LimitStanding{
		{Kind: LimitKindTokenQuota, Used: 5, Cap: 10, Reset: codexTestNow},
		vendorCostReading(10.5, 10),
	}
	if got, ok := s.Blocking(LimitKindTokenQuota); !ok || got.Kind != LimitKindTokenQuota {
		t.Fatalf("Blocking() = (%v,%v), want the fallback token quota: a vendor reading in its band is not breached", got.Kind, ok)
	}
}

// unifiedHeaders returns dst's unified-family fields by suffix.
func unifiedHeaders(dst http.Header) map[string]string {
	out := map[string]string{}
	for name := range dst {
		if isUnifiedRateLimitHeader(name) {
			out[http.CanonicalHeaderKey(name)[len(unifiedRateLimitPrefix):]] = dst.Get(name)
		}
	}
	return out
}

func TestClaudeHeadersVendorWarningBand(t *testing.T) {
	unix := strconv.FormatInt(codexTestReset.Unix(), 10)
	cases := []struct {
		name     string
		standing LimitStanding
		want     map[string]string
	}{
		{
			name:     "inside the band shows the true ratio",
			standing: LimitStanding{{Kind: LimitKindTokenQuota, Used: 80, Cap: 100, Reset: codexTestReset}, vendorCostReading(10.5, 10)},
			want: map[string]string{
				"Status": "allowed_warning", "Overage-Status": "allowed_warning", "Overage-Utilization": "1.05",
				"Overage-Surpassed-Threshold": "0.95", "Representative-Claim": "overage", "Reset": unix, "Overage-Reset": unix,
			},
		},
		{
			name:     "below the limit",
			standing: LimitStanding{vendorCostReading(8, 10)},
			want: map[string]string{
				"Status": "allowed_warning", "Overage-Status": "allowed_warning", "Overage-Utilization": "0.80",
				"Overage-Surpassed-Threshold": "0.75", "Representative-Claim": "overage", "Reset": unix, "Overage-Reset": unix,
			},
		},
		{
			name:     "an energy reading past its cap stays clamped",
			standing: LimitStanding{{Kind: LimitKindTokenQuota, Used: 120, Cap: 100, Reset: codexTestReset}, vendorCostReading(5, 10)},
			want: map[string]string{
				"Status": "allowed_warning", "Overage-Status": "allowed_warning", "Overage-Utilization": "0.99",
				"Overage-Surpassed-Threshold": "0.95", "Representative-Claim": "overage", "Reset": unix, "Overage-Reset": unix,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dst := http.Header{}
			attachPrincipalLimitStanding(withLimitStanding(context.Background(), c.standing), dst)
			if got := unifiedHeaders(dst); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("headers = %v, want %v", got, c.want)
			}
		})
	}
}

func TestCodexHeadersVendorWarningBand(t *testing.T) {
	cases := []struct {
		name      string
		standing  LimitStanding
		percent   string
		limitName string
	}{
		// The Codex CLI 0.137.0 keeps sending at 100 % on a 200 (stub check, task 5
		// report), so the band shows as the primary window at 100.
		{"inside the band", LimitStanding{{Kind: LimitKindTokenQuota, Used: 80, Cap: 100, Reset: codexTestReset}, vendorCostReading(10.5, 10)}, "100", "OP AI Gateway vendor cost limit"},
		{"below the limit", LimitStanding{vendorCostReading(8, 10)}, "80", "OP AI Gateway vendor cost limit"},
		{"energy fuller", LimitStanding{{Kind: LimitKindTokenQuota, Used: 90, Cap: 100, Reset: codexTestReset}, vendorCostReading(8, 10)}, "90", "OP AI Gateway token quota"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := withLimitStanding(context.Background(), c.standing)
			h := http.Header{}
			attachCodexPrincipalLimitStanding(ctx, h, codexTestNow, false)
			if got := h.Get("X-Codex-Primary-Used-Percent"); got != c.percent {
				t.Errorf("used percent = %q, want %q", got, c.percent)
			}
			if got := h.Get("X-Codex-Limit-Name"); got != c.limitName {
				t.Errorf("limit name = %q, want %q", got, c.limitName)
			}
			if !codexGatewayLimitTakesOver(ctx, codexTestNow) {
				t.Error("takes over = false, want true (written at 75 % or more)")
			}
		})
	}
	h := http.Header{}
	attachCodexPrincipalLimitStanding(withLimitStanding(context.Background(), LimitStanding{vendorCostReading(10.5, 10)}), h, codexTestNow, false)
	if got := h.Get("X-Codex-Primary-Window-Minutes"); got != "43200" {
		t.Errorf("window minutes = %q, want 43200 (month)", got)
	}
}

func TestHiddenTotalReadingNoPercentage(t *testing.T) {
	energy := LimitReading{Kind: LimitKindTokenQuota, Used: 30, Cap: 100, Period: "day", Reset: codexTestReset}

	t.Run("never the percentage source", func(t *testing.T) {
		got, ok := LimitStanding{energy, hiddenTotalReading(9, 10)}.Fullest()
		if !ok || got.Kind != LimitKindTokenQuota {
			t.Fatalf("Fullest() = (%+v,%v), want the energy reading", got, ok)
		}
		if _, ok := (LimitStanding{hiddenTotalReading(9, 10)}).Fullest(); ok {
			t.Fatal("only a hidden reading: ok = true, want false")
		}
	})

	t.Run("ok status writes nothing", func(t *testing.T) {
		ctx := withLimitStanding(context.Background(), LimitStanding{hiddenTotalReading(9, 10)})
		dst := http.Header{}
		attachPrincipalLimitStanding(ctx, dst)
		attachCodexPrincipalLimitStanding(ctx, dst, codexTestNow, false)
		if len(dst) != 0 {
			t.Fatalf("headers = %v, want none", dst)
		}
	})

	t.Run("warning is the status only on Claude", func(t *testing.T) {
		for _, s := range []LimitStanding{{hiddenTotalReading(10.5, 10)}, {energy, hiddenTotalReading(10.5, 10)}} {
			dst := http.Header{unifiedRateLimitPrefix + "overage-utilization": {"0.42"}}
			attachPrincipalLimitStanding(withLimitStanding(context.Background(), s), dst)
			unix := strconv.FormatInt(codexTestReset.Unix(), 10)
			want := map[string]string{
				"Status": "allowed_warning", "Overage-Status": "allowed_warning", "Overage-Surpassed-Threshold": "1",
				"Representative-Claim": "overage", "Reset": unix, "Overage-Reset": unix,
			}
			if got := unifiedHeaders(dst); !reflect.DeepEqual(got, want) {
				t.Fatalf("standing %d readings: headers = %v, want %v", len(s), got, want)
			}
		}
	})

	t.Run("warning is the band constant on Codex", func(t *testing.T) {
		ctx := withLimitStanding(context.Background(), LimitStanding{energy, hiddenTotalReading(10.5, 10)})
		h := http.Header{}
		attachCodexPrincipalLimitStanding(ctx, h, codexTestNow, false)
		if got := h.Get("X-Codex-Primary-Used-Percent"); got != "100" {
			t.Fatalf("used percent = %q, want 100 (the status, not the figures)", got)
		}
		if got := h.Get("X-Codex-Limit-Name"); got != "OP AI Gateway vendor cost limit" {
			t.Fatalf("limit name = %q", got)
		}
	})

	t.Run("a visible reading in its band wins over a hidden warning", func(t *testing.T) {
		ctx := withLimitStanding(context.Background(), LimitStanding{vendorCostReading(10.2, 10), hiddenTotalReading(10.5, 10)})
		dst := http.Header{}
		attachPrincipalLimitStanding(ctx, dst)
		if got := dst.Get(unifiedRateLimitPrefix + "overage-utilization"); got != "1.02" {
			t.Fatalf("overage-utilization = %q, want 1.02", got)
		}
	})

	t.Run("only the total of a non-entitled principal is hidden", func(t *testing.T) {
		readings := []portal.VendorLimitReading{
			{Kind: portal.VendorLimitBudget, Spend: 1, Amount: 10, Period: "month", Reset: codexTestReset, TolerancePct: 10},
			{Kind: portal.VendorLimitPerUser, AccountID: "acc_a", Spend: 2, Amount: 10, Period: "week", Reset: codexTestReset, TolerancePct: 5},
			{Kind: portal.VendorLimitTotal, AccountID: "acc_a", Spend: 3, Amount: 10, Period: "day", Reset: codexTestReset, TolerancePct: 0, Failed: true},
		}
		srv := &Server{}
		member := auth.Token{ID: "tok_m", UserID: "usr_member", SendUsageLimits: true}
		owner := auth.Token{ID: "tok_o", UserID: "usr_owner", SendUsageLimits: true}
		target := routing.Target{VendorAccountID: "acc_a", VendorAccountOwnerUserID: "usr_owner"}
		shared := target
		shared.VendorShareUsageWithMembers = true

		want := []LimitReading{
			{Kind: LimitKindVendorCost, Used: 1, Cap: 10, Period: "month", Reset: codexTestReset, TolerancePct: 10},
			{Kind: LimitKindVendorCost, Used: 2, Cap: 10, Period: "week", Reset: codexTestReset, TolerancePct: 5},
			{Kind: LimitKindVendorCost, Used: 3, Cap: 10, Period: "day", Reset: codexTestReset, Failed: true, HideFigures: true},
		}
		if got := srv.vendorLimitStanding(context.Background(), member, target, readings); !reflect.DeepEqual(got, want) {
			t.Fatalf("member: %+v, want %+v", got, want)
		}
		want[2].HideFigures = false
		if got := srv.vendorLimitStanding(context.Background(), owner, target, readings); !reflect.DeepEqual(got, want) {
			t.Fatalf("owner: %+v, want %+v", got, want)
		}
		if got := srv.vendorLimitStanding(context.Background(), member, shared, readings); !reflect.DeepEqual(got, want) {
			t.Fatalf("member with share_usage_with_members: %+v, want %+v", got, want)
		}
		// Without send_usage_limits nothing is rendered; the total is hidden without
		// asking anyone (fail closed, no lookup).
		quiet := owner
		quiet.SendUsageLimits = false
		want[2].HideFigures = true
		if got := srv.vendorLimitStanding(context.Background(), quiet, target, readings); !reflect.DeepEqual(got, want) {
			t.Fatalf("no send_usage_limits: %+v, want %+v", got, want)
		}
	})
}

func TestVendorStandingReplacedOnReResolve(t *testing.T) {
	energy := LimitReading{Kind: LimitKindTokenQuota, Used: 30, Cap: 100, Reset: codexTestReset}
	ctx := withLimitStanding(context.Background(), LimitStanding{energy})
	setServedVendorStanding(ctx, []LimitReading{vendorCostReading(5, 10)})
	setServedVendorStanding(ctx, []LimitReading{vendorCostReading(7, 10), vendorCostReading(1, 10)})
	if got, want := limitStandingFrom(ctx), (LimitStanding{energy, vendorCostReading(7, 10), vendorCostReading(1, 10)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %+v, want %+v (the last served target's readings only)", got, want)
	}
	setServedVendorStanding(ctx, nil)
	if got, want := limitStandingFrom(ctx), (LimitStanding{energy}); !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %+v, want %+v (a self-hosted target drops them)", got, want)
	}
	// Without a standing on the context nothing is kept and nothing panics.
	setServedVendorStanding(context.Background(), []LimitReading{vendorCostReading(5, 10)})
	appendLimitStanding(context.Background(), vendorCostReading(5, 10))
	if got := limitStandingFrom(context.Background()); got != nil {
		t.Fatalf("standing without withLimitStanding = %+v, want nil", got)
	}
}

func TestStandingAppendedAfterGate(t *testing.T) {
	cases := []struct {
		path, body string
		check      func(t *testing.T, h http.Header)
	}{
		{
			path: "/v1/messages",
			body: `{"model":"a/` + vgUpstream + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
			check: func(t *testing.T, h http.Header) {
				for name, want := range map[string]string{
					"status": "allowed_warning", "overage-status": "allowed_warning", "overage-utilization": "1.05",
					"representative-claim": "overage", "reset": strconv.FormatInt(vgReset.Unix(), 10),
				} {
					if got := h.Get(unifiedRateLimitPrefix + name); got != want {
						t.Errorf("%s = %q, want %q", name, got, want)
					}
				}
			},
		},
		{
			path: "/v1/responses",
			body: `{"model":"a/` + vgUpstream + `","input":"hi"}`,
			check: func(t *testing.T, h http.Header) {
				if got := h.Get("X-Codex-Primary-Used-Percent"); got != "100" {
					t.Errorf("used percent = %q, want 100", got)
				}
				if got := h.Get("X-Codex-Limit-Name"); got != "OP AI Gateway vendor cost limit" {
					t.Errorf("limit name = %q", got)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			stub := newChatVendorStub(t, "a", 0, "")
			srv, routes, cipher := newVendorGroupTestServer(t, provider.NewMultiplexer(map[string]provider.Client{
				routing.ProviderVendorOpenAI: provider.NewOpenAICompatibleClient(&http.Client{}),
			}, provider.NewMock()))
			seedVendorGroupAccount(t, routes, cipher, "acc_a", routing.VendorOpenAICompatible, stub.srv.URL, "a/", "sk-a")
			total := vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitWarning)
			total.Spend = 10.5
			installVendorLimits(srv, map[string][]portal.VendorLimitReading{"acc_a": {total}})
			// The group bearer owns acc_a (so the total's figures are its to see) and
			// has no quota or budget: the standing holds the vendor reading only.
			tok := vgToken()
			tok.SendUsageLimits = true
			srv.Tokens.(*auth.TokenStore).AddPlainToken(tok, vgSecret)

			rec := vgPost(t, srv, c.path, c.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			c.check(t, rec.Header())
		})
	}
}

func TestFailedEnergyReadingHidesVendorStatusToo(t *testing.T) {
	failedEnergy := LimitReading{Kind: LimitKindTokenQuota, Cap: 100, Reset: codexTestReset, Failed: true}
	for name, s := range map[string]LimitStanding{
		"hidden warning": {failedEnergy, hiddenTotalReading(10.5, 10)},
		"visible band":   {failedEnergy, vendorCostReading(10.5, 10)},
	} {
		ctx := withLimitStanding(context.Background(), s)
		dst := http.Header{}
		attachPrincipalLimitStanding(ctx, dst)
		attachCodexPrincipalLimitStanding(ctx, dst, codexTestNow, false)
		if len(dst) != 0 {
			t.Errorf("%s with a failed energy reading: headers = %v, want none", name, dst)
		}
	}
}

func TestCodexVendorBandTakesOverFreshWindows(t *testing.T) {
	fresh := func() http.Header { return codexWindowHeaders(codexTestNow, time.Hour, 24*time.Hour) }
	takeover := []struct {
		name     string
		standing LimitStanding
	}{
		{"vendor reading in its band", LimitStanding{vendorCostReading(10.5, 10)}},
		{"hidden total at its limit", LimitStanding{hiddenTotalReading(10, 10)}},
	}
	for _, c := range takeover {
		t.Run(c.name, func(t *testing.T) {
			dst := fresh()
			attachCodexPrincipalLimitStanding(withLimitStanding(context.Background(), c.standing), dst, codexTestNow, false)
			if got := dst.Get("X-Codex-Primary-Used-Percent"); got != "100" {
				t.Errorf("used percent = %q, want 100", got)
			}
			if got := dst.Get("X-Codex-Limit-Name"); got != "OP AI Gateway vendor cost limit" {
				t.Errorf("limit name = %q", got)
			}
			if got := dst.Get("X-Codex-Primary-Reset-At"); got != strconv.FormatInt(codexTestReset.Unix(), 10) {
				t.Errorf("reset = %q, want the limit's", got)
			}
			for _, name := range []string{"X-Codex-Secondary-Used-Percent", "X-Codex-Secondary-Reset-At", "X-Codex-Credits-Balance", "X-Codex-Active-Limit"} {
				if dst.Get(name) != "" {
					t.Errorf("%s survived the takeover: %v", name, dst)
				}
			}
			if dst.Get("Retry-After") != "30" {
				t.Errorf("a header outside the Codex family was removed: %v", dst)
			}
		})
	}
	keep := []struct {
		name     string
		standing LimitStanding
	}{
		{"vendor reading below its limit", LimitStanding{vendorCostReading(9.9, 10)}},
		{"energy reading at 95 %", LimitStanding{{Kind: LimitKindTokenQuota, Used: 95, Cap: 100, Reset: codexTestReset}}},
		{"energy reading past its cap", LimitStanding{{Kind: LimitKindTokenQuota, Used: 120, Cap: 100, Reset: codexTestReset}}},
	}
	for _, c := range keep {
		t.Run(c.name, func(t *testing.T) {
			dst := fresh()
			before := dst.Clone()
			attachCodexPrincipalLimitStanding(withLimitStanding(context.Background(), c.standing), dst, codexTestNow, false)
			if !reflect.DeepEqual(before, dst) {
				t.Errorf("fresh upstream figures changed: %v -> %v", before, dst)
			}
		})
	}
}

func TestCodexVendorBandTakesOverFreshWindowsOnPassthrough(t *testing.T) {
	for _, c := range []struct {
		name               string
		spend              float64
		percent, limitName string
	}{
		{"in the band", 10.5, "100", "OP AI Gateway vendor cost limit"},
		{"below the limit", 9, "42.5", "codex"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCodexWindowsFixture(t, routing.EndpointModePassthrough)
			f.cprov.mu.Lock()
			f.cprov.vendorStatus, f.cprov.vendorHdr = http.StatusOK, codexWindowHeaders(time.Now(), time.Hour, 24*time.Hour)
			f.cprov.mu.Unlock()
			total := vendorReading(portal.VendorLimitTotal, codexWindowsAccountID, portal.VendorLimitWarning)
			total.Spend = c.spend
			installVendorLimits(f.srv, map[string][]portal.VendorLimitReading{codexWindowsAccountID: {total}})

			rec := f.post(t, vaOwnerSecret, "/v1/responses", codexWindowsModel, false)
			requireCodexStandingOK(t, rec)
			h := rec.Result().Header
			if got := h.Get("X-Codex-Primary-Used-Percent"); got != c.percent {
				t.Errorf("used percent = %q, want %q: %v", got, c.percent, h)
			}
			if got := h.Get("X-Codex-Limit-Name"); got != c.limitName {
				t.Errorf("limit name = %q, want %q", got, c.limitName)
			}
			wantSecondary := c.percent != "100"
			if got := h.Get("X-Codex-Secondary-Used-Percent") != ""; got != wantSecondary {
				t.Errorf("secondary window present = %v, want %v: %v", got, wantSecondary, h)
			}
		})
	}
}

// TestHiddenTotalEndToEndMemberAndManager runs the HideFigures chain through the
// handlers: a member of a shared account whose owner does not share usage gets the
// account total as a status only; a community manager of the account gets its
// figures (the portal lookup behind rateLimitFiguresEntitled).
func TestHiddenTotalEndToEndMemberAndManager(t *testing.T) {
	mf, accountID := vaMemberFixture(t, routing.VendorShareLevelShared)
	srv := mf.srv
	ctx := context.Background()
	const model, memberSecret, managerSecret = "shared-vendor-model", "member-vendor-standing-secret", "manager-vendor-standing-secret"
	if err := mf.routes.SetVendorAccountModels(ctx, accountID, []routing.VendorAccountModel{
		{AccountID: accountID, GatewayModel: model, UpstreamModel: model, APIFlavor: routing.APIFlavorOpenAI},
	}); err != nil {
		t.Fatalf("SetVendorAccountModels: %v", err)
	}
	// The CM routes to the account like a member: provisioned into a resource group
	// that holds it.
	rg := mf.resourceGroup(t, "RG-CM", mf.ag)
	if err := mf.routes.SetResourceGroupVendorAccount(ctx, rg, accountID); err != nil {
		t.Fatalf("link the account into the CM's resource group: %v", err)
	}
	if err := mf.routes.SetResourceGroupProvision(ctx, rg, routing.ProvisionKindUser, "usr_va_cm"); err != nil {
		t.Fatalf("provision the CM: %v", err)
	}
	access := auth.VendorAccess{Accounts: []auth.VendorAccessEntry{{AccountID: accountID}}}
	srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{ID: "tok_vs_member", UserID: "usr_va_b", Active: true, SendUsageLimits: true, Scopes: []string{"gateway:use"}, VendorAccess: access}, memberSecret)
	srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{ID: "tok_vs_manager", UserID: "usr_va_cm", Active: true, SendUsageLimits: true, Scopes: []string{"gateway:use"}, VendorAccess: access}, managerSecret)
	prov := &windowsProvider{localStatus: http.StatusOK}
	srv.Provider = prov
	total := vendorReading(portal.VendorLimitTotal, accountID, portal.VendorLimitWarning)
	total.Spend = 10.5
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{accountID: {total}})
	f := &windowsFixture{srv: srv, prov: prov}

	rec := f.post(t, memberSecret, "/v1/messages", model, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("member: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	unix := strconv.FormatInt(vgReset.Unix(), 10)
	want := map[string]string{
		"Status": "allowed_warning", "Overage-Status": "allowed_warning", "Overage-Surpassed-Threshold": "1",
		"Representative-Claim": "overage", "Reset": unix, "Overage-Reset": unix,
	}
	if got := unifiedHeaders(rec.Header()); !reflect.DeepEqual(got, want) {
		t.Fatalf("member: headers = %v, want the status only %v", got, want)
	}

	rec = f.post(t, managerSecret, "/v1/messages", model, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("manager: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(unifiedRateLimitPrefix + "overage-utilization"); got != "1.05" {
		t.Fatalf("manager: overage-utilization = %q, want 1.05: %v", got, rec.Header())
	}
}

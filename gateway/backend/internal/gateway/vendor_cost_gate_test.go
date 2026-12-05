// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVendorLimits answers VendorLimitsFor from canned readings per account and
// records which accounts were asked about; every other portal.API method is the
// wrapped real one.
type fakeVendorLimits struct {
	portal.API
	mu        sync.Mutex
	byAccount map[string][]portal.VendorLimitReading
	err       error
	asked     []string
	// managers, when set, answers the two portal questions the way the real
	// portal does: the user ids that are co-managers of every account. The
	// figures question (VendorAccountUsageManager) also admits system scope; the
	// operator question (VendorAccountOperator) never does. Nil asks the wrapped
	// portal.
	managers map[string]bool
}

func (f *fakeVendorLimits) VendorAccountUsageManager(ctx context.Context, principal auth.Token, accountID string) (bool, error) {
	if f.managers == nil {
		return f.API.VendorAccountUsageManager(ctx, principal, accountID)
	}
	return principal.HasScope("system") || f.managers[principal.UserID], nil
}

func (f *fakeVendorLimits) VendorAccountOperator(ctx context.Context, principal auth.Token, accountID string) (bool, error) {
	if f.managers == nil {
		return f.API.VendorAccountOperator(ctx, principal, accountID)
	}
	return f.managers[principal.UserID], nil
}

func (f *fakeVendorLimits) VendorLimitsFor(_ context.Context, _ auth.Token, accountID string) ([]portal.VendorLimitReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, accountID)
	if f.err != nil {
		return nil, f.err
	}
	return f.byAccount[accountID], nil
}

func (f *fakeVendorLimits) askedAccounts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

// installVendorLimits replaces srv's portal with a fakeVendorLimits over it.
func installVendorLimits(srv *Server, byAccount map[string][]portal.VendorLimitReading) *fakeVendorLimits {
	f := &fakeVendorLimits{API: srv.Portal, byAccount: byAccount}
	srv.Portal = f
	return f
}

var vgReset = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

// vendorReading is a reading of kind on account with status.
func vendorReading(kind portal.VendorLimitKind, account string, status portal.VendorLimitStatus) portal.VendorLimitReading {
	r := portal.VendorLimitReading{Kind: kind, AccountID: account, Spend: 5, Amount: 10, Currency: "EUR", Period: "month", Reset: vgReset, TolerancePct: 10, Status: status}
	if kind == portal.VendorLimitBudget {
		r.AccountID = ""
	}
	return r
}

// vgToken is the group bearer's principal (newVendorGroupTestServer).
func vgToken() auth.Token {
	return auth.Token{ID: "tok_va_group", UserID: vgOwner, Name: "Group Token", Active: true, Scopes: []string{"gateway:use"}, VendorAccess: auth.VendorAccess{All: true, IncludeGroups: true}}
}

// gateResolve resolves model as the group bearer and runs the vendor cost gate
// on the result, as resolveTarget does.
func gateResolve(t *testing.T, srv *Server, model string) (routing.Target, []portal.VendorLimitReading, error) {
	t.Helper()
	ctx := context.Background()
	token := vgToken()
	req := inference.Request{Model: model, APIFlavor: "openai_chat_completions"}
	target, err := srv.Resolver.Resolve(ctx, token, req)
	if err != nil {
		t.Fatalf("Resolve(%s) = %v, want a target", model, err)
	}
	return srv.vendorCostGate(ctx, &token, req, target)
}

// newVendorGateServer is the vendor group test server with the mock provider.
func newVendorGateServer(t *testing.T) (*Server, *routing.MemoryStore) {
	t.Helper()
	srv, routes, cipher := newVendorGroupTestServer(t, provider.NewMock())
	seedVendorGroupAccount(t, routes, cipher, "acc_a", routing.VendorOpenAICompatible, "http://a.invalid", "a/", "sk-a")
	seedVendorGroupAccount(t, routes, cipher, "acc_b", routing.VendorOpenAICompatible, "http://b.invalid", "b/", "sk-b")
	seedVendorGroup(t, routes, vgGroupID, routing.VendorOpenAICompatible, "grp/", "acc_a", "acc_b")
	return srv, routes
}

// seedSelfHostedModel stores a healthy self-hosted mapping serving model.
func seedSelfHostedModel(t *testing.T, routes *routing.MemoryStore, model string) {
	t.Helper()
	seedSelfHostedModelWith(t, routes, model, 0, 0)
}

// seedSelfHostedModelWith is seedSelfHostedModel with the mapping capped at
// maxConcurrency requests in flight on srv_self (0: no cap) and the application's
// admission queue timeout set to queueTimeoutSecs.
func seedSelfHostedModelWith(t *testing.T, routes *routing.MemoryStore, model string, maxConcurrency, queueTimeoutSecs int) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := routes.CreateAIServer(ctx, routing.AIServer{ID: "srv_self", Name: "srv_self", Domain: "srv_self.test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	if err := routes.CreateApplication(ctx, routing.Application{ID: "app_self", ServerID: "srv_self", Type: routing.ProviderMock, Port: 8000, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 10, Weight: 50, TimeoutMS: 30000, AffinityTTLSeconds: 1800, AdmissionQueueTimeoutSeconds: queueTimeoutSecs, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routes.CreateMapping(ctx, routing.ModelMapping{ID: "map_self", ApplicationID: "app_self", GatewayModelName: model, AppModelName: "self-7b", MaxConcurrency: maxConcurrency, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if err := routes.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv_self", ReportedAt: now, LatencyMS: 100, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
}

// wantVendorCostLimit asserts err is a VendorCostLimitError of kind.
func wantVendorCostLimit(t *testing.T, err error, kind portal.VendorLimitKind) {
	t.Helper()
	var vcl *VendorCostLimitError
	if !errors.As(err, &vcl) {
		t.Fatalf("err = %v, want a *VendorCostLimitError", err)
	}
	if vcl.Kind != kind || vcl.Reading.Kind != kind {
		t.Fatalf("refusal kind = %q (reading %q), want %q", vcl.Kind, vcl.Reading.Kind, kind)
	}
}

func TestVendorGateSelfHostedNotChecked(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	f := installVendorLimits(srv, nil)
	token := vgToken()
	self := routing.Target{RouteID: "map_self", ServerID: "srv_self"}
	got, readings, err := srv.vendorCostGate(context.Background(), &token, inference.Request{Model: "m"}, self)
	if err != nil || !reflect.DeepEqual(got, self) || readings != nil {
		t.Fatalf("gate = %#v, %v, %v; want the self-hosted target unchanged, no readings", got, readings, err)
	}
	if asked := f.askedAccounts(); len(asked) != 0 {
		t.Fatalf("VendorLimitsFor asked about %v, want no read for a self-hosted target", asked)
	}
}

func TestVendorGateBudgetFallsBackToSelfHosted(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	seedSelfHostedModel(t, routes, "a/"+vgUpstream)
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitBlocked)},
	})
	target, readings, err := gateResolve(t, srv, "a/"+vgUpstream)
	if err != nil {
		t.Fatalf("gate err = %v, want the self-hosted fallback", err)
	}
	if target.VendorAccountID != "" || target.RouteID != "map_self" {
		t.Fatalf("target = %+v, want the self-hosted map_self", target)
	}
	if len(readings) != 0 {
		t.Fatalf("readings = %+v, want none for a self-hosted target", readings)
	}
}

func TestVendorGateBudgetNoSelfHosted429(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitBlocked)},
		"acc_b": {vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitOK)},
	})
	_, _, err := gateResolve(t, srv, vgGroupModel)
	wantVendorCostLimit(t, err, portal.VendorLimitBudget)
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_a"}) {
		t.Fatalf("asked = %v, want [acc_a]: a budget block never tries another vendor account", asked)
	}
}

func TestVendorGateBudgetWinsOverTotal(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	seedSelfHostedModel(t, routes, vgGroupModel)
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {
			vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitBlocked),
			vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked),
		},
		"acc_b": {vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitBlocked)},
	})
	target, _, err := gateResolve(t, srv, vgGroupModel)
	if err != nil || target.RouteID != "map_self" {
		t.Fatalf("gate = %+v, %v; want the self-hosted fallback (budget wins over total)", target, err)
	}
}

func TestVendorGateGroupSkipsBlockedMember(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	bReadings := []portal.VendorLimitReading{vendorReading(portal.VendorLimitTotal, "acc_b", portal.VendorLimitOK)}
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
		"acc_b": bReadings,
	})
	target, readings, err := gateResolve(t, srv, vgGroupModel)
	if err != nil {
		t.Fatalf("gate err = %v, want acc_b", err)
	}
	if target.VendorAccountID != "acc_b" || target.VendorGroupID != vgGroupID {
		t.Fatalf("target = %s/%s, want acc_b of %s", target.VendorAccountID, target.VendorGroupID, vgGroupID)
	}
	if !reflect.DeepEqual(readings, bReadings) {
		t.Fatalf("readings = %+v, want acc_b's %+v", readings, bReadings)
	}
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_a", "acc_b"}) {
		t.Fatalf("asked = %v, want [acc_a acc_b]", asked)
	}
}

func TestVendorGateGroupAllBlocked429(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
		"acc_b": {vendorReading(portal.VendorLimitPerUser, "acc_b", portal.VendorLimitBlocked)},
	})
	_, _, err := gateResolve(t, srv, vgGroupModel)
	// The refusal names what blocked the first account the request resolved to
	// (acc_a's total), not the last member's kind.
	wantVendorCostLimit(t, err, portal.VendorLimitTotal)
	// Each member is checked once: an excluded member never comes back through the
	// group's earliest-free fallback (off with exclusions set), so neither is asked
	// about twice.
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_a", "acc_b"}) {
		t.Fatalf("asked = %v, want [acc_a acc_b]", asked)
	}
}

func TestVendorGateGroupMemberCoolingDownNoEarliestFree(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	// acc_b is out of its vendor limit (cooldown); acc_a is blocked by its cost
	// limit. With acc_a excluded the group has no free member, and the
	// earliest-free fallback is off, so the request is refused rather than sent
	// to acc_a again.
	srv.vendorCooldowns.Set("acc_b", vgUpstream, time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
	})
	_, _, err := gateResolve(t, srv, vgGroupModel)
	wantVendorCostLimit(t, err, portal.VendorLimitTotal)
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_a"}) {
		t.Fatalf("asked = %v, want [acc_a]", asked)
	}
}

func TestVendorGateGroupNeverLeavesTheGroup(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	// An own account outside the group under the group's prefix, and a
	// self-hosted mapping of the same name: neither may take a request whose
	// members are all blocked by their cost limits.
	seedVendorGroupAccount(t, routes, srv.Cipher, "acc_c", routing.VendorOpenAICompatible, "http://c.invalid", "grp/", "sk-c")
	seedSelfHostedModel(t, routes, vgGroupModel)
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
		"acc_b": {vendorReading(portal.VendorLimitTotal, "acc_b", portal.VendorLimitBlocked)},
	})
	_, _, err := gateResolve(t, srv, vgGroupModel)
	wantVendorCostLimit(t, err, portal.VendorLimitTotal)
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_a", "acc_b"}) {
		t.Fatalf("asked = %v, want [acc_a acc_b]", asked)
	}
}

func TestVendorGateSingleAccountNoFallback(t *testing.T) {
	srv, routes, cipher := newVendorGroupTestServer(t, provider.NewMock())
	// Two of the user's own api-key accounts serve the same name; the first (id
	// order) is blocked by its per-user cap. No group: no fallback to the second.
	seedVendorGroupAccount(t, routes, cipher, "acc_s1", routing.VendorOpenAICompatible, "http://s1.invalid", "s/", "sk-1")
	seedVendorGroupAccount(t, routes, cipher, "acc_s2", routing.VendorOpenAICompatible, "http://s2.invalid", "s/", "sk-2")
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_s1": {vendorReading(portal.VendorLimitPerUser, "acc_s1", portal.VendorLimitBlocked)},
	})
	_, _, err := gateResolve(t, srv, "s/"+vgUpstream)
	wantVendorCostLimit(t, err, portal.VendorLimitPerUser)
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_s1"}) {
		t.Fatalf("asked = %v, want [acc_s1]", asked)
	}
}

func TestVendorGateWarningServes(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	aReadings := []portal.VendorLimitReading{
		vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitOK),
		vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitWarning),
	}
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{"acc_a": aReadings})
	target, readings, err := gateResolve(t, srv, vgGroupModel)
	if err != nil || target.VendorAccountID != "acc_a" {
		t.Fatalf("gate = %s, %v; want acc_a served", target.VendorAccountID, err)
	}
	if !reflect.DeepEqual(readings, aReadings) {
		t.Fatalf("readings = %+v, want %+v", readings, aReadings)
	}
}

func TestVendorGateFailedReadingAllows(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	failed := vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)
	failed.Failed = true
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{"acc_a": {failed}})
	target, _, err := gateResolve(t, srv, vgGroupModel)
	if err != nil || target.VendorAccountID != "acc_a" {
		t.Fatalf("gate = %s, %v; want acc_a served (a failed reading never blocks)", target.VendorAccountID, err)
	}
}

func TestVendorGateLimitsErrorFailsOpen(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	f := installVendorLimits(srv, nil)
	f.err = errors.New("config read failed")
	target, readings, err := gateResolve(t, srv, vgGroupModel)
	if err != nil || target.VendorAccountID != "acc_a" || readings != nil {
		t.Fatalf("gate = %s, %+v, %v; want acc_a served with no readings (fail open)", target.VendorAccountID, readings, err)
	}
}

// --- HTTP level -------------------------------------------------------------

// newVendorGateHTTPServer is a single compat account acc_a ("a/") at stub, its
// per-user cap blocked.
func newVendorGateHTTPServer(t *testing.T) (*Server, *chatVendorStub) {
	t.Helper()
	stub := newChatVendorStub(t, "a", 0, "")
	srv, routes, cipher := newVendorGroupTestServer(t, provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorOpenAI: provider.NewOpenAICompatibleClient(&http.Client{}),
	}, provider.NewMock()))
	seedVendorGroupAccount(t, routes, cipher, "acc_a", routing.VendorOpenAICompatible, stub.srv.URL, "a/", "sk-a")
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitPerUser, "acc_a", portal.VendorLimitBlocked)},
	})
	return srv, stub
}

// assertVendorRefusalNothingRecorded checks the refusal never reached the vendor
// and left no usage row.
func assertVendorRefusalNothingRecorded(t *testing.T, srv *Server, stub *chatVendorStub) {
	t.Helper()
	if n := stub.calls.Load(); n != 0 {
		t.Fatalf("vendor calls = %d, want 0", n)
	}
	if events := srv.Usage.ByUser(vgOwner); len(events) != 0 {
		t.Fatalf("usage rows = %d, want none for a refused request: %+v", len(events), events)
	}
}

func TestVendorGateHTTPChatCompletions429(t *testing.T) {
	for _, stream := range []bool{false, true} {
		srv, stub := newVendorGateHTTPServer(t)
		body := `{"model":"a/` + vgUpstream + `","messages":[{"role":"user","content":"hi"}]` + map[bool]string{true: `,"stream":true}`, false: `}`}[stream]
		rec := vgPost(t, srv, "/v1/chat/completions", body)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("stream=%v: status = %d, want 429; body = %s", stream, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Should-Retry"); got != "false" {
			t.Fatalf("stream=%v: X-Should-Retry = %q, want false", stream, got)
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
		if got.Error.Code != "limit.vendor_cost_exceeded" || got.Error.Message != "your share of this vendor account is used up; ask the account owner to raise it" {
			t.Fatalf("stream=%v: error = %+v", stream, got.Error)
		}
		assertVendorRefusalNothingRecorded(t, srv, stub)
	}
}

func TestVendorGateHTTPMessagesBlockedShape(t *testing.T) {
	srv, stub := newVendorGateHTTPServer(t)
	rec := vgPost(t, srv, "/v1/messages", `{"model":"a/`+vgUpstream+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}
	var got limitBlockedBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v; body = %s", err, rec.Body.String())
	}
	want := limitBlockedBody{Type: "error", Error: limitBlockedError{
		Type: "billing_error", Code: "limit.vendor_cost_exceeded",
		Message: "your share of this vendor account is used up; ask the account owner to raise it",
	}}
	if got != want {
		t.Fatalf("body = %+v, want %+v", got, want)
	}
	assertVendorRefusalNothingRecorded(t, srv, stub)
}

func TestVendorGateHTTPResponsesCodexShape(t *testing.T) {
	srv, stub := newVendorGateHTTPServer(t)
	rec := vgPost(t, srv, "/v1/responses", `{"model":"a/`+vgUpstream+`","input":"hi"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}
	var got codexLimitBlockedBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v; body = %s", err, rec.Body.String())
	}
	if got.Error.Type != "usage_limit_reached" || got.Error.Code != "limit.vendor_cost_exceeded" ||
		got.Error.Message != "your share of this vendor account is used up; ask the account owner to raise it" ||
		got.Error.ResetsAt != vgReset.Unix() {
		t.Fatalf("body = %+v", got.Error)
	}
	if promo := rec.Header().Get("X-Codex-Promo-Message"); promo != "OP AI Gateway: your share of this vendor account is used up; ask the account owner to raise it" {
		t.Fatalf("promo = %q", promo)
	}
	assertVendorRefusalNothingRecorded(t, srv, stub)
}

func TestVendorCostLimitMessages(t *testing.T) {
	for _, tc := range []struct {
		kind     portal.VendorLimitKind
		operator bool
		want     string
	}{
		{portal.VendorLimitBudget, false, "vendor cost budget exceeded; ask your gateway administrator to raise it"},
		{portal.VendorLimitPerUser, false, "your share of this vendor account is used up; ask the account owner to raise it"},
		{portal.VendorLimitTotal, false, "this vendor account's cost limit is reached; ask the account owner to raise it"},
		// Ruling R5: an operator of the account is told to raise its total itself.
		{portal.VendorLimitTotal, true, "this vendor account's cost limit is reached; raise it in the account's limits"},
		// Operator words only the total: the budget and the per-user cap are not
		// the operator's to raise (the owner is exempt from the per-user cap).
		{portal.VendorLimitBudget, true, "vendor cost budget exceeded; ask your gateway administrator to raise it"},
		{portal.VendorLimitPerUser, true, "your share of this vendor account is used up; ask the account owner to raise it"},
	} {
		err := &VendorCostLimitError{Kind: tc.kind, Operator: tc.operator}
		if got := completionErrorResponse(err).Error.Message; got != tc.want {
			t.Errorf("%s operator=%v: message = %q, want %q", tc.kind, tc.operator, got, tc.want)
		}
		if completionHTTPStatus(err) != http.StatusTooManyRequests || completionErrorCode(err) != "limit.vendor_cost_exceeded" {
			t.Errorf("%s: status/code = %d/%s", tc.kind, completionHTTPStatus(err), completionErrorCode(err))
		}
	}
}

// The total-cap refusal carries whether the caller operates the blocked account:
// the owner (from the target) and a community manager (the cached portal lookup)
// do, any other principal does not. Other kinds never ask.
func TestVendorGateTotalRefusalKnowsTheOperator(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		user     string
		scopes   []string
		kind     portal.VendorLimitKind
		operator bool
	}{
		{"owner", vgOwner, nil, portal.VendorLimitTotal, true},
		{"co-manager", "usr_cm", nil, portal.VendorLimitTotal, true},
		{"member", "usr_member", nil, portal.VendorLimitTotal, false},
		// System scope alone never bypasses the /limits write gate, so it is not an
		// operator; a system-scope token whose user is a co-manager still is.
		{"system scope, not a co-manager", "usr_sysadmin", []string{"system"}, portal.VendorLimitTotal, false},
		{"system scope, co-manager", "usr_cm", []string{"system"}, portal.VendorLimitTotal, true},
		{"per-user cap of a member", "usr_cm", nil, portal.VendorLimitPerUser, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newVendorGateServer(t)
			f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
				"acc_a": {vendorReading(tc.kind, "acc_a", portal.VendorLimitBlocked)},
				"acc_b": {vendorReading(tc.kind, "acc_b", portal.VendorLimitBlocked)},
			})
			f.managers = map[string]bool{"usr_cm": true}
			owner := vgToken()
			req := inference.Request{Model: vgGroupModel, APIFlavor: "openai_chat_completions"}
			target, err := srv.Resolver.Resolve(ctx, owner, req)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			caller := owner
			caller.UserID = tc.user
			caller.Scopes = append(append([]string(nil), caller.Scopes...), tc.scopes...)
			_, _, err = srv.vendorCostGate(ctx, &caller, req, target)
			wantVendorCostLimit(t, err, tc.kind)
			vcl, _ := asVendorCostLimit(err)
			if vcl.Operator != tc.operator {
				t.Fatalf("Operator = %v, want %v", vcl.Operator, tc.operator)
			}
		})
	}
}

// The operator answer and the figure-entitlement answer differ for system scope and
// share one TTL cache, so they must never answer for each other, in either order.
func TestVendorOperatorAndFiguresEntitlementDoNotShareCacheEntries(t *testing.T) {
	ctx := context.Background()
	sysadmin := auth.Token{ID: "tok_sys", UserID: "usr_sysadmin", Active: true, Scopes: []string{"system"}}
	for _, figuresFirst := range []bool{true, false} {
		srv, _ := newVendorGateServer(t)
		f := installVendorLimits(srv, nil)
		f.managers = map[string]bool{"usr_cm": true}
		target, err := srv.Resolver.Resolve(ctx, vgToken(), inference.Request{Model: vgGroupModel, APIFlavor: "openai_chat_completions"})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		var figures, operator bool
		if figuresFirst {
			figures = srv.rateLimitFiguresEntitled(ctx, sysadmin, target)
			operator = srv.vendorAccountOperator(ctx, sysadmin, target)
		} else {
			operator = srv.vendorAccountOperator(ctx, sysadmin, target)
			figures = srv.rateLimitFiguresEntitled(ctx, sysadmin, target)
		}
		if !figures {
			t.Errorf("figuresFirst=%v: system scope must still be entitled to the figures", figuresFirst)
		}
		if operator {
			t.Errorf("figuresFirst=%v: system scope alone must not be an operator", figuresFirst)
		}
	}
}

// An owner blocked by the account's total cap reads the operator sentence in
// every refusal shape: the JSON 429, the Anthropic billing_error block and the
// Codex usage_limit_reached block with its promo prefix.
func TestVendorGateHTTPTotalOperatorSentence(t *testing.T) {
	const want = "this vendor account's cost limit is reached; raise it in the account's limits"
	srv, stub := newVendorGateHTTPServer(t)
	installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)},
	})

	rec := vgPost(t, srv, "/v1/chat/completions", `{"model":"a/`+vgUpstream+`","messages":[{"role":"user","content":"hi"}]}`)
	var chat struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chat); err != nil || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("chat: status %d, decode %v; body = %s", rec.Code, err, rec.Body.String())
	}
	if chat.Error.Code != "limit.vendor_cost_exceeded" || chat.Error.Message != want {
		t.Fatalf("chat error = %+v", chat.Error)
	}

	rec = vgPost(t, srv, "/v1/messages", `{"model":"a/`+vgUpstream+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	var messages limitBlockedBody
	if err := json.Unmarshal(rec.Body.Bytes(), &messages); err != nil || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("messages: status %d, decode %v; body = %s", rec.Code, err, rec.Body.String())
	}
	if messages.Error.Message != want {
		t.Fatalf("messages message = %q, want %q", messages.Error.Message, want)
	}

	rec = vgPost(t, srv, "/v1/responses", `{"model":"a/`+vgUpstream+`","input":"hi"}`)
	var codex codexLimitBlockedBody
	if err := json.Unmarshal(rec.Body.Bytes(), &codex); err != nil || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("responses: status %d, decode %v; body = %s", rec.Code, err, rec.Body.String())
	}
	if codex.Error.Message != want {
		t.Fatalf("codex message = %q, want %q", codex.Error.Message, want)
	}
	if promo := rec.Header().Get("X-Codex-Promo-Message"); promo != "OP AI Gateway: "+want {
		t.Fatalf("promo = %q", promo)
	}
	assertVendorRefusalNothingRecorded(t, srv, stub)
}

// A failing limits read is logged once per account per interval, not once per
// request: the portal serves the cached failure to every request of an outage.
func TestVendorGateLimitsReadFailureWarnThrottled(t *testing.T) {
	srv, _ := newVendorGateServer(t)
	f := installVendorLimits(srv, nil)
	f.err = errors.New("config read failed")
	buf, restore := withCapturedSlog(t)
	defer restore()
	for range 3 {
		if _, _, err := gateResolve(t, srv, vgGroupModel); err != nil {
			t.Fatalf("gate: %v, want fail open", err)
		}
	}
	n := 0
	for _, r := range buf.Snapshot() {
		if r.Level == "WARN" && strings.Contains(r.Msg, "vendor cost limits could not be read") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("warn lines = %d, want 1 for three requests in one interval", n)
	}

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if !srv.shouldLogVendorLimitsReadFailure("acc_x", now) {
		t.Fatal("first failure of acc_x not logged")
	}
	if srv.shouldLogVendorLimitsReadFailure("acc_x", now.Add(vendorLimitsReadWarnInterval-time.Second)) {
		t.Fatal("second failure of acc_x within the interval logged")
	}
	if !srv.shouldLogVendorLimitsReadFailure("acc_y", now.Add(time.Second)) {
		t.Fatal("another account's failure suppressed")
	}
	if !srv.shouldLogVendorLimitsReadFailure("acc_x", now.Add(vendorLimitsReadWarnInterval)) {
		t.Fatal("acc_x failure after the interval not logged")
	}
}

func TestVendorGateUnknownKindRefusesWithoutFallback(t *testing.T) {
	srv, routes := newVendorGateServer(t)
	seedSelfHostedModel(t, routes, vgGroupModel)
	unknown := vendorReading("future_kind", "acc_a", portal.VendorLimitBlocked)
	f := installVendorLimits(srv, map[string][]portal.VendorLimitReading{
		"acc_a": {unknown, vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitWarning)},
	})
	_, _, err := gateResolve(t, srv, vgGroupModel)
	wantVendorCostLimit(t, err, "future_kind")
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_a"}) {
		t.Fatalf("asked = %v, want [acc_a]: an unknown kind moves nowhere", asked)
	}
	if got := vendorCostLimitMessage("future_kind", false); got == vendorCostLimitMessage(portal.VendorLimitBudget, false) {
		t.Fatalf("an unknown kind is worded as the budget: %q", got)
	}
	// A known kind outranks an unknown one.
	if got, _ := blockingVendorReading([]portal.VendorLimitReading{unknown, vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)}); got.Kind != portal.VendorLimitTotal {
		t.Fatalf("blocking kind = %q, want total before an unknown kind", got.Kind)
	}
}

func TestVendorGateReResolvePassesThrough(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{routing.ErrAdmissionQueueTimeout, true},
		{routing.ErrAdmissionQueueFull, true},
		{context.Canceled, true},
		{context.DeadlineExceeded, true},
		{fmt.Errorf("resolve: %w", context.Canceled), true},
		{routing.ErrNoModelRoute, false},
		{routing.ErrNoHealthyHost, false},
		{nil, false},
	} {
		if got := reResolvePassesThrough(tc.err); got != tc.want {
			t.Errorf("reResolvePassesThrough(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// The vendor limit periods (day, week, month) reach the Claude Code and Codex
// blocks as the period names those clients read.
func TestVendorGateRefusalPeriods(t *testing.T) {
	for period, want := range map[string]struct{ unified, codexMinutes string }{
		"day":   {"daily", "1440"},
		"week":  {"weekly", "10080"},
		"month": {"monthly", "43200"},
	} {
		reading := vendorReading(portal.VendorLimitTotal, "acc_a", portal.VendorLimitBlocked)
		reading.Period = period
		err := &VendorCostLimitError{Kind: reading.Kind, Reading: reading}
		token := auth.Token{SendUsageLimits: true}

		rec := httptest.NewRecorder()
		writeVendorCostRefusal(rec, token, inference.APIFlavorAnthropicMessages, err)
		if got := rec.Header().Get(unifiedRateLimitPrefix + "overage-period"); got != want.unified {
			t.Errorf("%s: anthropic overage-period = %q, want %q", period, got, want.unified)
		}
		rec = httptest.NewRecorder()
		writeVendorCostRefusal(rec, token, inference.APIFlavorOpenAIResponses, err)
		if got := rec.Header().Get("X-Codex-Primary-Window-Minutes"); got != want.codexMinutes {
			t.Errorf("%s: codex window minutes = %q, want %q", period, got, want.codexMinutes)
		}
	}
}

// The voice-chat ticket mint resolves its chat leg through resolveTranslateTarget,
// so a vendor account's cost limit refuses it there too: 429 with the limit's code
// and sentence, not the leg's "unavailable", and no ticket.
func TestVendorGateVoiceTicketRefusesLLMLeg(t *testing.T) {
	w := newVoiceTicketWorld(t, &voiceGateFake{})
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	if err := w.routes.CreateVendorAccount(ctx, routing.VendorAccount{
		ID: "acc_voice", OwnerUserID: "usr_voice", Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthAPIKey, Name: "acc_voice",
		Status: routing.VendorAccountStatusActive, APIKey: "enc:voice-key", ModelPrefix: "v/", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateVendorAccount: %v", err)
	}
	if err := w.routes.SetVendorAccountModels(ctx, "acc_voice", []routing.VendorAccountModel{
		{AccountID: "acc_voice", GatewayModel: "v/vendor-llm", UpstreamModel: "vendor-llm", APIFlavor: routing.APIFlavorOpenAI},
	}); err != nil {
		t.Fatalf("SetVendorAccountModels: %v", err)
	}
	w.srv.Resolver.SetVendorAccountAccessors(func() bool { return true }, func() string { return "vendor_first" }, nil)
	w.srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{
		ID: "tok_voice_vendor", UserID: "usr_voice", Name: "Voice Vendor", Active: true, Scopes: []string{"gateway:use"},
		VendorAccess: auth.VendorAccess{All: true},
	}, "voice-vendor-secret")
	f := installVendorLimits(w.srv, map[string][]portal.VendorLimitReading{
		"acc_voice": {vendorReading(portal.VendorLimitBudget, "", portal.VendorLimitBlocked)},
	})
	chatID := w.newChat(t, "usr_voice", `{}`)

	rec := w.post(voiceTicketBody(chatID, "voice-asr", "v/vendor-llm", "voice-tts"), map[string]string{"Authorization": "Bearer voice-vendor-secret"})

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}
	requireErrorCode(t, rec.Body.String(), "limit.vendor_cost_exceeded")
	if !strings.Contains(rec.Body.String(), "vendor cost budget exceeded; ask your gateway administrator to raise it") {
		t.Fatalf("body = %s, want the budget sentence", rec.Body.String())
	}
	requireNoTicket(t, rec)
	if asked := f.askedAccounts(); !reflect.DeepEqual(asked, []string{"acc_voice"}) {
		t.Fatalf("asked = %v, want [acc_voice]", asked)
	}
}

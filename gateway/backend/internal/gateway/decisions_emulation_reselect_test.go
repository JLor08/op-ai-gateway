// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

// emulatedReselectPaths are the two decision endpoints on the emulated route of a
// replicable server_agent spec (emu-inst, both modes emulate).
func emulatedReselectPaths() []reselectPath {
	return []reselectPath{
		{
			name: "emulated decisions", spec: liveInstEmuSpec, mapping: liveInstEmuMap, up: liveInstEmuUp, answer: `"probability":0.7`,
			build: jsonRequest("/v1/decisions", `{"model":"emu-inst","input":"s","questions":[{"type":"predicate","instructions":"x"}]}`),
		},
		{
			name: "emulated systemone", spec: liveInstEmuSpec, mapping: liveInstEmuMap, up: liveInstEmuUp, answer: `"noul":0.7`,
			build: jsonRequest("/v1/systemone", `{"model":"emu-inst","state":"s","questions":{"q":{"type":"noul","instructions":"x"}}}`),
		},
	}
}

// An emulated decision request whose instance k >= 1 is gone (the router's 404
// runtime.model_not_running) is re-selected once like every other relay path: the
// lost attempt leaves its instance before the re-selection waits, the request is
// served by instance 0, it carries the emulation mark, and one success row records
// it (the lost attempt records nothing, as on the chat path).
func TestEmulatedDecisionRouteReselectsAGoneInstance(t *testing.T) {
	for _, p := range emulatedReselectPaths() {
		t.Run(p.name, func(t *testing.T) {
			agent := newInstanceAgentRouter(t)
			srv := newInstanceRouterServer(t, agent, true)
			srv.Active.admission.recheck = 0
			publishSpecInstances(srv, p.spec, p.up, 2)
			agent.setRefusal(routing.InstanceAddress(p.up, 2), http.StatusNotFound, "runtime.model_not_running")
			busy := routing.InstanceKey(p.mapping, 0)
			srv.Active.Add(ActiveRequest{ID: "busy0", ServerID: liveInstServer, InstanceKey: busy})
			defer srv.Active.Remove("busy0")

			done := serveAsync(t, srv, p)
			waitForParked(t, srv.Active.admission, 1)
			lost := routing.InstanceKey(p.mapping, 2)
			if n, rows := srv.Active.InstanceActivity(lost), instanceRows(srv, lost); n != 0 || len(rows) != 0 {
				t.Fatalf("while the re-selection waits: %d in flight on the lost %s (rows %v), want none", n, lost, rows)
			}
			srv.Active.Remove("busy0")
			rec := answered(t, done)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), p.answer) || strings.Contains(rec.Body.String(), "runtime.") {
				t.Fatalf("status %d body %.300s; want 200 with %q from instance 0", rec.Code, rec.Body.String(), p.answer)
			}
			requireEmulatedHeader(t, rec)
			if served := agent.servedModels(); !slices.Equal(served, []string{routing.InstanceAddress(p.up, 2), p.up}) {
				t.Fatalf("addresses served = %v, want the lost instance once, then instance 0", served)
			}
			rows := srv.Usage.All()
			if len(rows) != 1 || rows[0].Status != "success" || rows[0].RouteID != p.mapping || !rows[0].DecisionEmulated || rows[0].ProviderPath != "/v1/chat/completions" {
				t.Fatalf("usage rows = %+v, want one decision_emulated success row for %s", rows, p.mapping)
			}
		})
	}
}

// The once-rule: when the instance it was re-selected onto is gone too, the
// emulated request is not moved again; it answers the endpoint's upstream error
// with the mark (no agent code), and one error row records provider.unavailable.
func TestEmulatedDecisionRouteReselectsOnlyOnce(t *testing.T) {
	for _, p := range emulatedReselectPaths() {
		t.Run(p.name, func(t *testing.T) {
			agent := newInstanceAgentRouter(t)
			srv := newInstanceRouterServer(t, agent, true)
			publishSpecInstances(srv, p.spec, p.up, 2, 3)
			gone := []string{routing.InstanceAddress(p.up, 2), routing.InstanceAddress(p.up, 3)}
			for _, addr := range gone {
				agent.setRefusal(addr, http.StatusNotFound, "runtime.model_not_running")
			}
			srv.Active.Add(ActiveRequest{ID: "busy0", ServerID: liveInstServer, InstanceKey: routing.InstanceKey(p.mapping, 0)})
			defer srv.Active.Remove("busy0")

			rec := answered(t, serveAsync(t, srv, p))
			if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "runtime.") || !strings.Contains(rec.Body.String(), "upstream_error") {
				t.Fatalf("status %d body %.300s; want 502 upstream_error and no agent code", rec.Code, rec.Body.String())
			}
			requireEmulatedHeader(t, rec)
			served := agent.servedModels()
			slices.Sort(served)
			if !slices.Equal(served, gone) {
				t.Fatalf("addresses served = %v, want each gone instance once: %v", served, gone)
			}
			if rows := srv.Usage.All(); len(rows) != 1 || rows[0].Status != "error" || rows[0].ErrorCode != "provider.unavailable" || !rows[0].DecisionEmulated {
				t.Fatalf("usage rows = %+v, want one decision_emulated error row provider.unavailable", rows)
			}
		})
	}
}

// failingVerdictRoutes is a routing.Store whose capability read fails.
type failingVerdictRoutes struct {
	routing.Store
}

func (failingVerdictRoutes) MappingCapabilities(context.Context, string) ([]routing.CapabilityRow, error) {
	return nil, errors.New("capability store down")
}

// settleDecisionRoute reads no verdict for an emulate mode: a failing capability
// read does not refuse an emulate route, and still refuses a native one.
func TestSettleDecisionRouteSkipsVerdictsForEmulate(t *testing.T) {
	up, _ := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeAuto})
	srv.Routes = failingVerdictRoutes{srv.Routes}
	target := routing.Target{RouteID: selfEmuRouteID, ServerID: "srv-emu", Provider: routing.ProviderVLLM}
	c := decisionsCall{req: selfEmuDecisionsReq(), endpoint: endpointDecisions}

	rec := httptestRecorder()
	route, ok := srv.settleDecisionRoute(rec, newDecisionsHTTPRequest(), c, target, routing.EndpointModeEmulate, routing.EffectiveDecisionsRoute, codeDecisionsEndpointDisabled)
	if !ok || route != routing.EndpointModeEmulate {
		t.Fatalf("emulate: route = %q ok = %v (status %d body %s), want emulate without a verdict read", route, ok, rec.Code, rec.Body.String())
	}
	rec = httptestRecorder()
	if _, ok := srv.settleDecisionRoute(rec, newDecisionsHTTPRequest(), c, target, routing.EndpointModePassthrough, routing.EffectiveDecisionsRoute, codeDecisionsEndpointDisabled); ok {
		t.Fatal("passthrough: settled despite the failing verdict read, want the routing error")
	}
}

func selfEmuDecisionsReq() inference.Request {
	return inference.Request{Model: selfEmuModel, APIFlavor: apiFlavorOpenAIDecisions}
}

func httptestRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

func newDecisionsHTTPRequest() *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/decisions", nil)
}

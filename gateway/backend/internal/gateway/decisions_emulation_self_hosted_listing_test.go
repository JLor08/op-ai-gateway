// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

// GET /v1/systemone/models lists an unprobed systemone-emulate model for the
// opted-in token only.
func TestSelfHostedEmulationSystemOneModelsListing(t *testing.T) {
	for _, tc := range []struct {
		secret string
		listed bool
	}{{selfEmuOptInSecret, true}, {"dev-secret", false}} {
		t.Run(tc.secret, func(t *testing.T) {
			up, _ := newSelfEmuUpstream(t)
			srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeAuto, s1Mode: routing.EndpointModeEmulate})

			req := httptest.NewRequest(http.MethodGet, "/v1/systemone/models", nil)
			req.Header.Set("Authorization", "Bearer "+tc.secret)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			var list struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
				t.Fatalf("listing is not JSON: %v", err)
			}
			ids := make([]string, 0, len(list.Data))
			for _, m := range list.Data {
				ids = append(ids, m.ID)
			}
			if slices.Contains(ids, selfEmuModel) != tc.listed {
				t.Fatalf("listing = %v, want %s listed = %v", ids, selfEmuModel, tc.listed)
			}
		})
	}
}

// The three emulate save-guard codes reach the wire with their statuses and a
// message without the raw sentinel text, and an accepted emulate round-trips.
func TestPortalDecisionEmulationErrorsReachTheWire(t *testing.T) {
	srv := NewTestServerWithGroups([]string{"gateway:use", "admin"})
	serverID := newProxyExclusionTestServer(t, srv, "decision-emulation.example.test")
	do := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, newJSONRequest(method, path, body))
		return rec
	}
	requireCode := func(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if rec.Code != status || errorBodyOf(t, rec) != code {
			t.Fatalf("status = %d code = %q, want %d %s, body = %s", rec.Code, errorBodyOf(t, rec), status, code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), code+":") {
			t.Fatalf("message repeats the sentinel: %s", rec.Body.String())
		}
	}
	apps := "/api/portal/servers/" + serverID + "/applications"

	rec := do(http.MethodPost, apps, `{"type":"vllm","port":8800,"scheme":"http","decisions_mode":"emulate","systemone_mode":"emulate"}`)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"decisions_mode":"emulate"`) || !strings.Contains(rec.Body.String(), `"systemone_mode":"emulate"`) {
		t.Fatalf("create vllm emulate: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	requireCode(t, do(http.MethodPost, apps, `{"type":"vllm","port":8801,"scheme":"http","responses_mode":"emulate"}`), http.StatusBadRequest, "application.endpoint_mode_invalid")
	requireCode(t, do(http.MethodPost, apps, `{"type":"vllm_sr","port":8802,"scheme":"http","decisions_mode":"emulate"}`), http.StatusBadRequest, "application.decision_emulation_unsupported")

	rec = do(http.MethodPost, apps, `{"type":"vllm_sr","port":8803,"scheme":"http"}`)
	var sr struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil || sr.ID == "" {
		t.Fatalf("create vllm_sr: %v, body = %s", err, rec.Body.String())
	}
	requireCode(t, do(http.MethodPatch, "/api/portal/applications/"+sr.ID, `{"systemone_mode":"emulate"}`), http.StatusConflict, "application.decision_emulation_conflict")
	requireCode(t, do(http.MethodPatch, "/api/portal/applications/"+sr.ID, `{"type":"vllm_sr","systemone_mode":"emulate"}`), http.StatusBadRequest, "application.decision_emulation_unsupported")

	spec := NewTestServer()
	mappingID := seedRuntimeSpecMapping(t, spec)
	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		spec.ServeHTTP(rec, newJSONRequest(http.MethodPut, "/api/portal/mappings/"+mappingID+"/runtime-spec", body))
		return rec
	}
	requireCode(t, put(`{"binary":"/opt/vllm-sr/.venv/bin/vllm-srun","type":"vllm_sr","decisions_mode":"emulate"}`), http.StatusBadRequest, "runtime_spec.decision_emulation_unsupported")
	rec = put(`{"binary":"/usr/local/bin/vllm","type":"vllm","decisions_mode":"emulate","systemone_mode":"emulate"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"decisions_mode":"emulate"`) {
		t.Fatalf("spec vllm emulate: status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

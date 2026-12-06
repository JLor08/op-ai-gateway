// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

// mappingReasoningWire is ModelMappingDTO.reasoning as the portal receives it,
// named by JSON tag so a renamed tag fails here.
type mappingReasoningWire struct {
	ID        string `json:"id"`
	Reasoning *struct {
		Levels    []string `json:"levels"`
		Default   string   `json:"default"`
		Source    string   `json:"source"`
		CheckedAt string   `json:"checked_at"`
	} `json:"reasoning"`
}

func decodeMappingReasoningWire(t *testing.T, raw []byte) mappingReasoningWire {
	t.Helper()
	var out mappingReasoningWire
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal mapping: %v", err)
	}
	return out
}

func portalErrorBody(t *testing.T, raw []byte) (code, message string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal error body: %v", err)
	}
	return body.Error.Code, body.Error.Message
}

// TestPortalMappingReasoningRoundTrip walks the three modes over real HTTP by
// JSON name: levels writes a manual row the response carries, none an empty
// levels array (not null), auto removes the key.
func TestPortalMappingReasoningRoundTrip(t *testing.T) {
	srv := NewTestServerWithTokenScopes([]string{"gateway:use", "admin", "system"})
	appID := createTestApplication(t, srv, "mock-host-qwen", `{"type":"llama_cpp","port":8032,"scheme":"https"}`)
	created := createTestMappingWire(t, srv, appID, `{"gateway_model_name":"reasoning-rt","app_model_name":"reasoning-rt-up"}`)

	rec := patchMapping(t, srv, created.ID, `{"reasoning":{"mode":"levels","levels":["off","low","high","xhigh"],"default":"high"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch levels status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got := decodeMappingReasoningWire(t, rec.Body.Bytes())
	if got.Reasoning == nil || !slices.Equal(got.Reasoning.Levels, []string{"off", "low", "high", "xhigh"}) ||
		got.Reasoning.Default != "high" || got.Reasoning.Source != "manual" || got.Reasoning.CheckedAt == "" {
		t.Fatalf("reasoning after levels = %+v, want manual off/low/high/xhigh default high with checked_at", got.Reasoning)
	}

	rec = patchMapping(t, srv, created.ID, `{"reasoning":{"mode":"none"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch none status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw struct {
		Reasoning map[string]json.RawMessage `json:"reasoning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if string(raw.Reasoning["levels"]) != "[]" {
		t.Fatalf("levels after none = %s, want []", raw.Reasoning["levels"])
	}

	rec = patchMapping(t, srv, created.ID, `{"reasoning":{"mode":"auto"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch auto status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &keys); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := keys["reasoning"]; ok {
		t.Fatalf("reasoning key present after auto: %s", keys["reasoning"])
	}
}

// TestPortalMappingReasoningRejectionsReturn400 pins the two codes and that a
// validation failure carries the German message the portal shows.
func TestPortalMappingReasoningRejectionsReturn400(t *testing.T) {
	srv := NewTestServerWithTokenScopes([]string{"gateway:use", "admin", "system"})
	llamaApp := createTestApplication(t, srv, "mock-host-qwen", `{"type":"llama_cpp","port":8033,"scheme":"https"}`)
	llama := createTestMappingWire(t, srv, llamaApp, `{"gateway_model_name":"reasoning-bad","app_model_name":"reasoning-bad-up"}`)
	ollamaApp := createTestApplication(t, srv, "mock-host-qwen", `{"type":"ollama","port":8034,"scheme":"https"}`)
	ollama := createTestMappingWire(t, srv, ollamaApp, `{"gateway_model_name":"reasoning-ollama","app_model_name":"reasoning-ollama-up"}`)

	for _, tc := range []struct {
		name, id, body, wantCode, wantMessage string
	}{
		{
			"order", llama.ID, `{"reasoning":{"mode":"levels","levels":["high","low"],"default":"high"}}`, "mapping.reasoning_invalid",
			"Reasoning-Stufen müssen eindeutig und in der Reihenfolge aus, minimal, niedrig, mittel, hoch, sehr hoch, maximal stehen.",
		},
		{
			"default", llama.ID, `{"reasoning":{"mode":"levels","levels":["low","high"],"default":"medium"}}`, "mapping.reasoning_invalid",
			"Der Standard muss eine der Reasoning-Stufen sein (ohne Stufen bleibt er leer).",
		},
		{
			"off only", llama.ID, `{"reasoning":{"mode":"levels","levels":["off"],"default":"off"}}`, "mapping.reasoning_invalid",
			"„Aus“ darf nicht die einzige Reasoning-Stufe sein.",
		},
		{
			"mode", llama.ID, `{"reasoning":{"mode":"manual"}}`, "mapping.reasoning_invalid",
			"Unbekannter Reasoning-Modus (erlaubt: auto, levels, none).",
		},
		{"uncovered kind", ollama.ID, `{"reasoning":{"mode":"none"}}`, "mapping.reasoning_unsupported_kind", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := patchMapping(t, srv, tc.id, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			code, msg := portalErrorBody(t, rec.Body.Bytes())
			if code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
			if tc.wantMessage != "" && msg != tc.wantMessage {
				t.Fatalf("message = %q, want %q", msg, tc.wantMessage)
			}
		})
	}

	// Clearing is never refused: auto on the uncovered mapping is a 200.
	if rec := patchMapping(t, srv, ollama.ID, `{"reasoning":{"mode":"auto"}}`); rec.Code != http.StatusOK {
		t.Fatalf("auto on an uncovered kind: status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

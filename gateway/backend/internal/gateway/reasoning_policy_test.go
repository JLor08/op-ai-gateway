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
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"testing"
)

// TestApplyReasoningPolicy walks the policy over the effort sources and target
// kinds that matter. A covered target maps the request onto the routed
// mapping's levels (Qwen 4 here: off, low, high, xhigh) and sets the
// chat_template_kwargs directive; an uncovered target clears a chat or
// Anthropic effort and keeps a Responses or internal one.
func TestApplyReasoningPolicy(t *testing.T) {
	llama := routing.Target{Provider: routing.ProviderLlamaCPP, RouteID: "with-levels"}
	vllm := routing.Target{Provider: routing.ProviderVLLM, RouteID: "with-levels"}
	swap := routing.Target{Provider: routing.ProviderLlamaSwap, RouteID: "with-levels"}
	agentLlama := routing.Target{Provider: routing.ProviderServerAgent, LiveProgressSpecType: string(routing.RuntimeSpecTypeLlamaCpp), RouteID: "with-levels"}
	agentVLLM := routing.Target{Provider: routing.ProviderServerAgent, LiveProgressSpecType: string(routing.RuntimeSpecTypeVLLM), RouteID: "with-levels"}
	noDefault := routing.Target{Provider: routing.ProviderLlamaCPP, RouteID: "no-default"}
	noLevels := routing.Target{Provider: routing.ProviderLlamaCPP, RouteID: "no-levels"}
	noRow := routing.Target{Provider: routing.ProviderLlamaCPP, RouteID: "no-row"}
	const (
		chat      = inference.ReasoningEffortSourceChat
		responses = inference.ReasoningEffortSourceResponses
		anthropic = inference.ReasoningEffortSourceAnthropic
	)
	cases := []struct {
		name       string
		target     routing.Target
		effort     string
		source     string
		want       bool
		wantEffort string
		// wantNone is the top-level reasoning_effort "none" beside off,
		// for a llama.cpp kind only.
		wantNone bool
	}{
		{"anthropic low + llama.cpp", llama, "low", anthropic, true, "low", false},
		{"anthropic medium + vLLM maps to high", vllm, "medium", anthropic, true, "high", false},
		{"chat max + agent-managed llama.cpp maps to xhigh", agentLlama, "max", chat, true, "xhigh", false},
		{"responses medium + llama.cpp maps to high", llama, "medium", responses, true, "high", false},
		{"chat none + llama-swap is off, kwargs only", swap, "none", chat, true, "off", false},
		{"chat none + llama.cpp is off with top-level none", llama, "none", chat, true, "off", true},
		{"anthropic disabled + agent-managed llama.cpp is off with top-level none", agentLlama, "disabled", anthropic, true, "off", true},
		{"responses none + vLLM is off, kwargs only", vllm, "none", responses, true, "off", false},
		{"chat none + agent-managed vLLM is off, kwargs only", agentVLLM, "none", chat, true, "off", false},
		{"internal low + llama.cpp (decision emulation)", llama, "low", "", true, "low", false},
		{"unknown string + llama.cpp applies the default", llama, "turbo", chat, true, "high", false},
		{"unknown string + mapping without a default is dropped", noDefault, "turbo", chat, false, "", false},
		{"covered mapping with explicit no levels drops", noLevels, "high", responses, false, "", false},
		{"covered mapping without a row drops", noRow, "high", anthropic, false, "", false},
		{"no effort + llama.cpp applies the default", llama, "", "", true, "high", false},
		{"no effort + vLLM applies the default", vllm, "", "", true, "high", false},
		{"no effort + mapping without a default sends nothing", noDefault, "", "", false, "", false},
		{"no effort + explicit no levels sends nothing", noLevels, "", "", false, "", false},
		{"medium + mapping without a default maps as usual", noDefault, "medium", chat, true, "high", false},
		// Uncovered targets: chat and Anthropic cleared, Responses and internal kept.
		{"anthropic + ollama cleared", routing.Target{Provider: routing.ProviderOllama, RouteID: "with-levels"}, "low", anthropic, false, "", false},
		{"chat + vendor OpenAI cleared", routing.Target{Provider: routing.ProviderVendorOpenAI}, "low", chat, false, "", false},
		{"anthropic + vendor Gemini cleared", routing.Target{Provider: routing.ProviderVendorGemini}, "low", anthropic, false, "", false},
		{"responses + vendor Gemini kept", routing.Target{Provider: routing.ProviderVendorGemini}, "low", responses, false, "low", false},
		{"responses + ollama kept as written", routing.Target{Provider: routing.ProviderOllama}, "medium", responses, false, "medium", false},
		{"internal + subscription kept", routing.Target{Provider: routing.ProviderVendorOpenAISubscription, Subscription: true}, "low", "", false, "low", false},
		{"anthropic + zero target cleared", routing.Target{}, "low", anthropic, false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{Routes: &reasoningStoreStub{rows: map[string]routing.ReasoningSetting{
				"with-levels": qwen4Levels,
				"no-levels":   {Levels: []string{}, Source: routing.CapabilitySourceManual},
				"no-default":  {Levels: []string{"low", "high"}, Source: routing.CapabilitySourceLlamaCppProps},
			}}}
			req := inference.Request{ReasoningEffort: tc.effort, ReasoningEffortSource: tc.source}
			srv.applyReasoningPolicy(context.Background(), tc.target, &req)
			if req.ReasoningOffTopLevelNone != tc.wantNone {
				t.Fatalf("ReasoningOffTopLevelNone = %v, want %v", req.ReasoningOffTopLevelNone, tc.wantNone)
			}
			if req.ReasoningEffortViaTemplateKwargs != tc.want {
				t.Fatalf("ReasoningEffortViaTemplateKwargs = %v, want %v", req.ReasoningEffortViaTemplateKwargs, tc.want)
			}
			if req.ReasoningEffort != tc.wantEffort {
				t.Fatalf("ReasoningEffort = %q, want %q", req.ReasoningEffort, tc.wantEffort)
			}
		})
	}

	t.Run("a failed read drops the effort", func(t *testing.T) {
		srv := &Server{Routes: &reasoningStoreStub{err: errors.New("db down")}}
		req := inference.Request{ReasoningEffort: "high", ReasoningEffortSource: chat}
		srv.applyReasoningPolicy(context.Background(), llama, &req)
		if req.ReasoningEffort != "" || req.ReasoningEffortViaTemplateKwargs {
			t.Fatalf("effort=%q directive=%v, want both cleared", req.ReasoningEffort, req.ReasoningEffortViaTemplateKwargs)
		}
	})

	// The policy mutates only the effort fields of the copy it is handed.
	t.Run("mutates only the effort fields", func(t *testing.T) {
		srv := &Server{Routes: &reasoningStoreStub{rows: map[string]routing.ReasoningSetting{"with-levels": qwen4Levels}}}
		req := inference.Request{APIFlavor: "anthropic_messages", Model: "m", ReasoningEffort: "low", ReasoningEffortSource: anthropic, MaxTokens: 7}
		srv.applyReasoningPolicy(context.Background(), llama, &req)
		if !req.ReasoningEffortViaTemplateKwargs || req.Model != "m" || req.MaxTokens != 7 || req.APIFlavor != "anthropic_messages" || req.ReasoningEffortSource != anthropic {
			t.Fatalf("unexpected request after policy: %+v", req)
		}
	})
}

// completeRecorder is a provider fake that records the neutral inference.Request
// each dispatch hands the provider, for BOTH the buffered (Complete) and the
// streaming (CompleteStream) hooks. It is what proves the directive is set on
// the upstream copy at the two real dispatch sites, not merely by the function.
type completeRecorder struct {
	mu   sync.Mutex
	reqs []inference.Request
}

func (p *completeRecorder) record(req inference.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, req)
}

func (p *completeRecorder) only(t *testing.T) inference.Request {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reqs) != 1 {
		t.Fatalf("provider saw %d requests, want exactly 1", len(p.reqs))
	}
	return p.reqs[0]
}

func (p *completeRecorder) Complete(_ context.Context, _ routing.Target, req inference.Request) (provider.Response, error) {
	p.record(req)
	return provider.Response{Text: "ok", Usage: inference.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}}, nil
}

func (p *completeRecorder) CompleteStream(_ context.Context, _ routing.Target, req inference.Request, emit provider.StreamEmit) error {
	p.record(req)
	if err := emit(inference.StreamEvent{Type: inference.StreamEventTextDelta, Text: "ok"}); err != nil {
		return err
	}
	return emit(inference.StreamEvent{Type: inference.StreamEventCompleted, Usage: &inference.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}})
}

// translateMessagesBody is a Claude-Code-shaped Messages request that is
// TRANSLATED (the seeded application is not on passthrough), carrying effort.
func translateMessagesBody(stream bool, outputConfig string) string {
	b, _ := json.Marshal(stream)
	extra := ""
	if outputConfig != "" {
		extra = `,"output_config":` + outputConfig
	}
	return `{"model":"gw-model","max_tokens":64,"stream":` + string(b) + `,"messages":[{"role":"user","content":"hi"}]` + extra + `}`
}

func postTo(srv *Server, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// TestTranslateEffortReachesTheProviderAtBothDispatchSites drives real
// /v1/messages and /v1/chat/completions requests through the whole server onto
// the TRANSLATE path and asserts what the provider is handed: the mapped level
// and the template-kwargs directive on a covered target with levels, whatever
// the token flag, and neither on an uncovered target. Covered for
// stream:false (inference_complete.go) and stream:true (stream_session.go).
func TestTranslateEffortReachesTheProviderAtBothDispatchSites(t *testing.T) {
	for _, stream := range []bool{false, true} {
		suffix := map[bool]string{false: "/buffered", true: "/stream"}[stream]

		for _, flag := range []bool{false, true} {
			t.Run(fmt.Sprintf("llama.cpp maps the effort and sets the directive (flag %t)%s", flag, suffix), func(t *testing.T) {
				prov := &completeRecorder{}
				srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, flag: flag, translate: true, reasoning: &qwen4Levels})
				rec := postTo(srv, "/v1/messages", translateMessagesBody(stream, `{"effort":"medium"}`))
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
				got := prov.only(t)
				if got.ReasoningEffort != "high" || !got.ReasoningEffortViaTemplateKwargs {
					t.Fatalf("provider request effort=%q directive=%v, want high + directive", got.ReasoningEffort, got.ReasoningEffortViaTemplateKwargs)
				}
			})
		}

		t.Run("vLLM sets effort and directive"+suffix, func(t *testing.T) {
			prov := &completeRecorder{}
			srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderVLLM, translate: true, reasoning: &qwen4Levels})
			if rec := postTo(srv, "/v1/messages", translateMessagesBody(stream, `{"effort":"high"}`)); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			got := prov.only(t)
			if got.ReasoningEffort != "high" || !got.ReasoningEffortViaTemplateKwargs {
				t.Fatalf("provider request effort=%q directive=%v, want high + directive", got.ReasoningEffort, got.ReasoningEffortViaTemplateKwargs)
			}
		})

		t.Run("llama.cpp without levels drops the effort"+suffix, func(t *testing.T) {
			prov := &completeRecorder{}
			srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, flag: true, translate: true})
			if rec := postTo(srv, "/v1/messages", translateMessagesBody(stream, `{"effort":"low"}`)); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			got := prov.only(t)
			if got.ReasoningEffort != "" || got.ReasoningEffortViaTemplateKwargs {
				t.Fatalf("provider request effort=%q directive=%v, want neither", got.ReasoningEffort, got.ReasoningEffortViaTemplateKwargs)
			}
		})

		t.Run("non-covered target clears the effort and sets no directive"+suffix, func(t *testing.T) {
			// An uncovered Anthropic-translate target (ollama here, same for
			// generic-OpenAI and Gemini) must see NEITHER the directive NOR a
			// surviving ReasoningEffort: a leaked effort would turn into a top-level
			// reasoning_effort (openAISamplingFields) or a Gemini thinkingConfig.
			prov := &completeRecorder{}
			srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderOllama, flag: true, translate: true})
			if rec := postTo(srv, "/v1/messages", translateMessagesBody(stream, `{"effort":"low"}`)); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			got := prov.only(t)
			if got.ReasoningEffort != "" || got.ReasoningEffortViaTemplateKwargs {
				t.Fatalf("provider request effort=%q directive=%v, want empty effort + NO directive", got.ReasoningEffort, got.ReasoningEffortViaTemplateKwargs)
			}
		})

		for _, flag := range []bool{false, true} {
			t.Run(fmt.Sprintf("a malformed effort is rejected before dispatch (flag %t)%s", flag, suffix), func(t *testing.T) {
				prov := &completeRecorder{}
				srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, flag: flag, translate: true, reasoning: &qwen4Levels})
				rec := postTo(srv, "/v1/messages", translateMessagesBody(stream, `{"effort":3}`))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
				}
				if !strings.Contains(rec.Body.String(), "messages.invalid_output_config") {
					t.Fatalf("body = %s, want the messages.invalid_output_config code", rec.Body.String())
				}
				prov.mu.Lock()
				defer prov.mu.Unlock()
				if len(prov.reqs) != 0 {
					t.Fatalf("provider saw %d requests, want 0 (rejected before upstream)", len(prov.reqs))
				}
			})
		}

		// A direct OpenAI chat request's reasoning_effort is now read and mapped
		// like any other format's.
		t.Run("direct OpenAI chat is mapped on llama.cpp"+suffix, func(t *testing.T) {
			prov := &completeRecorder{}
			srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, translate: true, reasoning: &qwen4Levels})
			b, _ := json.Marshal(stream)
			body := `{"model":"gw-model","stream":` + string(b) + `,"reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`
			if rec := postTo(srv, "/v1/chat/completions", body); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if got := prov.only(t); got.ReasoningEffort != "high" || !got.ReasoningEffortViaTemplateKwargs {
				t.Fatalf("provider request effort=%q directive=%v, want high + directive", got.ReasoningEffort, got.ReasoningEffortViaTemplateKwargs)
			}
		})
	}
}

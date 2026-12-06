// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The translate path end to end: a client request in each format, through the
// whole server and the real OpenAI-compatible provider client, to a fake
// upstream whose received body is what these tests assert on.

const reasoningRouteID = "route-rl"

// qwen4Levels are Qwen 4's reasoning levels (no medium), default high.
var qwen4Levels = routing.ReasoningSetting{Levels: []string{"off", "low", "high", "xhigh"}, Default: "high", Source: routing.CapabilitySourceManual}

// reasoningSeed describes the one translate application of a reasoning test
// server and its one mapping.
type reasoningSeed struct {
	// appType is the application's kind (routing.Provider*).
	appType string
	// reasoning, when non-nil, is the mapping's stored reasoning row.
	reasoning *routing.ReasoningSetting
	// flag is the token's claude_effort_compatibility switch, which must no
	// longer change anything.
	flag bool
}

// newReasoningTestServer builds a gateway with one application of seed.appType
// on an httptest upstream serving gw-model -> upstream-model, Responses and
// Messages on TRANSLATE, and the real OpenAI-compatible provider client. It
// returns the server and a reader of the chat bodies the upstream received.
func newReasoningTestServer(t *testing.T, seed reasoningSeed) (*Server, func() []map[string]any) {
	t.Helper()
	bodies := make(chan map[string]any, 16)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		out, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": "upstream-model",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
		_, _ = w.Write(out)
	}))
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("upstream port: %v", err)
	}

	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev User", Role: "admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	if err := directory.CreatePlainToken(context.Background(), store.TokenRecord{ID: "tok_dev", UserID: "usr_dev", Name: "Dev Token", Status: store.TokenStatusActive, Scopes: `["gateway:use","admin"]`, ClaudeEffortCompatibility: seed.flag, CreatedAt: now, UpdatedAt: now}, "dev-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	ctx := context.Background()
	if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv-rl", Name: "Reasoning Upstream", Domain: u.Hostname(), Provider: seed.appType, Endpoint: up.URL, Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app-rl", ServerID: "srv-rl", Type: seed.appType, Port: port, Scheme: u.Scheme, APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, ResponsesMode: routing.EndpointModeTranslate, MessagesMode: routing.EndpointModeTranslate, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: reasoningRouteID, ApplicationID: "app-rl", GatewayModelName: "gw-model", AppModelName: "upstream-model", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if seed.reasoning != nil {
		rs := *seed.reasoning
		rs.CheckedAt = now
		if err := routeStore.UpsertMappingReasoning(ctx, reasoningRouteID, rs); err != nil {
			t.Fatalf("UpsertMappingReasoning: %v", err)
		}
	}
	if err := routeStore.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv-rl", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
	srv := New(ServerDeps{
		Tokens:   tokens,
		Usage:    recorder,
		Provider: provider.NewOpenAICompatibleClient(http.DefaultClient),
		Routes:   routeStore,
		Portal:   portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
	})
	return srv, func() []map[string]any {
		var out []map[string]any
		for {
			select {
			case b := <-bodies:
				out = append(out, b)
			default:
				return out
			}
		}
	}
}

// reasoningFormat is one client request format and how it carries an effort.
type reasoningFormat struct {
	name string
	path string
	// body renders a buffered request; effortJSON is the format's own effort
	// fragment (with its leading comma), empty for none.
	body func(effortFragment string) string
	// effort renders the fragment that requests level.
	effort func(level string) string
}

var reasoningFormats = []reasoningFormat{
	{
		name: "chat", path: "/v1/chat/completions",
		body: func(e string) string {
			return `{"model":"gw-model","stream":false,"messages":[{"role":"user","content":"hi"}]` + e + `}`
		},
		effort: func(l string) string { return `,"reasoning_effort":"` + l + `"` },
	},
	{
		name: "responses", path: "/v1/responses",
		body: func(e string) string {
			return `{"model":"gw-model","stream":false,"input":"hi"` + e + `}`
		},
		effort: func(l string) string { return `,"reasoning":{"effort":"` + l + `"}` },
	},
	{
		name: "anthropic", path: "/v1/messages",
		body: func(e string) string {
			return `{"model":"gw-model","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]` + e + `}`
		},
		effort: func(l string) string { return `,"output_config":{"effort":"` + l + `"}` },
	},
}

// sendOne posts body to path and returns the one chat body the upstream got.
func sendOne(t *testing.T, srv *Server, upstream func() []map[string]any, path, body string) map[string]any {
	t.Helper()
	rec := postTo(srv, path, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST %s: status = %d, body = %s", path, rec.Code, rec.Body.String())
	}
	got := upstream()
	if len(got) != 1 {
		t.Fatalf("upstream received %d bodies, want exactly 1", len(got))
	}
	return got[0]
}

// effortKeys is the reasoning part of an upstream chat body: the top-level
// reasoning_effort and chat_template_kwargs, each only when present.
func effortKeys(body map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"reasoning_effort", "chat_template_kwargs"} {
		if v, ok := body[k]; ok {
			out[k] = v
		}
	}
	return out
}

// requireEffortKeys fails unless the reasoning part of body is exactly want
// (a JSON object; "{}" for none).
func requireEffortKeys(t *testing.T, body map[string]any, want string) {
	t.Helper()
	got, _ := json.Marshal(effortKeys(body))
	requireJSONEqual(t, "upstream reasoning fields", got, want)
}

// TestTranslatePathSendsLevelInKwargs: a level the mapping offers is sent as
// chat_template_kwargs.reasoning_effort plus the top-level reasoning_effort,
// from every format, to llama.cpp and vLLM. The chat case pins the whole
// upstream body.
func TestTranslatePathSendsLevelInKwargs(t *testing.T) {
	for _, kind := range []string{routing.ProviderLlamaCPP, routing.ProviderVLLM} {
		for _, f := range reasoningFormats {
			t.Run(kind+"/"+f.name, func(t *testing.T) {
				srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: kind, reasoning: &qwen4Levels})
				body := sendOne(t, srv, upstream, f.path, f.body(f.effort("low")))
				requireEffortKeys(t, body, `{"reasoning_effort":"low","chat_template_kwargs":{"reasoning_effort":"low"}}`)
				if f.name == "chat" {
					got, _ := json.Marshal(body)
					requireJSONEqual(t, "upstream body", got, `{"model":"upstream-model","stream":false,"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low","chat_template_kwargs":{"reasoning_effort":"low"}}`)
				}
			})
		}
	}
}

// TestTranslatePathMapsUnknownLevelToNearest is Review Focus 1: a Codex
// medium or a Claude Code max request to Qwen 4 (off, low, high, xhigh)
// succeeds with high / xhigh instead of a level the backend does not know.
func TestTranslatePathMapsUnknownLevelToNearest(t *testing.T) {
	cases := []struct{ requested, applied string }{
		{"medium", "high"},
		{"max", "xhigh"},
		{"minimal", "low"},
		{"HIGH", "high"},
	}
	for _, kind := range []string{routing.ProviderLlamaCPP, routing.ProviderVLLM} {
		for _, f := range reasoningFormats {
			for _, tc := range cases {
				t.Run(kind+"/"+f.name+"/"+tc.requested, func(t *testing.T) {
					srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: kind, reasoning: &qwen4Levels})
					body := sendOne(t, srv, upstream, f.path, f.body(f.effort(tc.requested)))
					requireEffortKeys(t, body, `{"reasoning_effort":"`+tc.applied+`","chat_template_kwargs":{"reasoning_effort":"`+tc.applied+`"}}`)
				})
			}
		}
	}
}

// TestTranslatePathOffSendsEnableThinkingOnly: off (requested as none, or as
// Anthropic thinking disabled) on a mapping that offers off is sent as
// chat_template_kwargs.enable_thinking=false and nothing else -- no
// reasoning_effort at the top level or in the kwargs. On a mapping without
// off it becomes the lowest level.
func TestTranslatePathOffSendsEnableThinkingOnly(t *testing.T) {
	offRequests := []struct {
		name, path, body string
	}{
		{"chat none", "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("none"))},
		{"responses none", "/v1/responses", reasoningFormats[1].body(reasoningFormats[1].effort("none"))},
		{"anthropic thinking disabled", "/v1/messages", reasoningFormats[2].body(`,"thinking":{"type":"disabled"}`)},
	}
	for _, kind := range []string{routing.ProviderLlamaCPP, routing.ProviderVLLM} {
		for _, rq := range offRequests {
			t.Run(kind+"/"+rq.name, func(t *testing.T) {
				srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: kind, reasoning: &qwen4Levels})
				body := sendOne(t, srv, upstream, rq.path, rq.body)
				requireEffortKeys(t, body, `{"chat_template_kwargs":{"enable_thinking":false}}`)
				if rq.name == "chat none" {
					got, _ := json.Marshal(body)
					requireJSONEqual(t, "upstream body", got, `{"model":"upstream-model","stream":false,"messages":[{"role":"user","content":"hi"}],"chat_template_kwargs":{"enable_thinking":false}}`)
				}
			})
		}
	}
	t.Run("no off level maps to the lowest", func(t *testing.T) {
		srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderLlamaCPP, reasoning: &routing.ReasoningSetting{Levels: []string{"low", "medium", "xhigh"}, Default: "xhigh", Source: routing.CapabilitySourceManual}})
		body := sendOne(t, srv, upstream, "/v1/messages", reasoningFormats[2].body(`,"thinking":{"type":"disabled"}`))
		requireEffortKeys(t, body, `{"reasoning_effort":"low","chat_template_kwargs":{"reasoning_effort":"low"}}`)
	})
}

// TestTranslatePathDropsEffortWithoutLevels is Review Focus 2: on a covered
// mapping without levels -- never probed (no row) or the operator's explicit
// "kein Reasoning" -- the requested effort is dropped, not forwarded.
func TestTranslatePathDropsEffortWithoutLevels(t *testing.T) {
	seeds := map[string]*routing.ReasoningSetting{
		"no row":             nil,
		"explicit no levels": {Levels: []string{}, Source: routing.CapabilitySourceManual},
	}
	for name, rs := range seeds {
		for _, kind := range []string{routing.ProviderLlamaCPP, routing.ProviderVLLM} {
			for _, f := range reasoningFormats {
				t.Run(name+"/"+kind+"/"+f.name, func(t *testing.T) {
					srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: kind, reasoning: rs})
					body := sendOne(t, srv, upstream, f.path, f.body(f.effort("high")))
					requireEffortKeys(t, body, `{}`)
				})
			}
		}
	}
	t.Run("unknown requested string is no request", func(t *testing.T) {
		srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels})
		body := sendOne(t, srv, upstream, "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("turbo")))
		requireEffortKeys(t, body, `{}`)
	})
}

// TestTranslatePathNoRequestSendsNothing: without a requested level nothing
// is sent, so the backend applies its own default -- the mapping's stored
// default is not invented into the request.
func TestTranslatePathNoRequestSendsNothing(t *testing.T) {
	for _, kind := range []string{routing.ProviderLlamaCPP, routing.ProviderVLLM} {
		for _, f := range reasoningFormats {
			t.Run(kind+"/"+f.name, func(t *testing.T) {
				srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: kind, reasoning: &qwen4Levels})
				body := sendOne(t, srv, upstream, f.path, f.body(""))
				requireEffortKeys(t, body, `{}`)
			})
		}
	}
}

// TestLlamaSwapTargetIsCovered: llama-swap fronts llama-server and forwards
// chat_template_kwargs, so its mapping's levels apply like llama.cpp's.
func TestLlamaSwapTargetIsCovered(t *testing.T) {
	srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderLlamaSwap, reasoning: &qwen4Levels})
	body := sendOne(t, srv, upstream, "/v1/chat/completions", reasoningFormats[0].body(reasoningFormats[0].effort("medium")))
	requireEffortKeys(t, body, `{"reasoning_effort":"high","chat_template_kwargs":{"reasoning_effort":"high"}}`)
}

// TestTokenFlagNoLongerChangesBehaviour: the token's
// claude_effort_compatibility switch is consulted nowhere on this path; on
// and off give an identical upstream body, in every format.
func TestTokenFlagNoLongerChangesBehaviour(t *testing.T) {
	for _, f := range reasoningFormats {
		t.Run(f.name, func(t *testing.T) {
			var got [2][]byte
			for i, flag := range []bool{false, true} {
				srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels, flag: flag})
				got[i], _ = json.Marshal(sendOne(t, srv, upstream, f.path, f.body(f.effort("medium"))))
			}
			requireJSONEqual(t, "flag-on upstream body", got[1], string(got[0]))
			if !strings.Contains(string(got[0]), `"chat_template_kwargs":{"reasoning_effort":"high"}`) {
				t.Fatalf("upstream body = %s, want the mapped level in the kwargs", got[0])
			}
		})
	}
}

// TestUncoveredTargetsKeepTodaysEffortBehaviour is Review Focus 5: on a target
// without per-mapping levels the newly read chat and Anthropic efforts are
// cleared, exactly as before they were read, while a Responses effort keeps
// flowing (to the OpenAI Responses provider of a subscription, or as the
// top-level reasoning_effort of a generic OpenAI-compatible target).
func TestUncoveredTargetsKeepTodaysEffortBehaviour(t *testing.T) {
	t.Run("generic OpenAI-compatible target, end to end", func(t *testing.T) {
		cases := []struct {
			format reasoningFormat
			want   string
		}{
			{reasoningFormats[0], `{}`},
			{reasoningFormats[1], `{"reasoning_effort":"medium"}`},
			{reasoningFormats[2], `{}`},
		}
		for _, tc := range cases {
			t.Run(tc.format.name, func(t *testing.T) {
				// A stray reasoning row on an uncovered mapping is ignored.
				srv, upstream := newReasoningTestServer(t, reasoningSeed{appType: routing.ProviderLiteLLM, reasoning: &qwen4Levels})
				body := sendOne(t, srv, upstream, tc.format.path, tc.format.body(tc.format.effort("medium")))
				requireEffortKeys(t, body, tc.want)
			})
		}
	})

	t.Run("vendor targets, at the policy", func(t *testing.T) {
		vendors := map[string]routing.Target{
			"vendor OpenAI":       {Provider: routing.ProviderVendorOpenAI, RouteID: reasoningRouteID},
			"vendor Anthropic":    {Provider: routing.ProviderVendorAnthropic, RouteID: reasoningRouteID},
			"vendor Gemini":       {Provider: routing.ProviderVendorGemini, RouteID: reasoningRouteID},
			"OpenAI subscription": {Provider: routing.ProviderVendorOpenAISubscription, Subscription: true, RouteID: reasoningRouteID},
		}
		sources := map[string]string{
			inference.ReasoningEffortSourceChat:      "",
			inference.ReasoningEffortSourceAnthropic: "",
			inference.ReasoningEffortSourceResponses: "medium",
		}
		for vname, target := range vendors {
			for source, want := range sources {
				t.Run(vname+"/"+source, func(t *testing.T) {
					st := &reasoningStoreStub{rows: map[string]routing.ReasoningSetting{reasoningRouteID: qwen4Levels}}
					srv := &Server{Routes: st}
					req := inference.Request{ReasoningEffort: "medium", ReasoningEffortSource: source}
					srv.applyReasoningPolicy(context.Background(), target, &req)
					if req.ReasoningEffort != want || req.ReasoningEffortViaTemplateKwargs {
						t.Fatalf("effort=%q directive=%v, want %q and no directive", req.ReasoningEffort, req.ReasoningEffortViaTemplateKwargs, want)
					}
					if st.reads != 0 {
						t.Fatalf("an uncovered target read the reasoning row %d times, want 0", st.reads)
					}
				})
			}
		}
	})
}

// reasoningStoreStub serves MappingReasoning from a map (or fails with err)
// and counts the reads; every other routing.Store method is the nil embed.
type reasoningStoreStub struct {
	routing.Store
	rows  map[string]routing.ReasoningSetting
	err   error
	reads int
}

func (s *reasoningStoreStub) MappingReasoning(_ context.Context, mappingID string) (routing.ReasoningSetting, bool, error) {
	s.reads++
	if s.err != nil {
		return routing.ReasoningSetting{}, false, s.err
	}
	rs, ok := s.rows[mappingID]
	return rs, ok, nil
}

// TestReasoningForReadsTheRoutedMapping pins reasoningFor's answers: the
// routed mapping's row, not-ok for no row, no mapping id, no store or a
// failed read.
func TestReasoningForReadsTheRoutedMapping(t *testing.T) {
	ctx := context.Background()
	target := routing.Target{Provider: routing.ProviderLlamaCPP, RouteID: reasoningRouteID}

	st := &reasoningStoreStub{rows: map[string]routing.ReasoningSetting{reasoningRouteID: qwen4Levels}}
	if rs, ok := (&Server{Routes: st}).reasoningFor(ctx, target); !ok || rs.Default != "high" || len(rs.Levels) != 4 {
		t.Fatalf("reasoningFor = %+v, %v; want Qwen 4's row", rs, ok)
	}
	if _, ok := (&Server{Routes: &reasoningStoreStub{}}).reasoningFor(ctx, target); ok {
		t.Fatal("no row must be not-ok")
	}
	if _, ok := (&Server{Routes: st}).reasoningFor(ctx, routing.Target{Provider: routing.ProviderLlamaCPP}); ok {
		t.Fatal("a target without a mapping id must be not-ok")
	}
	if _, ok := (&Server{}).reasoningFor(ctx, target); ok {
		t.Fatal("a server without a store must be not-ok")
	}
	if _, ok := (&Server{Routes: &reasoningStoreStub{err: errors.New("boom")}}).reasoningFor(ctx, target); ok {
		t.Fatal("a failed read must be not-ok")
	}
}

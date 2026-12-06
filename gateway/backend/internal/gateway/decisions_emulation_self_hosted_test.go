// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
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
	"testing"
	"time"
)

// The self-hosted emulated route (#380 part 2): an ordinary application or a
// server_agent runtime spec whose decisions_mode / systemone_mode is the stored
// emulate is answered by its chat model through the provider's ordinary
// buffered chat call, for a token that opted in.

const (
	selfEmuModel    = "chat-emu"
	selfEmuUpstream = "chat_emu_real"
	selfEmuRouteID  = "route-chat-emu"
	// selfEmuOptInSecret opted into decisions_emulation; dev-secret did not.
	selfEmuOptInSecret = "emu-secret"
)

// selfEmuUpstreamCall is one request the fake self-hosted upstream saw.
type selfEmuUpstreamCall struct {
	path string
	body map[string]any
}

// newSelfEmuUpstream starts an upstream that answers the OpenAI-compatible chat
// path and Ollama's /api/chat with emulationAnswerText (with usage), and the
// two native decision paths with their canned answers. Every request is
// recorded.
func newSelfEmuUpstream(t *testing.T) (*httptest.Server, func() []selfEmuUpstreamCall) {
	t.Helper()
	calls := make(chan selfEmuUpstreamCall, 16)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		calls <- selfEmuUpstreamCall{path: r.URL.Path, body: body}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			out, _ := json.Marshal(map[string]any{
				"id": "chatcmpl-1", "object": "chat.completion", "model": selfEmuUpstream,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": emulationAnswerText}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 5, "total_tokens": 105},
			})
			_, _ = w.Write(out)
		case "/api/chat":
			out, _ := json.Marshal(map[string]any{
				"model": selfEmuUpstream, "done": true,
				"message":           map[string]any{"role": "assistant", "content": emulationAnswerText},
				"prompt_eval_count": 100, "eval_count": 5,
			})
			_, _ = w.Write(out)
		case "/v1/systemone":
			_, _ = io.WriteString(w, decisionsS1Answer)
		case "/v1/decisions":
			_, _ = io.WriteString(w, decisionsOAIAnswer)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"detail":"Not Found"}`)
		}
	}))
	t.Cleanup(up.Close)
	return up, func() []selfEmuUpstreamCall {
		var out []selfEmuUpstreamCall
		for {
			select {
			case c := <-calls:
				out = append(out, c)
			default:
				return out
			}
		}
	}
}

// selfEmuFixture describes the one application of a self-hosted emulation
// test server and its one mapping.
type selfEmuFixture struct {
	appType                  string
	decisionsMode, s1Mode    routing.EndpointMode
	verdicts                 []string
	spec                     bool // a server_agent runtime spec carries the modes
	specType                 string
	specDecisions, specS1Mod routing.EndpointMode
	reasoning                *routing.ReasoningSetting // the mapping's reasoning row, when set
}

// newSelfEmuServer builds a gateway with one application of f.appType at
// upstreamURL serving selfEmuModel (no verdict rows unless f.verdicts), the real
// provider multiplexer shape (Ollama client for ollama, the OpenAI-compatible
// client for the rest), and two tokens: dev-secret without and
// selfEmuOptInSecret with the decisions_emulation opt-in.
func newSelfEmuServer(t *testing.T, upstreamURL string, f selfEmuFixture) *Server {
	t.Helper()
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev User", Role: "admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	for _, tk := range []struct {
		id, secret string
		optIn      bool
	}{{"tok_dev", "dev-secret", false}, {"tok_emu", selfEmuOptInSecret, true}} {
		if err := directory.CreatePlainToken(context.Background(), store.TokenRecord{ID: tk.id, UserID: "usr_dev", Name: tk.id, Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, DecisionsEmulation: tk.optIn, CreatedAt: now, UpdatedAt: now}, tk.secret); err != nil {
			t.Fatalf("CreatePlainToken %s: %v", tk.id, err)
		}
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	ctx := context.Background()
	up, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", upstreamURL, err)
	}
	port, err := strconv.Atoi(up.Port())
	if err != nil {
		t.Fatalf("upstream port %q: %v", up.Port(), err)
	}
	if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv-emu", Name: "Emulation Upstream", Domain: up.Hostname(), Provider: f.appType, Endpoint: upstreamURL, Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app-emu", ServerID: "srv-emu", Type: f.appType, Port: port, Scheme: up.Scheme, APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorDecisions}, DecisionsMode: f.decisionsMode, SystemOneMode: f.s1Mode, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: selfEmuRouteID, ApplicationID: "app-emu", GatewayModelName: selfEmuModel, AppModelName: selfEmuUpstream, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	rows := make([]routing.CapabilityRow, 0, len(f.verdicts))
	for _, c := range f.verdicts {
		rows = append(rows, routing.CapabilityRow{Capability: c, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceManual, CheckedAt: now})
	}
	if len(rows) > 0 {
		if err := routeStore.UpsertMappingCapabilities(ctx, selfEmuRouteID, rows); err != nil {
			t.Fatalf("UpsertMappingCapabilities: %v", err)
		}
	}
	if f.reasoning != nil {
		if err := routeStore.UpsertMappingReasoning(ctx, selfEmuRouteID, *f.reasoning); err != nil {
			t.Fatalf("UpsertMappingReasoning: %v", err)
		}
	}
	if f.spec {
		if err := routeStore.UpsertRuntimeSpec(ctx, routing.RuntimeSpec{ID: "spec-emu", MappingID: selfEmuRouteID, Type: f.specType, APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorDecisions}, DecisionsMode: f.specDecisions, SystemOneMode: f.specS1Mod, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("UpsertRuntimeSpec: %v", err)
		}
	}
	if err := routeStore.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv-emu", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
	openAICompatible := provider.NewOpenAICompatibleClient(http.DefaultClient)
	prov := provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderOllama: provider.NewOllamaClient(http.DefaultClient),
	}, openAICompatible)
	return New(ServerDeps{
		Tokens:             tokens,
		Usage:              recorder,
		Provider:           prov,
		Routes:             routeStore,
		Portal:             portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
		InternalAuthSecret: "s3cret",
		Users:              directory,
	})
}

// onlySelfEmuRow is the one usage row of usr_dev.
func onlySelfEmuRow(t *testing.T, srv *Server) usage.Event {
	t.Helper()
	events := srv.Usage.ByUser("usr_dev")
	if len(events) != 1 {
		t.Fatalf("usage events = %d, want 1: %+v", len(events), events)
	}
	return events[0]
}

// requireOneChatCall fails unless the upstream saw exactly one call, on path,
// carrying the structured-output field (schemaField: response_format for the
// OpenAI-compatible client, format for Ollama) and no reasoning_effort.
func requireOneChatCall(t *testing.T, calls []selfEmuUpstreamCall, path, schemaField string) {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("upstream calls = %+v, want exactly one", calls)
	}
	c := calls[0]
	if c.path != path {
		t.Fatalf("upstream path = %q, want %q", c.path, path)
	}
	if c.body["model"] != selfEmuUpstream {
		t.Fatalf("upstream model = %v, want %s", c.body["model"], selfEmuUpstream)
	}
	if _, ok := c.body["reasoning_effort"]; ok {
		t.Fatalf("upstream body carries reasoning_effort: %v", c.body)
	}
	if _, ok := c.body["chat_template_kwargs"]; ok {
		t.Fatalf("upstream body carries chat_template_kwargs: %v", c.body)
	}
	if stream, _ := c.body["stream"].(bool); stream {
		t.Fatalf("upstream body streams: %v", c.body)
	}
	switch schemaField {
	case "response_format":
		rf, _ := c.body["response_format"].(map[string]any)
		js, _ := rf["json_schema"].(map[string]any)
		if rf["type"] != "json_schema" || js["schema"] == nil || js["name"] == nil || js["strict"] != true {
			t.Fatalf("upstream response_format = %v, want a strict json_schema", c.body["response_format"])
		}
	case "format":
		f, _ := c.body["format"].(map[string]any)
		if f["type"] != "object" {
			t.Fatalf("upstream format = %v, want the JSON schema object", c.body["format"])
		}
	}
}

// requireSelfEmuRow fails unless row is a decision_emulated success row on the
// application's mapping with providerPath and the upstream's tokens.
func requireSelfEmuRow(t *testing.T, row usage.Event, reqPath, providerPath string) {
	t.Helper()
	if !row.DecisionEmulated || row.Status != "success" || row.HTTPStatus != http.StatusOK || row.ReqPath != reqPath ||
		row.ProviderPath != providerPath || row.RouteID != selfEmuRouteID || row.AccountID != "" || row.Model != selfEmuModel {
		t.Fatalf("row = %+v, want a decision_emulated success row on %s for %s with provider_path %s", row, selfEmuRouteID, reqPath, providerPath)
	}
	if row.InputTokens != 100 || row.OutputTokens != 5 || row.TotalTokens != 105 {
		t.Fatalf("row tokens = in %d out %d total %d, want 100/5/105", row.InputTokens, row.OutputTokens, row.TotalTokens)
	}
}

// selfEmuPredicateAnswer is the client-facing OpenAI Decisions answer for
// decisionsRequestFor(selfEmuModel) on emulationAnswerText.
const selfEmuDecisionsAnswer = `{"answers":[` +
	`{"type":"predicate","name":"ok","probability":0.8},` +
	`{"type":"choice","name":null,"choice":"angry","confidence":0.75,"probabilities":[{"value":"calm","probability":0.25},{"value":"angry","probability":0.75}]}` +
	`],"model":"` + selfEmuModel + `","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":105}}`

// POST /v1/decisions for an unprobed model of a vllm application with
// decisions_mode emulate, asked by an opted-in token: one buffered chat
// completion with response_format and no reasoning_effort, the derived answer,
// the header, a decision_emulated row with provider_path /v1/chat/completions.
func TestSelfHostedEmulationDecisionsOnVLLM(t *testing.T) {
	up, calls := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeAuto})

	rec := postDecisions(t, srv, selfEmuOptInSecret, decisionsRequestFor(selfEmuModel))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	requireEmulatedHeader(t, rec)
	requireJSONEqual(t, "answer", rec.Body.Bytes(), selfEmuDecisionsAnswer)
	requireOneChatCall(t, calls(), "/v1/chat/completions", "response_format")
	requireSelfEmuRow(t, onlySelfEmuRow(t, srv), "/v1/decisions", "/v1/chat/completions")
}

// The emulator's constant low effort goes through the reasoning policy like a
// client's: on a vLLM mapping with levels it is mapped onto them (low on
// offered levels without low becomes the nearest, medium) and sent through
// chat_template_kwargs. Without levels it is dropped (the test above).
func TestSelfHostedEmulationMapsItsEffortOntoTheLevels(t *testing.T) {
	up, calls := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{
		appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeAuto,
		reasoning: &routing.ReasoningSetting{Levels: []string{"off", "medium", "xhigh"}, Default: "xhigh", Source: routing.CapabilitySourceManual},
	})

	rec := postDecisions(t, srv, selfEmuOptInSecret, decisionsRequestFor(selfEmuModel))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	got := calls()
	if len(got) != 1 {
		t.Fatalf("upstream calls = %+v, want exactly one", got)
	}
	effort, _ := json.Marshal(map[string]any{"reasoning_effort": got[0].body["reasoning_effort"], "chat_template_kwargs": got[0].body["chat_template_kwargs"]})
	requireJSONEqual(t, "upstream reasoning fields", effort, `{"reasoning_effort":"medium","chat_template_kwargs":{"reasoning_effort":"medium"}}`)
}

// POST /v1/systemone on systemone_mode emulate: translated, emulated, and
// translated back.
func TestSelfHostedEmulationSystemOneOnVLLM(t *testing.T) {
	up, calls := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeAuto, s1Mode: routing.EndpointModeEmulate})

	rec := postSystemOneAs(t, srv, selfEmuOptInSecret, systemOneTranslateRequestFor(selfEmuModel))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	requireEmulatedHeader(t, rec)
	var got struct {
		Answers map[string]struct {
			Type   string  `json:"type"`
			Noul   float64 `json:"noul"`
			Choice string  `json:"choice"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, rec.Body.String())
	}
	if got.Answers["ok"].Type != "noul" || got.Answers["ok"].Noul != 0.8 || got.Answers["q1"].Choice != "angry" {
		t.Fatalf("answer = %s, want System One answers ok (noul 0.8) and q1 (angry)", rec.Body.String())
	}
	requireOneChatCall(t, calls(), "/v1/chat/completions", "response_format")
	requireSelfEmuRow(t, onlySelfEmuRow(t, srv), "/v1/systemone", "/v1/chat/completions")
}

// Review Focus 3: decisions_mode emulate beside systemone_mode passthrough.
// /v1/decisions emulates; /v1/systemone stays native, needs its verdict, and
// carries no emulation mark.
func TestSelfHostedEmulationMixedModes(t *testing.T) {
	t.Run("decisions emulates", func(t *testing.T) {
		up, calls := newSelfEmuUpstream(t)
		srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModePassthrough, verdicts: []string{routing.CapabilityDecision}})
		rec := postDecisions(t, srv, selfEmuOptInSecret, decisionsRequestFor(selfEmuModel))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
		}
		requireEmulatedHeader(t, rec)
		requireOneChatCall(t, calls(), "/v1/chat/completions", "response_format")
	})
	t.Run("systemone passes through with its verdict", func(t *testing.T) {
		up, calls := newSelfEmuUpstream(t)
		srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModePassthrough, verdicts: []string{routing.CapabilityDecision}})
		rec := postSystemOneAs(t, srv, selfEmuOptInSecret, systemOneTranslateRequestFor(selfEmuModel))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-OP-Decision-Emulated"); got != "" {
			t.Fatalf("X-OP-Decision-Emulated = %q, want none on the native route", got)
		}
		got := calls()
		if len(got) != 1 || got[0].path != "/v1/systemone" {
			t.Fatalf("upstream calls = %+v, want one native /v1/systemone", got)
		}
		row := onlySelfEmuRow(t, srv)
		if row.DecisionEmulated || row.ProviderPath != "/v1/systemone" {
			t.Fatalf("row = %+v, want a native /v1/systemone row without the mark", row)
		}
	})
	t.Run("systemone without its verdict is not capable", func(t *testing.T) {
		up, calls := newSelfEmuUpstream(t)
		srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModePassthrough})
		rec := postSystemOneAs(t, srv, selfEmuOptInSecret, systemOneTranslateRequestFor(selfEmuModel))
		if rec.Code != http.StatusNotFound || errorCodeOf(t, rec.Body.Bytes()) != "routing.model_not_capable" {
			t.Fatalf("status = %d body = %s, want 404 routing.model_not_capable", rec.Code, rec.Body.String())
		}
		if got := calls(); len(got) != 0 {
			t.Fatalf("upstream calls = %+v, want none", got)
		}
	})
}

// Review Focus 1: a token without the opt-in asking a name only an emulate
// mapping serves gets today's 404 routing.model_not_capable and no upstream call.
func TestSelfHostedEmulationNeedsTheTokenOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		fixture          selfEmuFixture
	}{
		{"decisions", "/v1/decisions", decisionsRequestFor(selfEmuModel), selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeAuto}},
		{"systemone", "/v1/systemone", systemOneTranslateRequestFor(selfEmuModel), selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeAuto, s1Mode: routing.EndpointModeEmulate}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newSelfEmuUpstream(t)
			srv := newSelfEmuServer(t, up.URL, tc.fixture)

			rec := postImagesWithHeaders(t, srv, tc.path, tc.body, map[string]string{"Authorization": "Bearer dev-secret"})

			if rec.Code != http.StatusNotFound || errorCodeOf(t, rec.Body.Bytes()) != "routing.model_not_capable" {
				t.Fatalf("status = %d body = %s, want 404 routing.model_not_capable", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-OP-Decision-Emulated"); got != "" {
				t.Fatalf("X-OP-Decision-Emulated = %q, want none", got)
			}
			if got := calls(); len(got) != 0 {
				t.Fatalf("upstream calls = %+v, want none", got)
			}
		})
	}
}

// Review Focus 5: an Ollama application posts /api/chat with the schema as
// Ollama's format, and the JSON answer parses.
func TestSelfHostedEmulationOnOllama(t *testing.T) {
	up, calls := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderOllama, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeEmulate})

	rec := postDecisions(t, srv, selfEmuOptInSecret, decisionsRequestFor(selfEmuModel))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	requireEmulatedHeader(t, rec)
	requireJSONEqual(t, "answer", rec.Body.Bytes(), selfEmuDecisionsAnswer)
	requireOneChatCall(t, calls(), "/api/chat", "format")
	requireSelfEmuRow(t, onlySelfEmuRow(t, srv), "/v1/decisions", "/api/chat")
}

// A server_agent mapping whose runtime spec (type vllm) sets decisions_mode
// emulate is emulated through the agent router's OpenAI-compatible chat path.
func TestSelfHostedEmulationOnServerAgentSpec(t *testing.T) {
	up, calls := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{
		appType: routing.ProviderServerAgent, decisionsMode: routing.EndpointModeAuto, s1Mode: routing.EndpointModeAuto,
		spec: true, specType: "vllm", specDecisions: routing.EndpointModeEmulate, specS1Mod: routing.EndpointModeAuto,
	})

	rec := postDecisions(t, srv, selfEmuOptInSecret, decisionsRequestFor(selfEmuModel))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	requireEmulatedHeader(t, rec)
	requireOneChatCall(t, calls(), "/v1/chat/completions", "response_format")
	requireSelfEmuRow(t, onlySelfEmuRow(t, srv), "/v1/decisions", "/v1/chat/completions")
}

// A stale emulate on an incapable kind (vllm_sr) is never routed to the chat
// model, not even for an opted-in token.
func TestSelfHostedEmulationStaleOnIncapableKind(t *testing.T) {
	up, calls := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVllmSR, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeAuto})

	rec := postDecisions(t, srv, selfEmuOptInSecret, decisionsRequestFor(selfEmuModel))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body = %s, want 404", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-OP-Decision-Emulated"); got != "" {
		t.Fatalf("X-OP-Decision-Emulated = %q, want none", got)
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("upstream calls = %+v, want none", got)
	}
}

// The post-resolve recheck of the opt-in: a target whose route settled to
// emulate is refused 404 routing.model_not_capable (and recorded) for a token
// without decisions_emulation, even if a candidate filter let it through, and
// marked DecisionEmulated for one with it.
func TestSettleSelfHostedEmulationRechecksTheOptIn(t *testing.T) {
	up, _ := newSelfEmuUpstream(t)
	srv := newSelfEmuServer(t, up.URL, selfEmuFixture{appType: routing.ProviderVLLM, decisionsMode: routing.EndpointModeEmulate, s1Mode: routing.EndpointModeAuto})
	target := routing.Target{RouteID: selfEmuRouteID, ServerID: "srv-emu", Provider: routing.ProviderVLLM, DecisionsMode: routing.EndpointModeEmulate}
	call := func(optIn bool) (routing.Target, bool, *httptest.ResponseRecorder) {
		tok := auth.Token{ID: "tok_dev", UserID: "usr_dev", DecisionsEmulation: optIn}
		c := decisionsCall{token: tok, req: inference.Request{Model: selfEmuModel, APIFlavor: apiFlavorOpenAIDecisions}, start: time.Now(), endpoint: endpointDecisions}
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/decisions", nil)
		got, ok := srv.settleSelfHostedEmulation(rec, r, c, target, routing.EndpointModeEmulate)
		return got, ok, rec
	}

	if _, ok, rec := call(false); ok || rec.Code != http.StatusNotFound || errorCodeOf(t, rec.Body.Bytes()) != "routing.model_not_capable" {
		t.Fatalf("without the opt-in: ok = %v status = %d body = %s, want a 404 routing.model_not_capable refusal", ok, rec.Code, rec.Body.String())
	}
	row := onlySelfEmuRow(t, srv)
	if row.ErrorCode != "routing.model_not_capable" || row.RouteID != selfEmuRouteID || row.DecisionEmulated {
		t.Fatalf("refusal row = %+v, want a model_not_capable row on the target without the mark", row)
	}
	got, ok, _ := call(true)
	if !ok || !got.DecisionEmulated {
		t.Fatalf("with the opt-in: ok = %v target = %+v, want the target marked DecisionEmulated", ok, got)
	}
}

// upstreamPath of an emulated decision target is the chat path its provider
// client posts to, on both decision endpoints.
func TestUpstreamPathOfAnEmulatedTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target routing.Target
		want   string
	}{
		{"subscription", routing.Target{Provider: routing.ProviderVendorOpenAISubscription, Subscription: true}, "/responses"},
		{"vllm", routing.Target{Provider: routing.ProviderVLLM}, "/v1/chat/completions"},
		{"server_agent", routing.Target{Provider: routing.ProviderServerAgent, LiveProgressSpecType: "vllm"}, "/v1/chat/completions"},
		{"ollama", routing.Target{Provider: routing.ProviderOllama}, "/api/chat"},
		{"openai-compatible prefix", routing.Target{Provider: routing.ProviderVLLM, OpenAIPathPrefix: "/gateway"}, "/gateway/chat/completions"},
	} {
		for _, flavor := range []string{apiFlavorOpenAIDecisions, apiFlavorSystemOne} {
			t.Run(tc.name+"/"+flavor, func(t *testing.T) {
				target := tc.target
				target.DecisionEmulated = true
				target.DecisionsMode = routing.EndpointModeEmulate
				target.SystemOneMode = routing.EndpointModeEmulate
				if got := upstreamPath(target, flavor, endpointDecisions); got != tc.want {
					t.Fatalf("upstreamPath = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

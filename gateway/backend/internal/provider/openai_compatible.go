// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"

	"github.com/coder/websocket"
)

// maxToolArgumentsBytes bounds the per-tool-call streamed argument accumulation.
const maxToolArgumentsBytes = 1 << 20 // 1 MiB

type OpenAICompatibleClient struct {
	http *http.Client
	// liveProgress memoizes the upstreams that REJECTED the advisory
	// live-progress request parameters as the recording path sends them -- both
	// of them on this client's own translate path, `timings_per_token` alone when
	// internal/gateway's native passthrough records one. Negative verdicts only,
	// see liveProgressMemo (live_progress.go). Held per client rather than as a
	// package global so its lifetime is the client's: one process-wide client in
	// production, an isolated one per test -- which is also what makes the two
	// endpoints share one memo, since the Multiplexer resolves both to it.
	liveProgress *liveProgressMemo
}

func NewOpenAICompatibleClient(httpClient *http.Client) *OpenAICompatibleClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &OpenAICompatibleClient{http: httpClient, liveProgress: newLiveProgressMemo()}
}

func (c *OpenAICompatibleClient) Complete(ctx context.Context, target routing.Target, req inference.Request) (Response, error) {
	if target.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, target.Timeout)
		defer cancel()
	}
	reqBody := map[string]any{
		"model":    providerModel(target, req),
		"stream":   false,
		"messages": openAIMessages(req.Messages),
	}
	openAIToolFields(reqBody, req)
	openAISamplingFields(reqBody, req)
	openAIChatTemplateReasoningEffort(reqBody, req)
	openAIResponseFormat(reqBody, req)
	body, err := json.Marshal(reqBody)
	if err != nil {
		return Response{}, fmt.Errorf("%w: encode request", ErrInvalidResponse)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL(target.Endpoint, target.OpenAIPathPrefixOrDefault()+"/chat/completions"), bytes.NewReader(body))
	if err != nil {
		return Response{}, fmt.Errorf("%w: create request: %v", ErrUnavailable, err)
	}
	httpReq.Header.Set(contentTypeHeader, jsonContentType)
	applyUpstreamAuth(ctx, httpReq)
	sink := CaptureSinkFrom(ctx)
	sink.RecordRequest(httpReq.Header, body)
	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Response{}, ErrTimeout
		}
		return Response{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return Response{}, chatStatusError(target, httpResp)
	}
	respBytes, err := io.ReadAll(httpResp.Body)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Response{}, ErrTimeout
		}
		return Response{}, fmt.Errorf("%w: read response: %v", ErrInvalidResponse, err)
	}
	sink.RecordResponseHeaders(httpResp.Header)
	sink.WriteResponse(respBytes)
	var decoded struct {
		Choices []struct {
			Message struct {
				Content          string           `json:"content"`
				ReasoningContent string           `json:"reasoning_content"`
				Reasoning        string           `json:"reasoning"`
				ToolCalls        []openAIToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			TotalTokens         int `json:"total_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Timings *struct {
			PromptPerSecond    float64 `json:"prompt_per_second"`
			PredictedPerSecond float64 `json:"predicted_per_second"`
			DraftN             int     `json:"draft_n"`
		} `json:"timings"`
	}
	if err := json.Unmarshal(respBytes, &decoded); err != nil {
		return Response{}, fmt.Errorf("%w: decode response: %v", ErrInvalidResponse, err)
	}
	if len(decoded.Choices) == 0 {
		return Response{}, fmt.Errorf("%w: missing choice", ErrInvalidResponse)
	}
	choice := decoded.Choices[0]
	toolCalls := toolCallsFrom(choice.Message.ToolCalls)
	reasoning := choice.Message.ReasoningContent
	if reasoning == "" {
		reasoning = choice.Message.Reasoning
	}
	// A tool-call-only OR reasoning-only response has empty content but is valid: a
	// reasoning model can emit only its analysis channel (e.g. truncated at
	// max_tokens), which the streaming path also accepts — reject only a genuinely
	// empty choice (no content, no tool calls, no reasoning).
	if choice.Message.Content == "" && len(toolCalls) == 0 && reasoning == "" {
		return Response{}, fmt.Errorf("%w: missing choice content", ErrInvalidResponse)
	}
	totalTokens := decoded.Usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = decoded.Usage.PromptTokens + decoded.Usage.CompletionTokens
	}
	usage := inference.Usage{
		InputTokens:  decoded.Usage.PromptTokens,
		OutputTokens: decoded.Usage.CompletionTokens,
		TotalTokens:  totalTokens,
		CachedTokens: decoded.Usage.PromptTokensDetails.CachedTokens,
	}
	if decoded.Timings != nil {
		usage.PromptPerSecond = decoded.Timings.PromptPerSecond
		usage.TokensPerSecond = decoded.Timings.PredictedPerSecond
		usage.DraftTokens = decoded.Timings.DraftN
	}
	return Response{
		Text:         choice.Message.Content,
		Usage:        usage,
		ToolCalls:    toolCalls,
		Reasoning:    reasoning,
		FinishReason: choice.FinishReason,
	}, nil
}

// openAIToolCall is a Chat Completions tool call (used in both the non-stream
// response and — accumulated across deltas — the stream).
type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func toolCallsFrom(calls []openAIToolCall) []inference.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]inference.ToolCall, 0, len(calls))
	for _, tc := range calls {
		out = append(out, inference.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	return out
}

// sdcppModelsPath is where stable-diffusion.cpp lists its real model. Its
// /v1/models reports the static placeholder "sd-cpp-local" instead, which the
// server does not dispatch on (it ignores the request's model field).
const sdcppModelsPath = "/sdapi/v1/sd-models"

// modelDiscoveryFor returns where an application type lists its models and
// how to decode that listing. It is derived from the TYPE alone, never from
// the application's LoadedModelsPath: that field answers "what is loaded
// right now", has a stock value for most types (/props, /running), and
// discovery read from it would disable every model that is merely not loaded
// at the moment -- permanently, since reconcile never re-enables a mapping it
// already has.
//
// pathPrefix is the target's normalised OpenAI-dialect prefix
// (Target.OpenAIPathPrefixOrDefault); every type but stable_diffusion_cpp and vllm_sr
// lists at {pathPrefix}/models, while those two keep a fixed, unprefixed path.
func modelDiscoveryFor(providerType, pathPrefix string) (path string, decode func(io.Reader) ([]string, error)) {
	if strings.TrimSpace(providerType) == routing.ProviderStableDiffusionCpp {
		return sdcppModelsPath, decodeSdcppModelList
	}
	if strings.TrimSpace(providerType) == routing.ProviderVllmSR {
		return vllmSRModelsPath, decodeOpenAIModelList
	}
	return pathPrefix + "/models", decodeOpenAIModelList
}

// vllmSRModelsPath is the System One model listing of a vllm_sr application:
// the decision models, not /v1/models (the router's own chat models). Fixed and
// unprefixed, like sdcppModelsPath.
const vllmSRModelsPath = "/v1/systemone/models"

// decodeSingleJSON decodes exactly one JSON value from r into v and requires
// that nothing but optional whitespace follows it. Model-discovery listings
// feed reconcileApplicationModels, which reads an empty listing as "the
// upstream serves nothing" and disables every mapping -- permanently, since it
// never re-enables one. json.Decoder.Decode stops at the end of the first value
// and ignores trailing bytes, so without this a 200 body of `[]` followed by a
// proxy's error page would decode as an empty listing and trigger that disable.
// The second Decode returns io.EOF when only whitespace remains (clean), nil
// when another JSON value follows, and a syntax error on non-JSON bytes; every
// non-EOF outcome is the trailing data we reject.
func decodeSingleJSON(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(v); err != nil {
		return err
	}
	switch err := dec.Decode(&json.RawMessage{}); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errors.New("unexpected data after JSON value")
	default:
		return fmt.Errorf("unexpected data after JSON value: %w", err)
	}
}

// decodeOpenAIModelList decodes the OpenAI {"data":[{"id":...}]} listing.
func decodeOpenAIModelList(r io.Reader) ([]string, error) {
	var decoded struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := decodeSingleJSON(r, &decoded); err != nil {
		return nil, err
	}
	models := make([]string, 0, len(decoded.Data))
	for _, m := range decoded.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, nil
}

// decodeSdcppModelList decodes stable-diffusion.cpp's /sdapi/v1/sd-models. It
// shares the name extraction with the loaded probe (sdcppLoadedModels), so
// the two agree on a model's name by construction -- but not its tolerance:
// discovery feeds reconcileApplicationModels, which disables every mapping
// missing from the result, so a body it cannot read must be an error. A
// non-empty list in which no entry names a model is a changed shape, not an
// empty server -- and neither is a bare JSON `null`, which decodes to a nil
// slice with no decode error and so must be rejected explicitly.
func decodeSdcppModelList(r io.Reader) ([]string, error) {
	var entries []any
	if err := decodeSingleJSON(r, &entries); err != nil {
		return nil, err
	}
	if entries == nil {
		return nil, errors.New("listing is null, not a list")
	}
	names := sdcppLoadedModels(entries)
	if len(entries) > 0 && len(names) == 0 {
		return nil, errors.New("no entry carries a model_name")
	}
	return names, nil
}

func (c *OpenAICompatibleClient) ListModels(ctx context.Context, target routing.Target) ([]string, error) {
	if target.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, target.Timeout)
		defer cancel()
	}
	discoveryPath, decode := modelDiscoveryFor(target.Provider, target.OpenAIPathPrefixOrDefault())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL(target.Endpoint, discoveryPath), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: create request: %v", ErrUnavailable, err)
	}
	applyUpstreamAuth(ctx, httpReq)
	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, unavailableStatus(httpResp.StatusCode)
	}
	models, err := decode(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: decode response: %v", ErrInvalidResponse, err)
	}
	return models, nil
}

var _ Prober = (*OpenAICompatibleClient)(nil)

// Probe issues a GET against the application's health path; a 2xx is reachable.
func (c *OpenAICompatibleClient) Probe(ctx context.Context, target routing.Target, path string) error {
	return httpProbe(ctx, c.http, target, path)
}

var _ LoadedModelLister = (*OpenAICompatibleClient)(nil)

// LoadedModels GETs the configured status endpoint and parses the loaded model
// names (llama-swap /running, /v1/models, llama.cpp /props — see parseLoadedModels).
func (c *OpenAICompatibleClient) LoadedModels(ctx context.Context, target routing.Target, statusPath, format string) ([]string, error) {
	return fetchLoadedModels(ctx, c.http, target, statusPath, format)
}

var _ LoadedModelInfoLister = (*OpenAICompatibleClient)(nil)

// LoadedModelInfos is LoadedModels plus each model's context window from the
// same status document (see parseLoadedModelInfos).
func (c *OpenAICompatibleClient) LoadedModelInfos(ctx context.Context, target routing.Target, statusPath, format string) ([]ModelInfo, error) {
	return fetchLoadedModelInfos(ctx, c.http, target, statusPath, format)
}

var _ ModelUnloader = (*OpenAICompatibleClient)(nil)

// UnloadModel implements ModelUnloader via llama-swap's unload endpoint. On a non-llama-swap
// OpenAI-compatible upstream (plain llama.cpp, vLLM) the endpoint 404s => (false, nil).
func (c *OpenAICompatibleClient) UnloadModel(ctx context.Context, target routing.Target, model string) (bool, error) {
	if strings.TrimSpace(model) == "" {
		return false, nil
	}
	return postUnloadLlamaSwap(ctx, c.http, target, model)
}

var _ ModelInfoProber = (*OpenAICompatibleClient)(nil)

// ProbeModelInfo GETs the configured probe path (llama.cpp /props) and parses the
// loaded model's name + context size.
func (c *OpenAICompatibleClient) ProbeModelInfo(ctx context.Context, target routing.Target, probePath string) ([]ModelInfo, error) {
	return fetchModelInfo(ctx, c.http, target, probePath)
}

var _ MemoryProber = (*OpenAICompatibleClient)(nil)

// ProbeServerMemory GETs the configured capacity-probe path and parses the upstream
// saturation signal (llama.cpp /metrics Prometheus or /props|/slots JSON).
func (c *OpenAICompatibleClient) ProbeServerMemory(ctx context.Context, target routing.Target, probePath, format string) (ServerMemory, error) {
	return fetchServerMemory(ctx, c.http, target, probePath, format)
}

// openAIMessages builds OpenAI chat messages: a tool-result message becomes
// {role:"tool", tool_call_id, content}; an assistant message with tool calls adds
// a tool_calls array; a message with image parts uses array content with
// image_url blocks; otherwise plain string content.
func openAIMessages(messages []inference.Message) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		m := map[string]any{"role": string(msg.Role)}

		// Tool-result message: {role:"tool", tool_call_id, content}.
		if msg.Role == inference.RoleTool {
			m["content"] = msg.Text()
			if msg.ToolCallID != "" {
				m["tool_call_id"] = msg.ToolCallID
			}
			out = append(out, m)
			continue
		}

		hasImage := false
		for _, p := range msg.Content {
			if p.Type == inference.ContentImage {
				hasImage = true
				break
			}
		}
		if hasImage {
			blocks := make([]map[string]any, 0, len(msg.Content))
			for _, p := range msg.Content {
				switch p.Type {
				case inference.ContentText:
					if p.Text != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
					}
				case inference.ContentImage:
					blocks = append(blocks, map[string]any{"type": "image_url", "image_url": map[string]any{"url": p.ImageURL}})
				}
			}
			m["content"] = blocks
		} else {
			m["content"] = msg.Text()
		}

		// Assistant tool/function calls.
		if len(msg.ToolCalls) > 0 {
			calls := make([]map[string]any, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				args := tc.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				calls = append(calls, map[string]any{
					"id":       tc.ID,
					"type":     "function",
					"function": map[string]any{"name": tc.Name, "arguments": args},
				})
			}
			m["tool_calls"] = calls
		}
		// Thread the assistant turn's chain-of-thought back to the upstream as
		// reasoning_content so a reasoning model (harmony/gpt-oss) keeps continuity
		// across the tool loop. Non-standard but honored by llama.cpp; other servers
		// ignore an unknown field.
		if msg.Role == inference.RoleAssistant && msg.Reasoning != "" {
			m["reasoning_content"] = msg.Reasoning
		}
		out = append(out, m)
	}
	return out
}

// openAITools converts internal tool definitions into the Chat Completions
// (nested) tool shape: {type:"function", function:{name, description, parameters}}.
func openAITools(tools []inference.Tool) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		fn := map[string]any{"name": t.Name}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		if t.Parameters != nil {
			fn["parameters"] = t.Parameters
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out
}

// openAIToolFields adds tools + tool_choice to the request body when present.
func openAIToolFields(body map[string]any, req inference.Request) {
	if tools := openAITools(req.Tools); len(tools) > 0 {
		body["tools"] = tools
		if req.ToolChoice != nil {
			body["tool_choice"] = req.ToolChoice
		}
	}
}

// openAIResponseFormat renders req.OutputSchema as the chat-completions
// structured-output block; absent when the request has no OutputSchema.
func openAIResponseFormat(body map[string]any, req inference.Request) {
	if req.OutputSchema == nil {
		return
	}
	body["response_format"] = map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   req.OutputSchema.Name,
			"schema": req.OutputSchema.Schema,
			"strict": req.OutputSchema.Strict,
		},
	}
}

// openAISamplingFields adds temperature/max_tokens/stop/reasoning_effort to the
// request body when set. The level "off" is never sent as a reasoning_effort
// level: it is chat_template_kwargs.enable_thinking = false (see
// openAIChatTemplateReasoningEffort), plus the top-level reasoning_effort
// "none" when the gateway marked the target as llama.cpp
// (req.ReasoningOffTopLevelNone).
func openAISamplingFields(body map[string]any, req inference.Request) {
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if len(req.Stop) > 0 {
		body["stop"] = req.Stop
	}
	switch {
	case req.ReasoningEffort == reasoningLevelOff:
		if req.ReasoningEffortViaTemplateKwargs && req.ReasoningOffTopLevelNone {
			body["reasoning_effort"] = "none"
		}
	case req.ReasoningEffort != "":
		body["reasoning_effort"] = req.ReasoningEffort
	}
}

// reasoningLevelOff is the canonical "thinking off" level the gateway
// reasoning policy may hand the provider.
const reasoningLevelOff = "off"

// openAIChatTemplateReasoningEffort delivers the mapped reasoning level
// through chat_template_kwargs, which is what a chat-template-driven backend
// (llama.cpp, vLLM, llama-swap) applies -- Strata, also covered, reads the
// top-level reasoning_effort and the kwargs enable_thinking: a level as
// chat_template_kwargs.reasoning_effort (the top-level reasoning_effort from
// openAISamplingFields is kept too), "off" as
// chat_template_kwargs.enable_thinking = false and no level -- llama.cpp
// rejects enable_thinking false beside a level (the top-level "none" for a
// llama.cpp target is no level: llama.cpp reads it as off). Gated by the gateway
// directive, which the reasoning policy sets only for such a target. The body
// is built by the gateway (no client passthrough of chat_template_kwargs on
// this path), so the merge only has to tolerate an absent kwargs object. A
// pure function of its arguments, like the surrounding helpers, so the stream
// retry rebuilds cleanly.
func openAIChatTemplateReasoningEffort(body map[string]any, req inference.Request) {
	if !req.ReasoningEffortViaTemplateKwargs || req.ReasoningEffort == "" {
		return
	}
	kwargs, ok := body["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs == nil {
		kwargs = map[string]any{}
	}
	if req.ReasoningEffort == reasoningLevelOff {
		delete(kwargs, "reasoning_effort")
		kwargs["enable_thinking"] = false
	} else {
		kwargs["reasoning_effort"] = req.ReasoningEffort
	}
	body["chat_template_kwargs"] = kwargs
}

var _ NativeProxyClient = (*OpenAICompatibleClient)(nil)

// ProxyNative forwards the raw client body to the upstream's own endpoint path
// (native passthrough for Codex /v1/responses and Claude Code /v1/messages).
func (c *OpenAICompatibleClient) ProxyNative(ctx context.Context, target routing.Target, path string, body []byte, contentType string) (*ProxyResponse, error) {
	return doNativeProxy(ctx, c.http, target, path, body, contentType)
}

var _ NativeDuplexProxyClient = (*OpenAICompatibleClient)(nil)

// ProxyNativeDuplex streams body (chunked) to the upstream's own endpoint path
// while returning its still-open response -- the live-transcription relay to
// audio.cpp's /v1/audio/transcriptions/live. This one client serves both a direct
// audio_cpp target and, with the agent router's URL as target.Endpoint, a
// server_agent target, so both reach the same implementation. See
// NativeDuplexProxyClient for the body-ownership and timeout contract.
func (c *OpenAICompatibleClient) ProxyNativeDuplex(ctx context.Context, target routing.Target, path string, body io.Reader, contentType string) (*ProxyResponse, error) {
	return doNativeDuplexProxy(ctx, c.http, target, path, body, contentType)
}

var _ NativeWebSocketDialer = (*OpenAICompatibleClient)(nil)

// DialWebSocket dials a WebSocket on the upstream through this client's transport. See
// NativeWebSocketDialer.
func (c *OpenAICompatibleClient) DialWebSocket(ctx context.Context, target routing.Target, path, rawQuery string, header http.Header) (*websocket.Conn, *http.Response, error) {
	return dialNativeWebSocket(ctx, c.http, target, path, rawQuery, header)
}

var _ StreamingClient = (*OpenAICompatibleClient)(nil)

// streamRequestBody builds the Chat Completions STREAMING body. withLiveProgress
// adds the two advisory live-progress parameters (see live_progress.go); without
// it the body is exactly what this client sent before that feature existed.
//
// Note that dropping them puts `stream_options` back to exactly
// `{"include_usage": true}` rather than removing the key: include_usage is what
// makes the terminal usage chunk arrive at all, and every completed-request
// figure (tokens, cost, the recorded rate) depends on it. Losing an advisory
// mid-stream number must not cost the authoritative final one.
//
// Deliberately a pure function of its arguments, so CompleteStream's retry
// rebuilds the body from scratch instead of mutating the first attempt's map.
func streamRequestBody(target routing.Target, req inference.Request, withLiveProgress bool) ([]byte, error) {
	body := map[string]any{
		"model":          providerModel(target, req),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"messages":       openAIMessages(req.Messages),
	}
	openAIToolFields(body, req)
	openAISamplingFields(body, req)
	openAIChatTemplateReasoningEffort(body, req)
	if withLiveProgress {
		// Ask for an EXACT running output-token count mid-stream. llama.cpp then
		// attaches its timings object (predicted_n + predicted_per_second) to every
		// partial; vLLM puts its running completion_tokens on every chunk.
		// continuous_usage_stats is inert without include_usage, which is set above
		// and must stay set. See live_progress.go for why this is only a hint.
		body["timings_per_token"] = true
		body["stream_options"] = map[string]any{
			"include_usage":          true,
			"continuous_usage_stats": true,
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%w: encode request", ErrInvalidResponse)
	}
	return raw, nil
}

// SchemaRejectionStatus reports whether status is one an upstream uses to refuse a
// body it could not accept: 400 Bad Request or 422 Unprocessable Entity, and
// nothing else. 503 is excluded ON PURPOSE -- unavailableStatus maps it to
// ErrUpstreamStarting, which the load runner consumes as "still warming up", and
// re-issuing the request would both destroy that signal and hit an upstream that
// is not ready. Every other status keeps its existing meaning too.
//
// Exported so the native-passthrough path in internal/gateway decides with the
// SAME class, by construction rather than by comment: it injects
// `timings_per_token` under the operator's opt-in and, having no retry, reacts
// to a refusal by recording it through LiveProgressRejectionMemo. Widening this
// set there would be the expensive mistake -- an auth failure (401/403) or a
// wrong path (404) would poison the memo for the whole TTL on an upstream that
// never objected to the key at all.
func SchemaRejectionStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}

var _ LiveProgressRejectionMemo = (*OpenAICompatibleClient)(nil)

// LiveProgressRejected implements LiveProgressRejectionMemo over the client's own
// memo -- the same object CompleteStream's guard consults, which is the whole
// point of the seam.
func (c *OpenAICompatibleClient) LiveProgressRejected(target routing.Target) bool {
	return c.liveProgress.rejects(target.RouteID)
}

// RecordLiveProgressRejection implements LiveProgressRejectionMemo. Both memo
// methods are nil-receiver-safe and take the lock themselves, so a zero-value
// client (liveProgress == nil) and concurrent requests are both fine here.
func (c *OpenAICompatibleClient) RecordLiveProgressRejection(target routing.Target) {
	c.liveProgress.recordRejection(target.RouteID)
}

// CompleteStream streams a chat completion, translating the upstream's SSE into
// this codebase's StreamEvents.
//
// The two live-progress parameters are ADVISORY: no live figure may fail, delay or
// alter a request. So a schema rejection is made a NON-EVENT rather than predicted
// -- the shape clause of live_progress.go's three-layer rule is only a
// performance hint -- and an
// upstream that refuses them is re-asked once without them. The retry is invisible
// to the client because all three of its guards must hold:
//
//  1. the parameters were actually sent (liveProgress). A request that never
//     carried them is never retried, so an ordinary 400 keeps its meaning.
//  2. the failure is of the schema-rejection class: a 400/422 status
//     (SchemaRejectionStatus) or an in-stream error frame. Never 503, never any
//     other status, and never an agent router frame reporting an EnsureRunning
//     failure (retryableErrorFrame), whose retry would repeat the EnsureRunning
//     call, a second start of the child included.
//  3. nothing has been emitted yet -- an explicit boolean set on the first
//     SUCCESSFUL emit, so the invariant is CHECKED rather than inferred from where
//     the code happens to sit.
//
// With (3) holding, the already-sent 200 + text/event-stream headers stop being a
// liability: there is no failure to report to the client, so the second attempt
// just proceeds, minus one advisory number, and the portal renders the "never
// measured" em-dash it already has for that case.
//
// Payload capture across a retry: CaptureSink.RecordRequest ASSIGNS, so the
// captured request body is the one that actually ran. WriteResponse appends, but a
// rejected attempt never reaches it -- the status check precedes both
// RecordResponseHeaders and the response tee -- so only the rarer in-stream-error
// retry leaves the failed attempt's frames ahead of the served ones, which is a
// faithful record of what the gateway did.
func (c *OpenAICompatibleClient) CompleteStream(ctx context.Context, target routing.Target, req inference.Request, emit StreamEmit) error {
	// Guard (1): wantsLiveProgress's three-layer rule says yes (a persisted
	// verdict, else the shape clause) AND this route is not already known to
	// reject the parameters. An empty memo means "send them" (live_progress.go).
	liveProgress := wantsLiveProgress(target) && !c.liveProgress.rejects(target.RouteID)
	// Guard (3): flipped by the wrapper below on the first emit that RETURNED nil,
	// i.e. the first event the client may already have seen.
	emitted := false
	tracked := func(ev inference.StreamEvent) error {
		if err := emit(ev); err != nil {
			return err
		}
		emitted = true
		return nil
	}
	schemaRejected, err := c.completeStreamAttempt(ctx, target, req, liveProgress, tracked)
	if err == nil || !liveProgress || emitted || !schemaRejected {
		return err
	}
	// Deliberately NOT a loop: exactly one retry, bounded by construction rather
	// than by remembering to clear a flag. The second attempt carries none of the
	// advisory parameters, so whatever it reports is the upstream's real answer and
	// belongs to the client unchanged.
	c.liveProgress.recordRejection(target.RouteID)
	_, err = c.completeStreamAttempt(ctx, target, req, false, tracked)
	return err
}

// completeStreamAttempt performs ONE upstream streaming request and translates its
// SSE into emit calls. Its first result reports whether the attempt failed the way
// an upstream that cannot accept the live-progress parameters fails -- a 400/422
// status, or an in-stream error frame other than an agent router start failure.
// It is advice, not a verdict: CompleteStream acts on it only under its own three
// guards, so it can never affect a request that did not carry the parameters or
// that has already emitted.
//
// The context's stream-activity hook (WithStreamActivity), read once here, is
// called for every SSE comment line as the scanner reaches it. Comments produce
// no event, so the hook changes nothing about emit or the retry signal.
func (c *OpenAICompatibleClient) completeStreamAttempt(ctx context.Context, target routing.Target, req inference.Request, liveProgress bool, emit StreamEmit) (bool, error) {
	raw, err := streamRequestBody(target, req, liveProgress)
	if err != nil {
		return false, err
	}
	httpResp, retryable, err := c.startStreamRequest(ctx, target, raw)
	if err != nil {
		return retryable, err
	}
	defer httpResp.Body.Close()

	// Tool calls arrive incrementally across deltas (id/name in the first chunk,
	// arguments in fragments), keyed by index. Accumulate, then emit one
	// StreamEventToolCall per assembled call at the end (before Completed).
	st := &streamChunkState{toolAcc: map[int]*inference.ToolCall{}}
	// Tee the raw upstream SSE into the capture sink (bounded) as the scanner reads
	// it, so the translated upstream response is captured byte-for-byte. When not
	// capturing, ResponseWriter() is nil and the body is read directly.
	var streamReader io.Reader = httpResp.Body
	if rw := CaptureSinkFrom(ctx).ResponseWriter(); rw != nil {
		streamReader = io.TeeReader(httpResp.Body, rw)
	}
	activity := StreamActivityFrom(ctx)
	scanner := bufio.NewScanner(streamReader)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		data, ok := streamLineData(strings.TrimSpace(scanner.Text()), activity)
		if !ok {
			continue
		}
		if data == "[DONE]" {
			break
		}
		retryable, err := applyStreamChunk(data, st, emit)
		if err != nil {
			return retryable, err
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return false, ErrTimeout
		}
		return false, fmt.Errorf("%w: read stream: %v", ErrUnavailable, err)
	}
	if err := emitToolCalls(st, emit); err != nil {
		return false, err
	}
	return false, emit(inference.StreamEvent{Type: inference.StreamEventCompleted, Usage: st.usage, FinishReason: st.finishReason})
}

// streamLineData returns the trimmed payload of an SSE `data:` line and true, or
// "" and false for every other line. A comment line (one starting with ':', such
// as the agent router's `: keepalive` heartbeat) is reported to activity first
// when activity is non-nil; it carries no event either way.
func streamLineData(line string, activity func()) (string, bool) {
	if strings.HasPrefix(line, ":") {
		if activity != nil {
			activity()
		}
		return "", false
	}
	data, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(data), true
}

// startStreamRequest builds and sends completeStreamAttempt's upstream HTTP
// request, recording the request (and, on a 2xx status, the response headers)
// with the context's capture sink.
//
// Its second result mirrors completeStreamAttempt's own retry signal: true
// when the response status is in the schema-rejection class
// (SchemaRejectionStatus). A non-nil *http.Response is returned only on a 2xx
// status, and only then -- the caller owns closing its Body. On every other
// path (a request/transport error, or a non-2xx status), the response body is
// closed inline instead, before completeStreamAttempt ever sees it.
func (c *OpenAICompatibleClient) startStreamRequest(ctx context.Context, target routing.Target, raw []byte) (*http.Response, bool, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL(target.Endpoint, target.OpenAIPathPrefixOrDefault()+"/chat/completions"), bytes.NewReader(raw))
	if err != nil {
		return nil, false, fmt.Errorf("%w: create request: %v", ErrUnavailable, err)
	}
	httpReq.Header.Set(contentTypeHeader, jsonContentType)
	applyUpstreamAuth(ctx, httpReq)
	sink := CaptureSinkFrom(ctx)
	sink.RecordRequest(httpReq.Header, raw)
	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, false, ErrTimeout
		}
		return nil, false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		// Like Complete: an agent router's refusal keeps its code.
		statusErr := chatStatusError(target, httpResp)
		httpResp.Body.Close()
		return nil, SchemaRejectionStatus(httpResp.StatusCode), statusErr
	}
	sink.RecordResponseHeaders(httpResp.Header)
	return httpResp, false, nil
}

// emitToolCalls emits each of st's fully-assembled tool calls, in the order
// their index first appeared, before the terminal Completed event.
func emitToolCalls(st *streamChunkState, emit StreamEmit) error {
	for _, idx := range st.toolOrder {
		if err := emit(inference.StreamEvent{Type: inference.StreamEventToolCall, ToolCall: st.toolAcc[idx]}); err != nil {
			return err
		}
	}
	return nil
}

// streamChunkState accumulates completeStreamAttempt's per-chunk results
// across one scan of the upstream SSE body: the last usage frame seen, the
// last non-empty finish_reason (it arrives on the final content chunk, and is
// forwarded on the terminal Completed event so the Anthropic edge can map it
// to a stop_reason), and the incrementally assembled tool calls.
type streamChunkState struct {
	usage        *inference.Usage
	finishReason string
	toolAcc      map[int]*inference.ToolCall
	toolOrder    []int
}

// streamChunk is one decoded OpenAI-compatible chat-completions SSE chunk, a
// named type so applyStreamChunk's helpers below can share it.
type streamChunk struct {
	Choices []streamChunkChoice `json:"choices"`
	Usage   *streamChunkUsage   `json:"usage"`
	Timings *streamChunkTimings `json:"timings"`
	Error   *streamChunkError   `json:"error"`
}

type streamChunkChoice struct {
	Delta        streamChunkDelta `json:"delta"`
	FinishReason string           `json:"finish_reason"`
}

type streamChunkDelta struct {
	Content          string                `json:"content"`
	ReasoningContent string                `json:"reasoning_content"`
	Reasoning        string                `json:"reasoning"`
	ToolCalls        []streamChunkToolCall `json:"tool_calls"`
}

type streamChunkToolCall struct {
	Index    int                     `json:"index"`
	ID       string                  `json:"id"`
	Function streamChunkToolFunction `json:"function"`
}

type streamChunkToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type streamChunkUsage struct {
	PromptTokens        int                         `json:"prompt_tokens"`
	CompletionTokens    int                         `json:"completion_tokens"`
	TotalTokens         int                         `json:"total_tokens"`
	PromptTokensDetails streamChunkUsageCacheDetail `json:"prompt_tokens_details"`
}

type streamChunkUsageCacheDetail struct {
	CachedTokens int `json:"cached_tokens"`
}

type streamChunkTimings struct {
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
	PredictedN         int     `json:"predicted_n"`
	DraftN             int     `json:"draft_n"`
}

// streamChunkError is an in-stream error frame's `error` object. Code stays raw
// JSON: the agent router sends a string (runtime.*) while vLLM sends a number,
// and a string field would make json.Unmarshal fail on the latter, which drops
// the whole frame.
type streamChunkError struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

// routerStartFailureCodes are the agent router's error codes for an
// EnsureRunning failure: the model is not managed, or its child was refused, not
// admitted, failed to start or not started in time. The router sends them as an
// in-stream error frame once its heartbeat has committed a 200, and re-sending
// the request would repeat the EnsureRunning call, a second start of the child
// included.
// runtime.upstream_gone is deliberately absent: it is how the router reports the
// child's own non-2xx after that commit, a live-progress rejection included.
var routerStartFailureCodes = map[string]struct{}{
	"runtime.start_timeout":     {},
	"runtime.start_failed":      {},
	"runtime.admission_blocked": {},
	"runtime.not_permitted":     {},
	"runtime.model_not_managed": {},
}

// retryableErrorFrame reports whether an in-stream error frame belongs to the
// schema-rejection class (CompleteStream's guard 2). Every frame does, except one
// whose code is a JSON string in routerStartFailureCodes; an absent, null or
// non-string code is never in that set.
func retryableErrorFrame(e *streamChunkError) bool {
	var code string
	if json.Unmarshal(e.Code, &code) != nil {
		return true
	}
	_, startFailure := routerStartFailureCodes[code]
	return !startFailure
}

// applyStreamChunk decodes one SSE `data:` line's JSON payload and applies it
// to st, emitting any resulting stream events: decode -> compute progress ->
// terminal usage -> emit deltas -> accumulate tool calls (mergeChunkUsage,
// chunkProgress and applyChunkChoice below). The scanner loop and its guards
// stay in completeStreamAttempt, and the retry decision in CompleteStream.
//
// Its first result mirrors completeStreamAttempt's own: true when this chunk
// carried an in-stream error frame that retryableErrorFrame puts in the
// schema-rejection class (see CompleteStream's doc comment, guard 2). A non-nil
// error (whether from that frame or from a failed emit) must be returned by the
// caller immediately; a nil error means "continue scanning", regardless of the
// decode outcome.
func applyStreamChunk(data string, st *streamChunkState, emit StreamEmit) (bool, error) {
	var chunk streamChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false, nil
	}
	if chunk.Error != nil {
		// An in-stream error frame. Reported as retryable too, bar the agent
		// router's start failures (retryableErrorFrame): guard (3) means the client
		// has seen nothing yet, and some OpenAI-compatible proxies (LiteLLM,
		// OpenRouter -- reachable behind a llama_swap `peer`) surface a rejected body
		// as an error EVENT after a 200 rather than as a 400 status.
		return retryableErrorFrame(chunk.Error), fmt.Errorf("%w: upstream stream error: %s", ErrUnavailable, chunk.Error.Message)
	}
	mergeChunkUsage(st, chunk)
	progress := chunkProgress(chunk)
	if len(chunk.Choices) > 0 {
		if err := applyChunkChoice(chunk.Choices[0], progress, st, emit); err != nil {
			return false, err
		}
	}
	return false, nil
}

// mergeChunkUsage applies one decoded chunk's usage/timings fields (if
// present) onto st.usage. Each chunk that carries a usage object OVERWRITES
// st.usage wholesale (not a running merge like mergePassthroughUsage) --
// exactly what the original inline code did, since the OpenAI-compatible
// stream's usage object is already cumulative per chunk.
func mergeChunkUsage(st *streamChunkState, chunk streamChunk) {
	if chunk.Usage != nil {
		total := chunk.Usage.TotalTokens
		if total == 0 {
			total = chunk.Usage.PromptTokens + chunk.Usage.CompletionTokens
		}
		st.usage = &inference.Usage{
			InputTokens:  chunk.Usage.PromptTokens,
			OutputTokens: chunk.Usage.CompletionTokens,
			TotalTokens:  total,
			CachedTokens: chunk.Usage.PromptTokensDetails.CachedTokens,
		}
		if chunk.Timings != nil {
			st.usage.PromptPerSecond = chunk.Timings.PromptPerSecond
			st.usage.TokensPerSecond = chunk.Timings.PredictedPerSecond
			st.usage.DraftTokens = chunk.Timings.DraftN
		}
	}
}

// chunkProgress computes the running, upstream-reported progress for one
// chunk. Computed OUTSIDE the usage branch on purpose: llama.cpp attaches
// timings to partial chunks that carry no usage object, which is why this
// used to be dropped. Never derived here -- a chunk that reports no exact
// count produces no progress at all.
func chunkProgress(chunk streamChunk) *inference.StreamProgress {
	switch {
	case chunk.Timings != nil && (chunk.Timings.PredictedN > 0 || chunk.Timings.PredictedPerSecond > 0):
		return &inference.StreamProgress{
			OutputTokens:    chunk.Timings.PredictedN,
			TokensPerSecond: chunk.Timings.PredictedPerSecond,
		}
	case chunk.Usage != nil && chunk.Usage.CompletionTokens > 0:
		// vLLM's continuous usage: an exact running count, no rate.
		return &inference.StreamProgress{OutputTokens: chunk.Usage.CompletionTokens}
	}
	return nil
}

// applyChunkChoice handles chunk.Choices[0] for the (single-choice) streaming
// case: records the finish_reason, emits a text/reasoning delta event (if
// either is present, tagged with progress), and accumulates any tool-call
// fragments.
func applyChunkChoice(choice streamChunkChoice, progress *inference.StreamProgress, st *streamChunkState, emit StreamEmit) error {
	if fr := choice.FinishReason; fr != "" {
		st.finishReason = fr
	}
	d := choice.Delta
	reasoning := d.ReasoningContent
	if reasoning == "" {
		reasoning = d.Reasoning
	}
	if d.Content != "" || reasoning != "" {
		if err := emit(inference.StreamEvent{
			Type:      inference.StreamEventTextDelta,
			Text:      d.Content,
			Reasoning: reasoning,
			Progress:  progress,
		}); err != nil {
			return err
		}
	}
	for _, tc := range d.ToolCalls {
		accumulateToolCall(st, tc)
	}
	return nil
}

// accumulateToolCall folds one tool-call delta fragment (id/name in the first
// chunk, arguments in fragments) into st, keyed by index.
func accumulateToolCall(st *streamChunkState, tc streamChunkToolCall) {
	acc, ok := st.toolAcc[tc.Index]
	if !ok {
		acc = &inference.ToolCall{}
		st.toolAcc[tc.Index] = acc
		st.toolOrder = append(st.toolOrder, tc.Index)
	}
	if tc.ID != "" {
		acc.ID = tc.ID
	}
	if tc.Function.Name != "" {
		acc.Name = tc.Function.Name
	}
	// Bound accumulated arguments so a misbehaving upstream can't grow memory
	// without limit; real function arguments are far below this.
	if len(acc.Arguments) < maxToolArgumentsBytes {
		acc.Arguments += tc.Function.Arguments
	}
}

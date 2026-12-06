// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"strconv"
	"strings"
	"time"
)

const (
	msgStreamIdleTimeout = "stream idle timeout"
	msgProviderError     = "provider error"

	// Responses-API SSE event names emitted by more than one code path below.
	eventResponseOutputItemAdded = "response.output_item.added"
	eventResponseOutputItemDone  = "response.output_item.done"
)

// complete resolves the target, calls the provider, and writes the single JSON
// client body (success envelope via render, or apierror on failure). It serializes
// that body exactly once and hands the same bytes to the capture, so the capture
// is the true client response — never a re-serialization.
func (s *Server) complete(w http.ResponseWriter, r *http.Request, token auth.Token, req inference.Request, raw []byte, render func(provider.Response) any) {
	start := time.Now()
	id := nextRequestID()
	capturing := s.capturingEnabled(token)
	target, err := s.resolveTranslateTarget(r, &token, req)
	if err != nil {
		if writeVendorCostRefusal(w, token, req.APIFlavor, err) {
			return
		}
		slog.Warn("inference resolve failed", "path", r.URL.Path, "api_flavor", req.APIFlavor, "model", req.Model, "code", completionErrorCode(err), "status", completionHTTPStatus(err), "err", err)
		body := writeCompletionErrorCaptured(w, err)
		s.recordUsage(start, token, req, routing.Target{}, provider.Response{}, completionErrorCode(err), "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: completionHTTPStatus(err), ContentType: "application/json"}, id, buildCaptureInput(capturing, token.UserID, token.Secret, r, raw, w.Header(), body, completionHTTPStatus(err), req.APIFlavor), nil)
		return
	}
	s.completeOn(w, r, token, req, raw, render, completeAttempt{target: target, start: start, id: id})
}

// completeAttempt is one attempt of a buffered completion: the resolved target it
// calls, and its own start time and request id -- complete's, or a fresh pair for a
// vendor group's failover attempt (vendor_group_failover.go).
type completeAttempt struct {
	target routing.Target
	start  time.Time
	id     string
}

// completeOn is complete past its resolve: it calls the attempt's target, already
// resolved, and writes and records the answer.
func (s *Server) completeOn(w http.ResponseWriter, r *http.Request, token auth.Token, req inference.Request, raw []byte, render func(provider.Response) any, at completeAttempt) {
	target, start, id := at.target, at.start, at.id
	capturing := s.capturingEnabled(token)
	// Register the in-flight request now that routing has resolved the target
	// server, so the running-connections view can label it with the server name
	// (mirrors completeStream, which registers after Resolve). A resolve failure
	// above never reaches a server, so it is intentionally not tracked as active.
	s.Active.Add(ActiveRequest{ID: id, UserID: token.UserID, TokenID: token.ID, TokenName: token.Name, ServiceID: token.ServiceID, ServiceName: token.ServiceName, ServerName: s.serverName(target.ServerID), ServerID: target.ServerID, InstanceKey: target.InstanceKey, Model: req.Model, RequestedModel: req.RequestedModel, APIFlavor: req.APIFlavor, BillingUnit: billingUnitFor(req.APIFlavor), ReqPath: r.URL.Path, ProviderPath: upstreamPath(target, req.APIFlavor, endpointChat), ProviderModel: effectiveProviderModel(target, req.Model), SessionID: req.ClientSessionID, SessionSource: req.SessionSource, AgentID: req.AgentID, Stream: false, StartedAt: start})
	defer s.Active.Remove(id)
	providerReq := s.upstreamRequest(r.Context(), target, req)
	provCtx, sink := s.completeCaptureContext(r.Context(), capturing, target)
	resp, err := s.completeProvider(r.Context(), provCtx, target, providerReq)
	if err != nil && reselectsLostInstance(target, req, err) {
		// The instance is gone (see instance_reselect.go): nothing has been written
		// to the client and nothing recorded. The attempt leaves the instance first --
		// its active row removed, which frees its count on the instance and its server
		// and wakes a request parked for that server, so a re-resolve that parks does
		// not wait behind this attempt -- and the request starts over with the
		// instance excluded: re-resolved, registered on the instance it lands on, and
		// recorded once, as the attempt that answers. The once-rule keeps that second
		// run from being re-selected again.
		slog.Info("inference: the routed instance is gone; re-selecting once", "path", r.URL.Path, "model", req.Model, "server", s.serverName(target.ServerID), "instance", target.InstanceKey, "err", err)
		s.Active.Remove(id)
		s.complete(w, r, token, withLostInstance(req, target), raw, render)
		return
	}
	if limit, ok := groupLimitError(target, err); ok {
		// A group member answered a limit (vendor_group_failover.go): nothing has been
		// written to the client and nothing recorded. The request moves to the next
		// member as a fresh attempt, which answers and records in this one's place;
		// with no member left, this attempt's error is the answer below.
		if next, nextTarget, ok := s.vendorGroupFailover(r.Context(), &token, req, target, limit.Header, limit.RetryAfter, s.translateTargetResolver(r)); ok {
			s.Active.Remove(id)
			s.completeOn(w, r, token, next, raw, render, completeAttempt{target: nextTarget, start: time.Now(), id: nextRequestID()})
			return
		}
	}
	status := "success"
	errorCode := ""
	var body []byte
	if err != nil {
		status = "error"
		errorCode = completionErrorCode(err)
		slog.Error("inference failed", "path", r.URL.Path, "api_flavor", req.APIFlavor, "model", req.Model, "server", s.serverName(target.ServerID), "code", errorCode, "err", err)
		body = writeCompletionErrorCaptured(w, err)
	} else {
		slog.Debug("inference ok", "path", r.URL.Path, "api_flavor", req.APIFlavor, "model", req.Model, "server", s.serverName(target.ServerID), "output_tokens", resp.Usage.OutputTokens, "duration_ms", time.Since(start).Milliseconds())
		s.attachTranslatedLimitHeaders(r, token, target, req.APIFlavor, w.Header())
		body = writeJSONCaptured(w, http.StatusOK, render(resp))
	}
	ci := buildCaptureInput(capturing, token.UserID, token.Secret, r, raw, w.Header(), body, completionHTTPStatus(err), req.APIFlavor)
	attachTranslatedCapture(ci, sink)
	s.recordUsage(start, token, req, target, resp, errorCode, status, usageMeta{ReqPath: r.URL.Path, HTTPStatus: completionHTTPStatus(err), ContentType: "application/json"}, id, ci, sink.ResponseHeaders())
}

// completeCaptureContext is ctx with the capture sink a buffered completion threads
// to the provider, so it records the upstream response headers, and the resolved
// application's per-app upstream credential (fail-open). When capturing, the sink
// keeps the full translated request/response (bounded by captureMaxBytes). For a
// vendor-account target that is NOT capturing, a header-only sink (respCap 0, no
// body buffered) is still attached so the best-effort vendor rate-limit scrape can
// read the upstream headers off a normal (uncaptured) request. The sink is nil (none
// attached) for a non-vendor, non-capturing request.
func (s *Server) completeCaptureContext(ctx context.Context, capturing bool, target routing.Target) (context.Context, *provider.CaptureSink) {
	var sink *provider.CaptureSink
	switch {
	case capturing:
		sink = provider.NewCaptureSink(s.captureMaxBytes)
	case target.VendorAccountID != "":
		sink = provider.NewCaptureSink(0)
	}
	if sink != nil {
		ctx = provider.WithCaptureSink(ctx, sink)
	}
	return s.upstreamAuthCtx(ctx, target), sink
}

// completeProvider calls the provider for providerReq on target with provCtx. A head
// refused as not ready -- it stopped between the selection and the dispatch -- whose
// cluster formed again (judged on reqCtx) is asked once more; a second refusal is
// the answer, and so is the cluster's failure when it did not form (cluster_gate.go).
func (s *Server) completeProvider(reqCtx, provCtx context.Context, target routing.Target, providerReq inference.Request) (provider.Response, error) {
	resp, err := s.Provider.Complete(provCtx, target, providerReq)
	if err == nil {
		return resp, nil
	}
	retry, err := s.readyClusterHead(reqCtx, target, err)
	if retry {
		return s.Provider.Complete(provCtx, target, providerReq)
	}
	return resp, err
}

// groupLimitError is err as the vendor limit answer of a target that came from a
// vendor account group, the one case that fails over (vendor_group_failover.go).
func groupLimitError(target routing.Target, err error) (*provider.LimitError, bool) {
	var limit *provider.LimitError
	if target.VendorGroupID == "" || !errors.As(err, &limit) {
		return nil, false
	}
	return limit, true
}

// attachTranslatedLimitHeaders adds the client-facing limit headers to a translated
// answer of apiFlavor: on an Anthropic Messages answer #407's cached subscription
// windows, on a Responses answer the Codex windows last observed for the caller
// (unless the gateway's own limit takes over from 75 %), each followed by the
// principal's own limit standing. Other flavors get none.
func (s *Server) attachTranslatedLimitHeaders(r *http.Request, token auth.Token, target routing.Target, apiFlavor string, h http.Header) {
	switch apiFlavor {
	case inference.APIFlavorAnthropicMessages:
		s.attachTranslatedUsageLimits(r, token, target, h)
	case inference.APIFlavorOpenAIResponses:
		s.attachTranslatedCodexUsageLimits(r, token, target, h)
	}
}

// upstreamRequest is req as it is sent to target: the target's provider model in
// place of the client's, Anthropic prompt caching when the flag is on and the request
// is eligible, and the requested reasoning effort mapped onto the routed mapping's
// levels (applyReasoningPolicy). Only this upstream copy is touched; the
// client-facing req (echoed in the response and recorded in usage) is unchanged.
func (s *Server) upstreamRequest(ctx context.Context, target routing.Target, req inference.Request) inference.Request {
	providerReq := req
	if target.ProviderModel != "" {
		providerReq.Model = target.ProviderModel
	}
	s.applyAnthropicCachePolicy(ctx, target, &providerReq)
	s.applyReasoningPolicy(ctx, target, &providerReq)
	return providerReq
}

func (s *Server) completeStream(w http.ResponseWriter, r *http.Request, token auth.Token, req inference.Request, raw []byte) {
	id := nextRequestID()
	ss, ok := s.beginStream(w, r, token, req, raw, id, func(resp provider.Response) any {
		return compat.OpenAIChatResponse("chatcmpl_mock", req.Model, resp.Text, resp.ToolCalls, resp.Usage)
	})
	if !ok {
		return
	}
	defer ss.close()

	created := time.Now().Unix()
	writeChunk := func(delta map[string]any, finishReason any) error {
		choice := map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}
		payload, _ := json.Marshal(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   req.Model,
			"choices": []map[string]any{choice},
		})
		return ss.emit(fmt.Sprintf("data: %s\n\n", payload))
	}

	var usage inference.Usage
	var toolCalls []inference.ToolCall
	streamErr := ss.stream(func(ev inference.StreamEvent) error {
		switch ev.Type {
		case inference.StreamEventTextDelta:
			delta := map[string]any{}
			if ev.Text != "" {
				delta["content"] = ev.Text
			}
			if ev.Reasoning != "" {
				delta["reasoning_content"] = ev.Reasoning
			}
			if len(delta) == 0 {
				return nil
			}
			return writeChunk(delta, nil)
		case inference.StreamEventToolCall:
			// Buffer assembled tool calls; they are streamed as tool_calls delta
			// chunks after the text, before the terminal finish chunk.
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
			return nil
		case inference.StreamEventCompleted:
			if ev.Usage != nil {
				usage = *ev.Usage
			}
			return nil
		}
		return nil
	})

	status, errorCode, clientGone := ss.terminalStatus(streamErr)
	switch errorCode {
	case "":
		// Stream each assembled tool call as chat.completion.chunk tool_calls deltas
		// (an opening delta with id/name + empty args, then the full-arguments
		// delta — the canonical incremental shape that OpenAI SDK clients accumulate
		// by index), then a terminal chunk whose finish_reason reflects tool use.
		finish := "stop"
		for i, tc := range toolCalls {
			args := tc.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			callID := tc.ID
			if callID == "" {
				callID = fmt.Sprintf("call_%d", i)
			}
			_ = writeChunk(map[string]any{"tool_calls": []map[string]any{{
				"index": i, "id": callID, "type": "function",
				"function": map[string]any{"name": tc.Name, "arguments": ""},
			}}}, nil)
			_ = writeChunk(map[string]any{"tool_calls": []map[string]any{{
				"index":    i,
				"function": map[string]any{"arguments": args},
			}}}, nil)
		}
		if len(toolCalls) > 0 {
			finish = "tool_calls"
		}
		_ = writeChunk(map[string]any{}, finish)
		if req.IncludeUsage {
			usageObj := map[string]any{
				"prompt_tokens":     usage.InputTokens,
				"completion_tokens": usage.OutputTokens,
				"total_tokens":      usage.TotalTokens,
			}
			if usage.CachedTokens > 0 {
				usageObj["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CachedTokens}
			}
			usagePayload, _ := json.Marshal(map[string]any{
				"id":      id,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   req.Model,
				"choices": []any{},
				"usage":   usageObj,
			})
			_ = ss.emit(fmt.Sprintf("data: %s\n\n", usagePayload))
		}
		slog.Debug("inference stream ok", "path", r.URL.Path, "api_flavor", req.APIFlavor, "model", req.Model, "server", s.serverName(ss.target.ServerID), "output_tokens", usage.OutputTokens, "tool_calls", len(toolCalls), "duration_ms", time.Since(ss.start).Milliseconds())
	case errCodeStreamIdleTimeout:
		payload, _ := json.Marshal(apierror.Response(errorCode, msgStreamIdleTimeout, ""))
		_ = ss.emit(fmt.Sprintf("data: %s\n\n", payload))
	case errCodeClientDisconnected:
		// Client disconnected — the socket is gone, so write no frame.
	default:
		payload, _ := json.Marshal(apierror.Response(errorCode, msgProviderError, ""))
		_ = ss.emit(fmt.Sprintf("data: %s\n\n", payload))
	}
	if !clientGone {
		_ = ss.emit("data: [DONE]\n\n")
	}
	ss.finish(usage, status, errorCode)
}

// completeStreamResponses streams an OpenAI *Responses* API reply as Server-Sent
// Events. It mirrors completeStream's resolve/register/idle-watchdog/write-deadline
// machinery, but the upstream provider stays protocol-agnostic (it yields the same
// internal inference.StreamEvent text deltas) — the difference is purely at the
// edge: instead of chat.completion.chunk frames, this emits the Responses streaming
// event sequence (response.created -> output_item.added -> content_part.added ->
// output_text.delta* -> output_text.done -> content_part.done -> output_item.done ->
// response.completed) that clients such as Codex consume. Each event is a named SSE
// frame (`event: <type>` + `data: <json>`) carrying its own `type` and an
// incrementing `sequence_number`. A Responses stream ends with response.completed
// (or response.failed) and connection close — there is no chat-style `[DONE]`.
func (s *Server) completeStreamResponses(w http.ResponseWriter, r *http.Request, token auth.Token, req inference.Request, raw []byte) {
	id := nextRequestID()
	ss, ok := s.beginStream(w, r, token, req, raw, id, func(resp provider.Response) any {
		return compat.OpenAIResponsesResponse("resp_"+id, req.Model, resp.Text, resp.Reasoning, resp.ToolCalls, resp.Usage)
	})
	if !ok {
		return
	}
	defer ss.close()

	createdAt := time.Now().Unix()
	seq := 0
	emitEvent := func(eventType string, payload map[string]any) error {
		payload["type"] = eventType
		payload["sequence_number"] = seq
		seq++
		data, _ := json.Marshal(payload)
		return ss.emit(fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, data))
	}

	respID := "resp_" + id
	msgID := "msg_" + id
	// responseObject builds the `response` envelope embedded in response.created /
	// .in_progress / .completed / .failed; output and usage are filled only once known.
	responseObject := func(status string, output []any, usage *inference.Usage) map[string]any {
		obj := map[string]any{
			"id":         respID,
			"object":     "response",
			"created_at": createdAt,
			"status":     status,
			"model":      req.Model,
			"output":     output,
		}
		if usage != nil {
			obj["usage"] = map[string]any{
				"input_tokens":  usage.InputTokens,
				"output_tokens": usage.OutputTokens,
				"total_tokens":  usage.TotalTokens,
			}
		}
		return obj
	}
	messageItem := func(status string, content []any) map[string]any {
		return map[string]any{"id": msgID, "type": "message", "status": status, "role": "assistant", "content": content}
	}
	outputTextPart := func(text string) map[string]any {
		return map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	}
	// functionCallItem builds a Responses function_call output item. call_id is the
	// correlation key the client echoes back in the next function_call_output; the
	// item id is a distinct "fc_"-prefixed id; arguments is passed verbatim (the
	// caller uses "" for the added event and the full JSON string when done).
	functionCallItem := func(status string, tc inference.ToolCall, arguments string) map[string]any {
		callID := tc.ID
		if callID == "" {
			callID = "call_" + tc.Name
		}
		return map[string]any{
			"type":      "function_call",
			"id":        "fc_" + callID,
			"call_id":   callID,
			"name":      tc.Name,
			"arguments": arguments,
			"status":    status,
		}
	}

	reasoningID := "rs_" + id
	// reasoningItem builds a Responses `reasoning` output item, matching llama.cpp's
	// shape: id, empty summary, a reasoning_text content block (empty until known),
	// empty encrypted_content. Codex records it and replays it next turn.
	reasoningItem := func(text string) map[string]any {
		content := []any{}
		if text != "" {
			content = append(content, map[string]any{"type": "reasoning_text", "text": text})
		}
		return map[string]any{"id": reasoningID, "type": "reasoning", "summary": []any{}, "content": content, "encrypted_content": ""}
	}

	// Output items are assigned a contiguous output_index in emission order via
	// nextOut. The reasoning item (if any) opens first (index 0), then the message,
	// then function_calls — each LAZILY so a turn omits the items it doesn't produce
	// (a tool-only turn puts its function_call at index 0, matching the wire shape).
	nextOut := 0
	reasoningOpened := false
	reasoningIdx := 0
	openReasoning := func() {
		if reasoningOpened {
			return
		}
		reasoningOpened = true
		reasoningIdx = nextOut
		nextOut++
		_ = emitEvent(eventResponseOutputItemAdded, map[string]any{"output_index": reasoningIdx, "item": reasoningItem("")})
	}
	messageOpened := false
	msgIdx := 0
	openMessage := func() {
		if messageOpened {
			return
		}
		messageOpened = true
		msgIdx = nextOut
		nextOut++
		_ = emitEvent(eventResponseOutputItemAdded, map[string]any{"output_index": msgIdx, "item": messageItem("in_progress", []any{})})
		_ = emitEvent("response.content_part.added", map[string]any{"item_id": msgID, "output_index": msgIdx, "content_index": 0, "part": outputTextPart("")})
	}

	// Opening frames: the response is created + in_progress. The message item is
	// announced later, on demand (see openMessage).
	_ = emitEvent("response.created", map[string]any{"response": responseObject("in_progress", []any{}, nil)})
	_ = emitEvent("response.in_progress", map[string]any{"response": responseObject("in_progress", []any{}, nil)})

	var full strings.Builder
	var reasoningFull strings.Builder
	var usage inference.Usage
	var toolCalls []inference.ToolCall
	streamErr := ss.stream(func(ev inference.StreamEvent) error {
		switch ev.Type {
		case inference.StreamEventTextDelta:
			// Reasoning (the model's analysis channel) streams as its own Responses
			// `reasoning` item — emitted BEFORE the answer, matching llama.cpp — so
			// Codex records the chain-of-thought and replays it next turn.
			if ev.Reasoning != "" {
				openReasoning()
				reasoningFull.WriteString(ev.Reasoning)
				if err := emitEvent("response.reasoning_text.delta", map[string]any{"item_id": reasoningID, "output_index": reasoningIdx, "content_index": 0, "delta": ev.Reasoning}); err != nil {
					return err
				}
			}
			if ev.Text != "" {
				openMessage() // ensure the message item exists before its first delta
				full.WriteString(ev.Text)
				if err := emitEvent("response.output_text.delta", map[string]any{"item_id": msgID, "output_index": msgIdx, "content_index": 0, "delta": ev.Text}); err != nil {
					return err
				}
			}
			return nil
		case inference.StreamEventToolCall:
			// Buffer assembled tool calls; they are emitted as function_call items
			// after the message item closes (Codex reconstructs the call from the
			// output_item.done item).
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
			return nil
		case inference.StreamEventCompleted:
			if ev.Usage != nil {
				usage = *ev.Usage
			}
			return nil
		}
		return nil
	})

	status, errorCode, _ := ss.terminalStatus(streamErr)
	text := full.String()
	switch errorCode {
	case "":
		outputItems := []any{}
		// Close the reasoning item first (lowest index), when the model produced any.
		if reasoningOpened {
			rtext := reasoningFull.String()
			_ = emitEvent("response.reasoning_text.done", map[string]any{"item_id": reasoningID, "output_index": reasoningIdx, "content_index": 0, "text": rtext})
			reasoningDone := reasoningItem(rtext)
			_ = emitEvent(eventResponseOutputItemDone, map[string]any{"output_index": reasoningIdx, "item": reasoningDone})
			outputItems = append(outputItems, reasoningDone)
		}
		// Emit the message item when there was text, or when there are no tool calls
		// at all (a plain — possibly empty — text turn). A tool-only turn omits it so
		// the function_call takes the message's slot.
		if messageOpened || len(toolCalls) == 0 {
			openMessage() // no-op if already opened; opens an empty item for an empty answer
			_ = emitEvent("response.output_text.done", map[string]any{"item_id": msgID, "output_index": msgIdx, "content_index": 0, "text": text})
			_ = emitEvent("response.content_part.done", map[string]any{"item_id": msgID, "output_index": msgIdx, "content_index": 0, "part": outputTextPart(text)})
			completedItem := messageItem("completed", []any{outputTextPart(text)})
			_ = emitEvent(eventResponseOutputItemDone, map[string]any{"output_index": msgIdx, "item": completedItem})
			outputItems = append(outputItems, completedItem)
		}
		// Then each tool call as a function_call item. Codex reconstructs the call
		// from output_item.done; the arguments delta/done are emitted for other
		// Responses clients that accumulate them (added carries empty arguments).
		for _, tc := range toolCalls {
			outIdx := nextOut
			nextOut++
			args := tc.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			added := functionCallItem("in_progress", tc, "")
			itemID := added["id"]
			_ = emitEvent(eventResponseOutputItemAdded, map[string]any{"output_index": outIdx, "item": added})
			_ = emitEvent("response.function_call_arguments.delta", map[string]any{"item_id": itemID, "output_index": outIdx, "delta": args})
			_ = emitEvent("response.function_call_arguments.done", map[string]any{"item_id": itemID, "output_index": outIdx, "name": tc.Name, "arguments": args})
			doneItem := functionCallItem("completed", tc, args)
			_ = emitEvent(eventResponseOutputItemDone, map[string]any{"output_index": outIdx, "item": doneItem})
			outputItems = append(outputItems, doneItem)
		}
		_ = emitEvent("response.completed", map[string]any{"response": responseObject("completed", outputItems, &usage)})
		slog.Debug("inference stream ok", "path", r.URL.Path, "api_flavor", req.APIFlavor, "model", req.Model, "server", s.serverName(ss.target.ServerID), "output_tokens", usage.OutputTokens, "tool_calls", len(toolCalls), "duration_ms", time.Since(ss.start).Milliseconds())
	case errCodeStreamIdleTimeout:
		failed := responseObject("failed", []any{}, nil)
		failed["error"] = map[string]any{"code": errorCode, "message": msgStreamIdleTimeout}
		_ = emitEvent("response.failed", map[string]any{"response": failed})
	case errCodeClientDisconnected:
		// Client disconnected — the socket is gone, so write no frame.
	default:
		failed := responseObject("failed", []any{}, nil)
		failed["error"] = map[string]any{"code": errorCode, "message": msgProviderError}
		_ = emitEvent("response.failed", map[string]any{"response": failed})
	}
	ss.finish(usage, status, errorCode)
}

// completeStreamAnthropic streams an Anthropic Messages SSE response (the
// translate path — used when native passthrough is OFF and the upstream speaks
// only Chat Completions). It mirrors completeStreamResponses' resolve /
// active-registration / idle-watchdog / write-deadline / capture-tee machinery
// but emits the Anthropic event sequence: message_start → content_block_start /
// _delta / _stop (a text block, then a tool_use block per tool call via
// input_json_delta) → message_delta (stop_reason + cumulative usage) →
// message_stop. There is NO [DONE] sentinel (Anthropic ends on message_stop).
func (s *Server) completeStreamAnthropic(w http.ResponseWriter, r *http.Request, token auth.Token, req inference.Request, raw []byte) {
	id := nextRequestID()
	ss, ok := s.beginStream(w, r, token, req, raw, id, func(resp provider.Response) any {
		return compat.AnthropicMessageResponse("msg_"+id, req.Model, resp.Text, resp.Reasoning, resp.ToolCalls, resp.FinishReason, resp.Usage)
	})
	if !ok {
		return
	}
	defer ss.close()

	// emitEvent is the frame-shaping wrapper for the Anthropic wire format: it sets
	// the payload's `type` (Anthropic events carry a matching `type` in data, no
	// sequence_number) before handing the marshaled named-event frame to ss.emit.
	emitEvent := func(eventType string, payload map[string]any) error {
		payload["type"] = eventType
		data, _ := json.Marshal(payload)
		return ss.emit(fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, data))
	}

	msgID := "msg_" + id
	// message_start: the message envelope with empty content and an initial usage.
	// input_tokens isn't known until the stream completes (it arrives with the
	// completed event), so it is filled in the terminal message_delta instead.
	_ = emitEvent("message_start", map[string]any{
		"message": map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         req.Model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})

	// Content blocks are assigned a contiguous index in emission order via nextIndex.
	// A thinking block (if the model reasoned) opens first (index 0), then the text
	// block, then tool_use blocks — the Anthropic ordering rule. Each opens LAZILY so
	// a turn omits the blocks it doesn't produce (a tool-only turn puts its first
	// tool_use at index 0). Anthropic streams one block at a time, so the thinking
	// block must be fully STOPPED before the text block starts (see closeThinking).
	nextIndex := 0
	thinkingOpened := false
	thinkingClosed := false
	thinkingIdx := 0
	openThinking := func() {
		if thinkingOpened {
			return
		}
		thinkingOpened = true
		thinkingIdx = nextIndex
		nextIndex++
		_ = emitEvent("content_block_start", map[string]any{"index": thinkingIdx, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
	}
	closeThinking := func() {
		if !thinkingOpened || thinkingClosed {
			return
		}
		thinkingClosed = true
		// Anthropic thinking blocks carry a signature; on the translate path we mint
		// none, so emit an empty signature_delta before the stop (mirroring llama.cpp).
		_ = emitEvent("content_block_delta", map[string]any{"index": thinkingIdx, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
		_ = emitEvent("content_block_stop", map[string]any{"index": thinkingIdx})
	}
	textOpened := false
	textIdx := 0
	openText := func() {
		if textOpened {
			return
		}
		closeThinking() // a thinking block must be fully closed before the text block starts
		textOpened = true
		textIdx = nextIndex
		nextIndex++
		_ = emitEvent("content_block_start", map[string]any{"index": textIdx, "content_block": map[string]any{"type": "text", "text": ""}})
	}

	var usage inference.Usage
	var finishReason string
	var toolCalls []inference.ToolCall
	streamErr := ss.stream(func(ev inference.StreamEvent) error {
		switch ev.Type {
		case inference.StreamEventTextDelta:
			// Reasoning (the model's analysis channel) streams as a thinking block —
			// emitted BEFORE the answer, mirroring llama.cpp — so Claude Code records
			// the chain-of-thought and replays it next turn (which threads back as
			// reasoning_content). The assembled text/reasoning is never re-sent
			// (Anthropic reconstructs from the deltas), so neither is accumulated.
			if ev.Reasoning != "" {
				openThinking() // ensure the thinking block exists before its first delta
				if err := emitEvent("content_block_delta", map[string]any{"index": thinkingIdx, "delta": map[string]any{"type": "thinking_delta", "thinking": ev.Reasoning}}); err != nil {
					return err
				}
			}
			if ev.Text != "" {
				openText() // ensure the text block exists (closing any thinking block first)
				if err := emitEvent("content_block_delta", map[string]any{"index": textIdx, "delta": map[string]any{"type": "text_delta", "text": ev.Text}}); err != nil {
					return err
				}
			}
			return nil
		case inference.StreamEventToolCall:
			// Buffer assembled tool calls; they are emitted as tool_use content blocks
			// after the text block closes.
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
			return nil
		case inference.StreamEventCompleted:
			if ev.Usage != nil {
				usage = *ev.Usage
			}
			finishReason = ev.FinishReason
			return nil
		}
		return nil
	})

	status, errorCode, _ := ss.terminalStatus(streamErr)
	switch errorCode {
	case "":
		// Close any thinking block first (e.g. a reasoning-only turn that never
		// produced text closes it here); no-op once the text block already closed it.
		closeThinking()
		// Close the text block when it was opened, or when there are no tool calls at
		// all (a plain — possibly empty — text turn always carries a text block). A
		// tool-only turn omits it so the first tool_use takes the next free index.
		if textOpened || len(toolCalls) == 0 {
			openText() // no-op if already opened; opens an empty text block for an empty answer
			_ = emitEvent("content_block_stop", map[string]any{"index": textIdx})
		}
		// Each tool call as a tool_use content block: content_block_start carries the
		// id + name + empty input:{}, then a single input_json_delta with the complete
		// arguments JSON string (a lone fragment that is the whole JSON is valid), then
		// content_block_stop. Anthropic's stream parser accumulates partial_json into
		// the block's input object. Indices continue contiguously from nextIndex.
		for _, tc := range toolCalls {
			idx := nextIndex
			nextIndex++
			args := tc.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			_ = emitEvent("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{
				"type":  "tool_use",
				"id":    anthropicStreamToolUseID(tc),
				"name":  tc.Name,
				"input": map[string]any{},
			}})
			_ = emitEvent("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": args}})
			_ = emitEvent("content_block_stop", map[string]any{"index": idx})
		}
		// message_delta carries the final stop_reason (mapped from the upstream
		// finish_reason) and cumulative usage (input_tokens excludes cache reads, which
		// are reported separately in cache_read_input_tokens).
		usageOut := map[string]any{"input_tokens": compat.AnthropicInputTokens(usage), "output_tokens": usage.OutputTokens}
		if usage.CachedTokens > 0 {
			usageOut["cache_read_input_tokens"] = usage.CachedTokens
		}
		_ = emitEvent("message_delta", map[string]any{
			"delta": map[string]any{"stop_reason": compat.AnthropicStopReason(finishReason, len(toolCalls) > 0), "stop_sequence": nil},
			"usage": usageOut,
		})
		_ = emitEvent("message_stop", map[string]any{})
		slog.Debug("inference stream ok", "path", r.URL.Path, "api_flavor", req.APIFlavor, "model", req.Model, "server", s.serverName(ss.target.ServerID), "output_tokens", usage.OutputTokens, "tool_calls", len(toolCalls), "duration_ms", time.Since(ss.start).Milliseconds())
	case errCodeStreamIdleTimeout:
		_ = emitEvent("error", map[string]any{"error": map[string]any{"type": "api_error", "message": msgStreamIdleTimeout}})
	case errCodeClientDisconnected:
		// Client disconnected — the socket is gone, so write no frame.
	default:
		_ = emitEvent("error", map[string]any{"error": map[string]any{"type": "api_error", "message": msgProviderError}})
	}
	ss.finish(usage, status, errorCode)
}

// anthropicStreamToolUseID mirrors compat's tool_use id policy: use the upstream
// call id when present, else synthesize a "toolu_"-prefixed id from the name. The
// follow-up tool_result.tool_use_id must echo whatever id is emitted here.
func anthropicStreamToolUseID(tc inference.ToolCall) string {
	if strings.TrimSpace(tc.ID) != "" {
		return tc.ID
	}
	return "toolu_" + tc.Name
}

// usageMeta carries the per-request facts that only the HTTP call site knows
// about the response it actually wrote: the request path, the HTTP status, and
// the Content-Type on the wire. ContentType is passed rather than derived from
// req.Stream because some streaming call sites fall back to a JSON error body
// (e.g. a pre-stream resolve error), so req.Stream alone would misreport it.
type usageMeta struct {
	ReqPath     string
	HTTPStatus  int
	ContentType string
	// BillingUnit/BillingQuantity are the non-token billable measure for this
	// request, and they must come from ENDPOINT IDENTITY -- never from resp.
	// 7 of the 10 call sites pass a zero provider.Response, so a
	// response-derived unit would record a FAILED image request as ""
	// (token-metered with a zero measure), the exact lie the pair exists to
	// prevent. Left as the zero value by every token-metered call site, which is
	// what makes the pair a structural no-op for all existing traffic; see
	// usage.ValidateBillingXOR for the contract.
	BillingUnit     string
	BillingQuantity float64
	// Endpoint is the client endpoint this request arrived on. recordUsage reads
	// it for exactly one thing: the row's ProviderPath, which it recomputes from
	// the target and the request's FLAVOR rather than taking the path the relay
	// actually called -- and the flavor cannot tell endpoints that share it apart:
	// openai_images covers both /v1/images/generations and /v1/images/edits, and
	// openai_audio covers /v1/audio/speech, /v1/audio/transcriptions and
	// /v1/audio/transcriptions/details. So the images call sites and the audio ones
	// set it, and must: left at its zero value (endpointChat) a row records the
	// generations path for an edit and the speech path for a transcription. Every
	// other call site leaves it zero, which changes nothing for them --
	// upstreamPath ignores the endpoint for every flavor but those two.
	Endpoint sessionEndpoint
	// GenStart is when the first content delta of a TRANSLATE stream arrived (the
	// requestProgress first-token stamp); the zero time means "no generation
	// window" -- every non-stream call site, native passthrough, and a tool-only
	// stream that never produced a text/reasoning delta. recordUsage uses it
	// ONLY to derive a tokens/s for a vendor-account row whose provider reported
	// none (see the fallback there); it never reaches resp.Usage.
	GenStart time.Time
}

// opportunisticEWMAAlpha weights each live throughput sample against the running
// mapping average when the application opts into opportunistic metric updates.
const opportunisticEWMAAlpha = 0.2

// usageProviderModel is the provider model a usage row records: the model sent
// upstream, with the instance suffix stripped when the target addressed an
// instance k >= 1, so a replicable model's usage is one model in the analytics
// whichever of its instances served. Only the suffix the target's InstanceKey
// names is stripped, so a model whose own name contains a '#' is recorded as
// itself.
func usageProviderModel(target routing.Target, requested string) string {
	return routing.InstanceBase(effectiveProviderModel(target, requested), target.Instance())
}

// recordUsage persists the usage_events row for a completed request and runs the
// fire-and-forget epilogue (capture, opportunistic metrics, vendor usage scrape).
// upstreamHeaders are the UPSTREAM provider response headers when available (the
// native-passthrough path has resp.Header directly; the translate path reads them
// off the request's capture sink), nil on an error path that never reached an
// upstream. They are used ONLY for the best-effort vendor rate-limit scrape; a nil
// value or a non-vendor target simply skips it.
func (s *Server) recordUsage(start time.Time, token auth.Token, req inference.Request, target routing.Target, resp provider.Response, errorCode, status string, meta usageMeta, id string, capture *captureInput, upstreamHeaders http.Header) {
	// Gateway-wide accounting convention: the stored usage event splits the prompt
	// tokens into three DISJOINT buckets so they map cleanly onto Anthropic-style
	// read/write pricing — input_tokens = only FRESH (base) tokens, cached_tokens =
	// cache READ, cache_write_tokens = cache WRITE (creation). resp.Usage.InputTokens
	// is the OpenAI-canonical value that INCLUDES both cache subsets (that convention
	// is kept in provider/inference so the protocol-specific CLIENT responses stay
	// wire-correct — OpenAI prompt_tokens includes cached, Anthropic input_tokens
	// excludes it via compat.AnthropicInputTokens). The split happens HERE, at the
	// single accounting choke point, by subtracting both cache buckets. Only the
	// Anthropic format and OpenAI Decisions (input_tokens_details.cache_write_tokens)
	// carry a write count, so cache_write_tokens is 0 for the other
	// OpenAI/Responses/translate traffic. total_tokens stays the full total, so
	// input + cached + write + output == total.
	freshInputTokens := resp.Usage.InputTokens - resp.Usage.CachedTokens - resp.Usage.CacheWriteTokens
	if freshInputTokens < 0 {
		freshInputTokens = 0
	}
	// Best-effort: a Record failure is logged (in addition to whatever the store
	// itself logs internally, see setLastUsageError) but never faults the
	// already-served response, and never skips the unconditional Limiter.Record
	// below — this call inserting a usage_events row is fire-and-forget from the
	// HTTP response's perspective (the client already got its answer by the
	// time recordUsage runs).
	// Long-window reading (R4): every recorded row defaults to "unknown" (-1),
	// self-hosted and header-less vendor rows included, because a zero-value
	// Event would store 0%. This is the only place a usage.Event is built.
	window := vendorWindowReading{Pct: -1}
	if target.VendorAccountID != "" && upstreamHeaders != nil {
		if r, ok := parseVendorWindowReading(target.Provider, upstreamHeaders); ok {
			window = r
		}
	}
	event := usage.Event{
		VendorWindowPct:         window.Pct,
		VendorWindowResetAt:     window.ResetAt,
		VendorWindowMinutes:     window.Minutes,
		VendorWindowFamilyOther: window.FamilyOther,
		ID:                      id,
		UserID:                  token.UserID,
		TokenID:                 token.ID,
		SessionID:               req.ClientSessionID,
		SessionSource:           req.SessionSource,
		AgentID:                 req.AgentID,
		APIFlavor:               req.APIFlavor,
		Model:                   req.Model,
		RequestedModel:          req.RequestedModel,
		RouteID:                 target.RouteID,
		Provider:                target.Provider,
		Host:                    target.ServerID,
		AccountID:               target.VendorAccountID, // "" for the self-hosted path; the vendor account id otherwise
		VendorGroupID:           target.VendorGroupID,   // "" unless a vendor account group routed the request
		InputTokens:             freshInputTokens,
		OutputTokens:            resp.Usage.OutputTokens,
		TotalTokens:             resp.Usage.TotalTokens,
		CachedTokens:            resp.Usage.CachedTokens,
		CacheWriteTokens:        resp.Usage.CacheWriteTokens,
		PromptPerSecond:         resp.Usage.PromptPerSecond,
		TokensPerSecond:         resp.Usage.TokensPerSecond,
		HTTPStatus:              meta.HTTPStatus,
		ContentType:             meta.ContentType,
		ReqPath:                 meta.ReqPath,
		ProviderPath:            upstreamPath(target, req.APIFlavor, meta.Endpoint),
		ProviderModel:           usageProviderModel(target, req.Model),
		Stream:                  req.Stream,
		TokenName:               token.Name,
		ServerName:              s.serverName(target.ServerID),
		ServiceID:               token.ServiceID,
		ServiceName:             token.ServiceName,
		ProjectID:               token.ProjectID,
		ProjectName:             token.ProjectName,
		LatencyMS:               time.Since(start).Milliseconds(),
		Status:                  status,
		ErrorCode:               errorCode,
		CreatedAt:               time.Now().UTC(),
		BillingUnit:             meta.BillingUnit,
		BillingQuantity:         meta.BillingQuantity,
		// The emulated decision route's mark (#380): only the resolver sets it,
		// and only on the target of a decision request it emulates, so every row
		// of such a request -- success, upstream failure, or a refusal after the
		// resolve -- carries it, and no other row does.
		DecisionEmulated: target.DecisionEmulated,
	}
	// Vendor-account rows: no vendor provider reports timings, so
	// resp.Usage.TokensPerSecond is 0 and the Activity list rendered an em-dash
	// for the row (#182). Fill the STORED row (and only it) with output tokens over
	// the generation window -- first content delta to now -- floored exactly like
	// the chat run's own end-of-chat figure, so the two agree. Every guard is
	// load-bearing:
	//   - TokensPerSecond == 0: a provider-reported rate is a measurement and is
	//     never replaced by this estimate.
	//   - VendorAccountID != "": VENDOR targets only. A vendor row has NO provider
	//     rate at all (no vendor reports one), so the gateway substitutes its own.
	//     For a self-hosted target a 0 means the server withheld a rate it could
	//     have reported, and the gateway must NOT substitute its own estimate
	//     there: it is a different quantity from the server's own measurement.
	//   - BillingUnit == "": token-metered rows only (ValidateBillingXOR demands
	//     zero in every token column on an image/audio row).
	//   - OutputTokens > 0 and a stamped GenStart: a real window and a real count
	//     (tool-only turns and every non-stream call site leave GenStart zero).
	// resp.Usage is deliberately NOT touched: the opportunistic EWMA below reads
	// it, and a gateway-side estimate must never become a routing input.
	if event.TokensPerSecond == 0 && target.VendorAccountID != "" && meta.BillingUnit == "" &&
		event.OutputTokens > 0 && !meta.GenStart.IsZero() {
		event.TokensPerSecond = flooredRate(event.OutputTokens, event.CreatedAt.Sub(meta.GenStart))
	}
	// The XOR is an invariant of the row, not a suggestion. A violation means a
	// producer is wrong, so it is logged at Error and the row is written
	// UNMODIFIED: silently repairing the data would destroy the evidence, and
	// dropping the row would lose a request from billing entirely.
	if err := usage.ValidateBillingXOR(event); err != nil {
		slog.Error("usage billing contract violated", "id", id, "req_path", meta.ReqPath, "err", err)
	}
	if err := s.Usage.Record(event); err != nil {
		slog.Error("usage record failed", "id", id, "err", err)
	} else {
		s.recordClusterHosts(event, target)
	}
	// A recorded row means the activity views may be stale; signal subscribers.
	// Fire-and-forget and unconditional: a spurious signal only triggers a refetch
	// that finds nothing new, which is harmless.
	s.UsageEvents.Publish()
	// Best-effort vendor rate-limit scrape: for a vendor-account target, parse the
	// upstream response's rate-limit headers into the per-account usage snapshot. A
	// no-op for a non-vendor target, a nil header set, or a response carrying no
	// recognized headers; any failure is swallowed (never faults this request).
	s.scrapeVendorAccountUsage(target, upstreamHeaders)
	// Traffic-coupled usage pull: a served vendor request may start one background
	// pull of the account's usage (the portal decides: switch, interval, single-flight).
	// Served requests only: an error row is no sign the account is in use.
	if target.VendorAccountID != "" && status == "success" && s.Portal != nil {
		s.Portal.AutoRefreshVendorAccountUsage(target.VendorAccountID)
	}
	// Remember a subscription response's rate-limit windows for the caller so a later
	// /v1/messages answer from another provider can carry them (Claude Code clears
	// its usage display otherwise). Entitlement-gated; a no-op for other providers.
	s.observeRateLimitWindows(token, target, upstreamHeaders)
	// The Codex counterpart: an OpenAI vendor response's family windows, kept so a
	// later /v1/responses answer from another provider carries them (the Codex CLI
	// clears its usage display otherwise). Entitlement-gated; a no-op otherwise.
	s.observeCodexRateLimitWindows(token, target, upstreamHeaders)
	// Opt-in payload capture: capture is already nil unless the caller decided to
	// capture; capturingEnabled re-checks the FULL gate (global switch + opt-in +
	// store/cipher wiring) defensively — capturingEnabled (capture.go) is the single
	// place that logic lives, so this never drifts out of sync with it again.
	// Fire-and-forget (persistCapture logs+discards errors).
	if capture != nil && s.capturingEnabled(token) {
		capture.TranslatedRespHeaders = s.redactCapturedAccountHeaders(context.Background(), token, target, capture.TranslatedRespHeaders)
		s.persistCapture(id, capture)
	}
	// Opportunistic metric feedback: on a SUCCESSFUL real inference whose serving
	// application opted in, EWMA-update the mapping's throughput from this sample.
	// Best-effort (the store guards metrics_locked + skips non-positive samples);
	// a failure is Debug-logged, never propagated, never faults the served response.
	//
	// A gateway-measured prompt rate (PromptPerSecondGatewayMeasured, #426) is
	// analytics-only: it stays on the usage row above but is not a routing sample,
	// so the EWMA gets 0 for it, which the store treats as "no sample".
	promptSample := resp.Usage.PromptPerSecond
	if resp.Usage.PromptPerSecondGatewayMeasured {
		promptSample = 0
	}
	if status == "success" && target.OpportunisticMetrics && target.RouteID != "" &&
		(resp.Usage.TokensPerSecond > 0 || promptSample > 0) {
		if err := s.Routes.UpdateMappingOpportunisticMetrics(context.Background(), target.RouteID,
			resp.Usage.TokensPerSecond, promptSample, opportunisticEWMAAlpha, time.Now().UTC()); err != nil {
			slog.Debug("opportunistic metrics update failed", "mapping", target.RouteID, "err", err)
		}
	}
	// Speculation OBSERVED: this completion's own usage reported drafted tokens,
	// which is evidence that the endpoint serving this mapping runs speculative
	// decoding. Recorded as an informational capability row and nothing else --
	// no scorer term, no routing filter, no Target field (see
	// routing.CapabilitySpeculationObserved).
	//
	// The gate is DraftTokens > 0 and nothing more. It deliberately does NOT
	// borrow the opportunistic-metrics opt-in above: that flag governs whether
	// an application's traffic may move a mapping's metric NUMBERS, and a
	// capability is not such a number -- the argument lives on
	// routing.MappingStore.UpsertMappingCapabilities. Nor does it consult
	// status: a positive DraftTokens can only have been decoded off a real
	// upstream response, whatever the client-visible outcome. RouteID must be
	// non-empty because it IS the row's key -- the error call sites pass a zero
	// routing.Target, and a mapping id of "" identifies nothing to record.
	//
	// Zero is "no evidence", never "does not speculate" (see
	// inference.Usage.DraftTokens: the upstream emits the key only when it is
	// > 0), so this path has no negative branch at all: no code path writes a
	// "no" verdict for this capability, because there is no observation that
	// would justify one.
	if resp.Usage.DraftTokens > 0 && target.RouteID != "" && s.claimSpeculationObserved(target.RouteID) {
		s.writeSpeculationObserved(context.Background(), target.RouteID)
	}
	// Principal-limit accounting (design spec §6.2/§6.3), always LAST: bump the
	// in-memory aggregate cache for whichever principal (service or user --
	// never both, "kein Stacking", see principalFor) this request's token
	// resolves to, so a dense run of requests from the same principal sees an
	// updated aggregate immediately without waiting on the cache TTL or a fresh
	// store read. Runs UNCONDITIONALLY -- for BOTH a successful response and a
	// resolve/provider error -- mirroring the s.Usage.Record call above: every
	// recordUsage call inserts exactly one usage_events row for this principal
	// regardless of outcome, and UsageAggregateSince's request/token sums are
	// plain COUNT/SUM over that table with no status filter, so Record's
	// population must match it exactly.
	//
	// Cost is passed as 0 here -- not an omission, but the exact value a fresh
	// UsageAggregateSince read would return right now: the usage_events row this
	// call just inserted always has energy_wh == 0 at this instant, because
	// energy is priced ASYNCHRONOUSLY afterwards by the energy reconciler
	// (energy_reconciler.go, after its settle delay), and UsageAggregateSince's
	// cost is derived entirely from summed energy_wh weighted by price-per-kWh
	// (see SQLStore.UsageAggregateSince). Once the reconciler prices the row,
	// the aggregate cache's TTL (or the next calendar-period rollover)
	// transparently reloads the correctly-priced cost from the store on this
	// principal's next Admit -- Record's only job is to keep pace with a dense
	// burst of requests between those reloads, never to be cost's source of
	// truth.
	if p, ok := principalFor(token); ok {
		s.Limiter.Record(p, int64(resp.Usage.TotalTokens), 0)
	}
}

// completedClusterHeadSource answers, for a request that completed, whether
// its mapping is a cluster head (and the head's spec id) without reading the
// store for a mapping routing already looked up, and the energy reconciler
// the same question through the spec cache; satisfied by the instance source.
type completedClusterHeadSource interface {
	knownClusterHead(ctx context.Context, serverID, mappingID string) (string, bool)
	// specIsClusterHead reports whether mappingID's spec is a cluster head,
	// from the spec cache; known is false when no spec could be read.
	specIsClusterHead(ctx context.Context, mappingID string) (head, known bool)
}

// clusterHostsTimeout bounds recordClusterHosts' store work; it runs on the
// completed request's goroutine.
const clusterHostsTimeout = 5 * time.Second

// recordClusterHosts lists, for a request a llama.cpp RPC cluster head served,
// the head's server and every member server the head held when the request
// completed (its open session records at ev.CreatedAt), so the energy
// reconciler prices each host's part and every member host's overlap reads
// see the request. The list is fixed here, at completion, so whichever of a
// member host's requests is priced first, all of them see the same set.
// Sessions and ev.CreatedAt are both the gateway's own clock. A request on
// any other mapping lists nothing. Best-effort: a failure is logged and the
// request is then priced on its head's host alone.
func (s *Server) recordClusterHosts(ev usage.Event, target routing.Target) {
	if s.clusterHeads == nil || s.Routes == nil || target.RouteID == "" || target.ServerID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), clusterHostsTimeout)
	defer cancel()
	head, ok := s.clusterHeads.knownClusterHead(ctx, target.ServerID, target.RouteID)
	if !ok {
		return
	}
	// A head serves as instance 0 (target.Instance() is 0 for every head),
	// the instance its sessions are recorded under.
	sessions, err := s.Routes.RPCSessionsAt(ctx, head, clusterHeadInstance, ev.CreatedAt)
	if err != nil {
		slog.Warn("usage: listing a cluster request's members failed; its energy is priced on the head's host alone", "id", ev.ID, "head_spec_id", head, "err", err)
		return
	}
	hosts := []usage.EventHost{{EventID: ev.ID, ServerID: target.ServerID, Role: usage.EventHostRoleHead, CreatedAt: ev.CreatedAt}}
	listed := map[string]bool{target.ServerID: true}
	for _, sess := range sessions {
		if listed[sess.MemberServerID] {
			continue
		}
		listed[sess.MemberServerID] = true
		hosts = append(hosts, usage.EventHost{EventID: ev.ID, ServerID: sess.MemberServerID, Role: usage.EventHostRoleMember, CreatedAt: ev.CreatedAt})
	}
	if len(hosts) == 1 {
		return
	}
	if err := s.Usage.RecordEventHosts(ctx, hosts); err != nil {
		slog.Warn("usage: recording a cluster request's hosts failed; its energy is priced on the head's host alone", "id", ev.ID, "head_spec_id", head, "err", err)
	}
}

// claimSpeculationObserved answers "is this the FIRST completion in this
// process to see drafted tokens from mappingID?" and, when it is, CLAIMS the
// id in the same critical section so no later completion -- and no concurrent
// sibling of this one -- asks again.
//
// This is the whole reason the write is not the naive shape. The rank rule
// (routing.WritableCapabilityRows) would already drop a redundant write, but
// asking it requires READING the mapping's stored rows, so a writer that
// consulted only the rank rule would issue one query per completion, forever,
// on every speculating mapping in the fleet. Claiming in memory first means a
// recorded mapping costs one map lookup, and -- because the caller gates on
// DraftTokens > 0 before reaching here -- a mapping that never speculates is
// never touched at all.
//
// The claim is taken BEFORE the store round trip and is never released, not
// even when that round trip fails: the bound is at most one write attempt per
// mapping per process lifetime, and releasing on failure would turn a
// persistently failing store into exactly the per-request query this design
// exists to avoid. The cost of that choice is one lost observation until the
// next restart, which is the right way round -- the verdict is information,
// its absence is the model's native "unknown" (routing.CapabilityRow), and the
// very next completion this process relays after a restart re-observes it.
func (s *Server) claimSpeculationObserved(mappingID string) bool {
	s.speculationSeenMu.Lock()
	defer s.speculationSeenMu.Unlock()
	if _, claimed := s.speculationSeen[mappingID]; claimed {
		return false
	}
	if s.speculationSeen == nil {
		s.speculationSeen = make(map[string]struct{})
	}
	s.speculationSeen[mappingID] = struct{}{}
	return true
}

// writeSpeculationObserved records the observation on mappingID: one
// routing.CapabilitySpeculationObserved row, verdict CapabilityYes, sourced
// CapabilitySourceLlamaCppTimings and stamped now. Called only on a claimed
// first sighting (claimSpeculationObserved above), so this is the one store
// round trip that mapping ever costs in this process.
//
// It reads the mapping's current rows and asks routing.WritableCapabilityRows
// which of them it may write, like every other capability writer (the
// app-health probe pass, the telemetry write-back, the vision benchmark),
// rather than writing blind: this source ranks 1, so an operator's manual
// verdict (3) or the vision benchmark's (2) must survive it, and a read
// failure therefore writes NOTHING -- writing blind would be exactly the
// overwrite the rank rule forbids.
//
// Best-effort throughout, following the opportunistic-metrics update it sits
// beside: a failure is Debug-logged and the function returns. The completion
// has already been delivered to the client by the time recordUsage runs, and
// the row is information rather than part of the answer.
func (s *Server) writeSpeculationObserved(ctx context.Context, mappingID string) {
	reported := []routing.CapabilityRow{{
		Capability: routing.CapabilitySpeculationObserved,
		Verdict:    routing.CapabilityYes,
		Source:     routing.CapabilitySourceLlamaCppTimings,
		CheckedAt:  time.Now().UTC(),
	}}
	stored, err := s.Routes.MappingCapabilities(ctx, mappingID)
	if err != nil {
		slog.Debug("speculation verdict: capability read failed", "mapping", mappingID, "err", err)
		return
	}
	rows := routing.WritableCapabilityRows(reported, routing.CapabilityRowsByName(stored))
	if len(rows) == 0 {
		// Debug, and the level is the argument: being outranked here is the
		// NORMAL outcome the moment an operator has answered (manual, rank
		// 3) or the vision benchmark measured (rank 2), so a Warn would cry
		// wolf on a correctly configured fleet -- this is not a REJECTION of
		// a producer's input, which is what this repo reserves Warn for.
		//
		// It is logged at all because of the one way this writer differs
		// from every sibling that returns silently here (agent_ingest.go's
		// write-back, app_health.go's probe pass): they re-run on a cadence,
		// so a drop leaves the next tick's record and the state is
		// re-derivable. This one holds its claim for the process's lifetime,
		// so the drop happens ONCE and is never revisited -- without this
		// line an operator asking why the chip never appeared for a mapping
		// that demonstrably speculates has nothing to read at any level.
		slog.Debug("speculation verdict: no writable row, dropping the observation",
			"mapping", mappingID, "capability", routing.CapabilitySpeculationObserved)
		return // already on file at this rank, or outranked by an operator / a measurement
	}
	if err := s.Routes.UpsertMappingCapabilities(ctx, mappingID, rows); err != nil {
		slog.Debug("speculation verdict: capability write failed", "mapping", mappingID, "err", err)
	}
}

func completionErrorResponse(err error) apierror.Body {
	code := completionErrorCode(err)
	message := "provider unavailable"
	if errors.Is(err, routing.ErrNoModelRoute) {
		message = "no route for requested model"
	}
	if errors.Is(err, routing.ErrNoHealthyHost) {
		message = "no healthy host for requested model"
	}
	if errors.Is(err, routing.ErrVoiceUnavailable) {
		message = "no usable server offers the requested voice right now"
	}
	if errors.Is(err, routing.ErrNoRealtimeCandidate) {
		message = voiceNoRealtimeMessage
	}
	if errors.Is(err, routing.ErrAdmissionQueueTimeout) {
		message = "capacity queue timed out"
	}
	if errors.Is(err, routing.ErrAdmissionQueueFull) {
		message = "capacity queue full — server overloaded"
	}
	if errors.Is(err, routing.ErrServerOverrideServerUnavailable) {
		message = "the server-override target is disabled or unreachable"
	}
	if errors.Is(err, routing.ErrServerOverrideModelUnavailable) {
		message = "the server-override target does not offer the requested model"
	}
	if errors.Is(err, routing.ErrModelNotCapable) {
		message = "the requested model is not capable of this endpoint"
	}
	if ce, ok := clusterUnavailable(err); ok {
		message = clusterUnavailableMessage(ce)
	}
	if code, ok := clusterRouterRefusal(err); ok {
		message = clusterRefusalMessages[code]
	}
	if errors.Is(err, errImageEditUnavailable) {
		message = "image edit is not available on this model's server: its agent has not declared the " + multipartProxyFeature + " feature. The agent is older than 0.9.0, or it has not reported to the gateway since the gateway restarted or the agent was upgraded; update the agent, or retry once it has reported"
	}
	if errors.Is(err, errImageEditTooLarge) {
		message = fmt.Sprintf("the image edit is too large for this model's server: its request limit is %d MiB, counted after the mask and model are prepared", agentRouterMaxBodyBytes>>20)
	}
	if errors.Is(err, errTranscriptionUnavailable) {
		message = "transcription is not available on this model's server: its agent has not declared the " + multipartProxyFeature + " feature. The agent is older than 0.9.0, or it has not reported to the gateway since the gateway restarted or the agent was upgraded; update the agent, or retry once it has reported"
	}
	if errors.Is(err, errTranscriptionTooLarge) {
		message = fmt.Sprintf("the transcription is too large for this model's server: its request limit is %d MiB, counted after the model name is prepared", agentRouterMaxBodyBytes>>20)
	}
	if errors.Is(err, errMediaURLUnsupported) {
		message = "image_url.url must be an inline data: URL; this model server cannot read a server-side path or fetch a URL"
	}
	if errors.Is(err, errMediaPathUnsupported) {
		message = "image_url.url must be a data:, http:// or https:// URL; this model server would read any other reference from its own host"
	}
	if errors.Is(err, errTranscriptionLiveBusy) {
		message = "a live transcription session is already active for this model; retry once it ends"
	}
	if vcl, ok := asVendorCostLimit(err); ok {
		message = vcl.Message()
	}
	return apierror.Response(code, message, "")
}

// writeCompletionErrorCaptured writes the apierror body and returns the exact
// bytes written, for the capture pipeline.
func writeCompletionErrorCaptured(w http.ResponseWriter, err error) []byte {
	return writeJSONCaptured(w, completionHTTPStatus(err), completionErrorResponse(err))
}

// completionHTTPStatus maps a completion error to the HTTP status that was
// (or would be) written for it. Centralizing this lets recordUsage report an
// accurate http_status without duplicating writeCompletionErrorCaptured's mapping.
func completionHTTPStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if errors.Is(err, routing.ErrAdmissionQueueTimeout) || errors.Is(err, routing.ErrAdmissionQueueFull) {
		return http.StatusServiceUnavailable
	}
	// A vendor cost limit refusal (VendorCostLimitError): 429, like the principal
	// limits. The inference paths answer it with writeVendorCostRefusal; this case
	// keeps any other path that writes a resolve error generically consistent.
	if _, ok := asVendorCostLimit(err); ok {
		return http.StatusTooManyRequests
	}
	if errors.Is(err, routing.ErrServerOverrideModelUnavailable) {
		return http.StatusNotFound
	}
	if errors.Is(err, routing.ErrServerOverrideServerUnavailable) {
		return http.StatusBadGateway
	}
	// A voice turn's model measured too slow for real time (routing.ErrNoRealtimeCandidate):
	// the 409 the ticket mint answers it with, since a retry does not make the model faster.
	if errors.Is(err, routing.ErrNoRealtimeCandidate) {
		return http.StatusConflict
	}
	// ErrModelNotCapable, ErrNoModelRoute and ErrNoHealthyHost had no cases here
	// and all three fell through to 502, which made a routing refusal
	// indistinguishable from an upstream outage. A capability gate that refuses
	// legibly on one branch and illegibly on another is not a legible gate, so
	// all three are mapped in the same change.
	if errors.Is(err, routing.ErrModelNotCapable) || errors.Is(err, routing.ErrNoModelRoute) {
		return http.StatusNotFound
	}
	// An edit whose agent target cannot take one (errImageEditUnavailable): 404
	// like the capability refusal it is a sibling of -- this model cannot be
	// edited THERE -- and, like it, a 4xx the OpenAI SDKs do not retry (they retry
	// 408/409/429 and every 5xx), which a refusal that only a different agent
	// build can change must not trigger.
	if errors.Is(err, errImageEditUnavailable) {
		return http.StatusNotFound
	}
	// An edit whose prepared body is past the agent's own request limit
	// (errImageEditTooLarge): the same 413 the client's own oversized body gets.
	if errors.Is(err, errImageEditTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	// A transcription's agent target cannot take one (errTranscriptionUnavailable):
	// 404 for the reasons the image edit's twin gives, and a transcription whose
	// prepared body is past the agent's own request limit (errTranscriptionTooLarge)
	// is the same 413 the client's own oversized body gets.
	if errors.Is(err, errTranscriptionUnavailable) {
		return http.StatusNotFound
	}
	if errors.Is(err, errTranscriptionTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	// An image reference an sglang_omni target cannot take safely (errMediaURLUnsupported).
	if errors.Is(err, errMediaURLUnsupported) {
		return http.StatusBadRequest
	}
	// A transcription refused because a live session holds its instance's one slot
	// (errTranscriptionLiveBusy): the same transient 503 the live bearer path's busy
	// reject uses -- a retry, once the live session ends, is what cures it.
	if errors.Is(err, errTranscriptionLiveBusy) {
		return http.StatusServiceUnavailable
	}
	// ErrVoiceUnavailable is ErrNoHealthyHost's narrower twin (the servers that offer
	// the requested voice are all down or busy), so it is the same 503: a retry, or
	// the voice's servers coming back, is what cures it.
	if errors.Is(err, routing.ErrNoHealthyHost) || errors.Is(err, routing.ErrVoiceUnavailable) {
		return http.StatusServiceUnavailable
	}
	// The model's only servers are cluster heads that cannot serve now
	// (routing.ClusterUnavailableError): a 503 like no_healthy_host, whose more
	// specific twin it is -- a cooldown ending, or the cluster's configuration
	// being fixed, is what cures it.
	if _, ok := clusterUnavailable(err); ok {
		return http.StatusServiceUnavailable
	}
	if _, ok := clusterRouterRefusal(err); ok {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// clusterUnavailable returns the routing.ClusterUnavailableError err carries.
func clusterUnavailable(err error) (*routing.ClusterUnavailableError, bool) {
	var ce *routing.ClusterUnavailableError
	ok := errors.As(err, &ce)
	return ce, ok
}

// clusterUnavailableMessage words a routing.ClusterUnavailableError: what
// the cluster's code means, and the recorded failure's cause with where it
// happened (the member's position, or the head), when the error names one.
// The code stays the stable one; a lost member only changes the wording.
func clusterUnavailableMessage(ce *routing.ClusterUnavailableError) string {
	msg := "the model's llama.cpp RPC cluster cannot be started right now"
	switch {
	case ce.Code == codeClusterStartFailed && ce.Cause == codeClusterMemberLost:
		msg = "the model's llama.cpp RPC cluster lost a member and was stopped; it is cooling down, retry shortly"
	case ce.Code == codeClusterStartFailed:
		msg = "the model's llama.cpp RPC cluster failed to start and is cooling down; retry shortly"
	case ce.Code == codeClusterMemberUnused:
		msg = "the model's llama.cpp RPC cluster started, but a member never joined it; retry shortly"
	}
	if ce.Cause == "" || ce.Cause == ce.Code {
		return msg
	}
	where := ""
	switch {
	case ce.Position != nil:
		where = " at member " + strconv.Itoa(*ce.Position)
	case ce.AtHead:
		where = " at the head"
	}
	return msg + " (cause: " + ce.Cause + where + ")"
}

// clusterRefusalMessages words the agent's refusals of a cluster head that a
// request reached (clusterRouterRefusal).
var clusterRefusalMessages = map[string]string{
	codeClusterNotReady:          "the model's llama.cpp RPC cluster is not formed yet; retry shortly",
	codeClusterMemberUnreachable: "a member of the model's llama.cpp RPC cluster is unreachable; retry shortly",
}

// clusterRouterRefusal reports whether err is the agent's refusal of a cluster
// head a request reached -- runtime.cluster_not_ready (the head has not formed:
// the request reached it in a race with a stop, through a relay that does not
// retry, or through a server override, which the cluster gate does not judge)
// or runtime.cluster_member_unreachable -- and its code. Such a refusal is
// answered 503 with the agent's code, as the gate's own exclusion is, rather
// than as an upstream failure: a retry once the cluster formed cures it.
func clusterRouterRefusal(err error) (string, bool) {
	var re *provider.RouterError
	if !errors.As(err, &re) {
		return "", false
	}
	_, ok := clusterRefusalMessages[re.Code]
	return re.Code, ok
}

func completionErrorCode(err error) string {
	if ce, ok := clusterUnavailable(err); ok {
		return ce.Code
	}
	if code, ok := clusterRouterRefusal(err); ok {
		return code
	}
	if _, ok := asVendorCostLimit(err); ok {
		return codeLimitVendorCostExceeded
	}
	switch {
	case errors.Is(err, routing.ErrModelNotCapable):
		return routing.ErrModelNotCapable.Error()
	case errors.Is(err, routing.ErrNoModelRoute):
		return routing.ErrNoModelRoute.Error()
	case errors.Is(err, errImageEditUnavailable):
		return codeImageEditUnavailable
	case errors.Is(err, errImageEditTooLarge):
		return codeRequestBodyTooLarge
	case errors.Is(err, errTranscriptionUnavailable):
		return codeTranscriptionUnavailable
	case errors.Is(err, errTranscriptionTooLarge):
		return codeRequestBodyTooLarge
	case errors.Is(err, errMediaURLUnsupported):
		return codeMediaURLUnsupported
	case errors.Is(err, errTranscriptionLiveBusy):
		return liveBearerBusyCode
	case errors.Is(err, routing.ErrNoHealthyHost):
		return routing.ErrNoHealthyHost.Error()
	case errors.Is(err, routing.ErrVoiceUnavailable):
		return routing.ErrVoiceUnavailable.Error()
	case errors.Is(err, routing.ErrNoRealtimeCandidate):
		return voiceChatNoRealtimeModel
	case errors.Is(err, routing.ErrAdmissionQueueTimeout):
		return routing.ErrAdmissionQueueTimeout.Error()
	case errors.Is(err, routing.ErrAdmissionQueueFull):
		return routing.ErrAdmissionQueueFull.Error()
	case errors.Is(err, routing.ErrServerOverrideServerUnavailable):
		return "server_override.server_unavailable"
	case errors.Is(err, routing.ErrServerOverrideModelUnavailable):
		return "server_override.model_unavailable"
	case errors.Is(err, provider.ErrTimeout):
		return provider.ErrTimeout.Error()
	case errors.Is(err, provider.ErrInvalidResponse):
		return provider.ErrInvalidResponse.Error()
	default:
		return provider.ErrUnavailable.Error()
	}
}

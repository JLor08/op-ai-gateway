// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strings"
)

// codeMessagesInvalidOutputConfig is the stable error code (AGENTS.md: dotted
// lowercase noun.reason; the code string is the wire contract) of the 400 a
// native passthrough request earns when its reasoning effort fields cannot be
// read without guessing. One code for all three causes; the message says which.
const codeMessagesInvalidOutputConfig = "messages.invalid_output_config"

// The JSON keys of the effort rewrite, named once.
const (
	outputConfigKey       = "output_config"
	outputConfigEffortKey = "effort"
	responsesReasoningKey = "reasoning"
	thinkingKey           = "thinking"
	chatTemplateKwargsKey = "chat_template_kwargs"
	reasoningEffortKey    = "reasoning_effort"
	enableThinkingKey     = "enable_thinking"
)

// The three ways the effort rewrite can find the client's body unusable. Each
// is an invalid REQUEST, not a gateway fault, and each is a refusal to guess:
// the alternative to rejecting is picking one of two values the client sent,
// or discarding one. The error text is the client-facing message, so it names
// fields and never values.
var (
	errOutputConfigEffortNotString = errors.New("output_config.effort must be a string")
	errChatTemplateKwargsNotObject = errors.New("chat_template_kwargs must be an object when a reasoning effort is set")
	errReasoningEffortConflict     = errors.New("the reasoning effort fields conflict (output_config.effort, reasoning.effort, reasoning_effort, chat_template_kwargs.reasoning_effort); send one of them or make them equal")
)

// wantsChatTemplateEffort reports whether a native passthrough relay to this
// target gets the effort rewrite: the target reads chat_template_kwargs
// (llama.cpp, vLLM, llama-swap, direct or agent-managed; see
// targetUsesChatTemplateKwargs). Every API flavor of a covered target goes
// through it, and the token plays no part. A target it refuses never has its
// body inspected, so a body carrying malformed effort fields is forwarded to
// it exactly as before.
//
// The JSON content-type condition is the caller's, next to the other edits:
// it is a property of the relay, not of the target.
func wantsChatTemplateEffort(target routing.Target) bool {
	return targetUsesChatTemplateKwargs(target)
}

// rewriteNativeReasoningEffort turns the reasoning effort a native passthrough
// client asked for into what a chat-template backend is sent, the same rule
// the translate path applies (applyReasoningPolicy): the requested level is
// mapped onto the routed mapping's levels (routing.MapReasoningLevel) and
// delivered only as chat_template_kwargs.
//
// The requested level is read from the client's own fields:
//
//   - Responses `reasoning.effort`, Anthropic `output_config.effort`, the
//     top-level `reasoning_effort` and a client
//     `chat_template_kwargs.reasoning_effort`. Each is a trimmed string;
//     absent, null or blank is no value. Two fields that both carry a value
//     must agree after normalisation (routing.NormalizeReasoningLevel, so
//     "none" equals "off"; an unknown name compares case-insensitively), else
//     errReasoningEffortConflict. A non-string output_config.effort is
//     errOutputConfigEffortNotString; a non-string value in one of the other
//     three is no level, conflicts with any other value, and is removed.
//   - Anthropic `thinking: {"type":"disabled"}` reads as "off", but only when
//     none of the fields above carries a value -- output_config.effort wins,
//     as on the translate path.
//
// Once something is requested, every one of the four effort fields is removed
// (an output_config / reasoning / chat_template_kwargs object keeps its other
// keys and is dropped when it becomes empty), and only the mapped result is
// written:
//
//   - a level: chat_template_kwargs.reasoning_effort=<level>;
//   - off: chat_template_kwargs.enable_thinking=false, and no reasoning_effort
//     anywhere in the body;
//   - no setting, no levels, or a request that is no known level: nothing, so
//     the model's own default applies and a value the backend does not know
//     never reaches it.
//
// When a value IS written, a `thinking` whose type is "disabled" is removed as
// well: llama.cpp's Messages endpoint can turn it into enable_thinking=false
// beside the written reasoning_effort, the very conflict chat templates
// reject, and the written value already carries the client's off. When
// nothing is written it is kept as sent -- on a mapping without levels it is
// the client's own native off switch for a model that knows only
// enable_thinking, and removing it would silently turn thinking on. A
// `thinking` of any other type (enabled with a budget, adaptive) never
// contradicts and is always forwarded as the client wrote it.
//
// Two cases leave the body exactly as the client sent it: a body with no
// effort field and no thinking:disabled (no default is invented), and a client
// chat_template_kwargs.enable_thinking, which is the client's own explicit
// choice (applied is "" then). A chat_template_kwargs that is present, not
// null and not an object is errChatTemplateKwargsNotObject when a level is
// requested, and the client's own business otherwise.
//
// It returns the body, the requested level as the client wrote it (trimmed;
// "off" for thinking:disabled), the level applied ("" when none), and an
// invalid-request error. Like injectTimingsPerToken and rewriteModelField it is
// a pure function of its arguments: the input slice is never written to, and a
// changed body is always a FRESH slice from json.Marshal. That is load-bearing
// at the call site -- proxyNative reads the CLIENT's bytes (rel.raw) again
// after dispatch to build the payload capture. The body is re-serialized, so
// it is VALUE-lossless rather than byte-identical (keys reordered, <>&
// HTML-escaped), and UseNumber keeps numbers lossless too.
//
// The body is returned unchanged with a nil error when it is not a JSON object
// or decodes to a nil map (a bare `null`), injectTimingsPerToken's own guards,
// and when json.Marshal fails, which no decoded value can make it do.
func rewriteNativeReasoningEffort(raw []byte, setting routing.ReasoningSetting, hasSetting bool) (out []byte, requested, applied string, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil || obj == nil {
		return raw, "", "", nil
	}

	fields, err := readNativeEffortFields(obj)
	if err != nil {
		return raw, "", "", err
	}
	if !fields.found && fields.requested == "" {
		return raw, "", "", nil
	}
	requested = fields.requested

	kwargsValue, hasKwargs := obj[chatTemplateKwargsKey]
	kwargs, kwargsIsObject := kwargsValue.(map[string]any)
	if requested != "" && hasKwargs && kwargsValue != nil && !kwargsIsObject {
		return raw, "", "", errChatTemplateKwargsNotObject
	}
	if _, clientSet := kwargs[enableThinkingKey]; clientSet {
		return raw, requested, "", nil
	}

	changed := removeNativeEffortFields(obj)
	if hasSetting {
		if level, ok := routing.MapReasoningLevel(requested, setting.Levels); ok {
			applied = level
		}
	}
	if applied != "" {
		kwargs, _ = obj[chatTemplateKwargsKey].(map[string]any)
		if kwargs == nil {
			kwargs = map[string]any{}
		}
		if applied == "off" {
			kwargs[enableThinkingKey] = false
		} else {
			kwargs[reasoningEffortKey] = applied
		}
		obj[chatTemplateKwargsKey] = kwargs
		// A thinking:disabled would contradict what was just written:
		// llama.cpp's Messages endpoint can turn it into enable_thinking=false
		// beside our reasoning_effort, which Qwen templates reject. Without a
		// written value it stays (below), because there it is the client's own
		// off switch for a model that knows only enable_thinking.
		if thinkingDisabledField(obj[thinkingKey]) {
			delete(obj, thinkingKey)
		}
		changed = true
	}
	if !changed {
		return raw, requested, "", nil
	}

	out, err = json.Marshal(obj)
	if err != nil {
		return raw, requested, "", nil
	}
	return out, requested, applied, nil
}

// nativeEffortFields is what readNativeEffortFields found: whether any of the
// four effort fields is present at all (with any value, so it is removed), and
// the requested level ("" when nothing usable is requested).
type nativeEffortFields struct {
	found     bool
	requested string
}

// readNativeEffortFields reads the client's effort fields out of a decoded
// body and checks them against each other (see rewriteNativeReasoningEffort).
// The order of the fields is the precedence of the returned spelling only:
// fields that agree are equal after normalisation anyway.
func readNativeEffortFields(body map[string]any) (nativeEffortFields, error) {
	var res nativeEffortFields
	outputConfig, _ := body[outputConfigKey].(map[string]any)
	reasoning, _ := body[responsesReasoningKey].(map[string]any)
	kwargs, _ := body[chatTemplateKwargsKey].(map[string]any)
	sources := []struct {
		container map[string]any
		key       string
		strict    bool
	}{
		{outputConfig, outputConfigEffortKey, true},
		{reasoning, outputConfigEffortKey, false},
		{body, reasoningEffortKey, false},
		{kwargs, reasoningEffortKey, false},
	}

	var agreed string // the normalised value every set field must equal
	hasValue := false
	for _, src := range sources {
		value, present := src.container[src.key]
		if !present {
			continue
		}
		res.found = true
		if value == nil {
			continue
		}
		s, isString := value.(string)
		if !isString && src.strict {
			return nativeEffortFields{}, errOutputConfigEffortNotString
		}
		s = strings.TrimSpace(s)
		if isString && s == "" {
			continue
		}
		// A non-string value is no level, and it equals nothing: the NUL
		// prefix cannot occur in a normalised string, so any second value
		// conflicts with it.
		key := "\x00" + src.key
		if isString {
			key = normalizedEffortKey(s)
		}
		if hasValue && key != agreed {
			return nativeEffortFields{}, errReasoningEffortConflict
		}
		if !hasValue {
			hasValue, agreed = true, key
			if isString {
				res.requested = s
			}
		}
	}
	if !hasValue && thinkingDisabledField(body[thinkingKey]) {
		res.requested = "off"
	}
	return res, nil
}

// normalizedEffortKey is the spelling two effort values are compared by: the
// canonical level when the value is one (aliases applied), else the value
// lowercased, so " Medium " equals "medium" and "none" equals "off".
func normalizedEffortKey(s string) string {
	if level, ok := routing.NormalizeReasoningLevel(s); ok {
		return level
	}
	return strings.ToLower(s)
}

// thinkingDisabledField reports whether a decoded Anthropic `thinking` value is
// an object whose type is "disabled". Any other value is no request, never an
// error -- the translate path's thinkingDisabled reads it the same way.
func thinkingDisabledField(value any) bool {
	thinking, _ := value.(map[string]any)
	typ, _ := thinking["type"].(string)
	return strings.TrimSpace(typ) == "disabled"
}

// removeNativeEffortFields deletes the four effort fields from a decoded body:
// the effort key out of output_config, reasoning and chat_template_kwargs
// (each object dropped when that leaves it empty) and the top-level
// reasoning_effort. It reports whether it removed anything.
func removeNativeEffortFields(body map[string]any) bool {
	removed := false
	for _, nested := range []struct{ container, key string }{
		{outputConfigKey, outputConfigEffortKey},
		{responsesReasoningKey, outputConfigEffortKey},
		{chatTemplateKwargsKey, reasoningEffortKey},
	} {
		obj, isObject := body[nested.container].(map[string]any)
		if !isObject {
			continue
		}
		if _, present := obj[nested.key]; !present {
			continue
		}
		delete(obj, nested.key)
		if len(obj) == 0 {
			delete(body, nested.container)
		}
		removed = true
	}
	if _, present := body[reasoningEffortKey]; present {
		delete(body, reasoningEffortKey)
		removed = true
	}
	return removed
}

// rejectInvalidOutputConfig answers an effort-edit failure: HTTP 400 with
// codeMessagesInvalidOutputConfig and the failing rule's own message, recorded
// as a failed usage row against the resolved target and CAPTURED. It is
// proxyNative's own pre-dispatch rejection and takes the same shape as
// tryProxyNative's endpoint-disabled one for the same reason: writeRequestError
// writes an uncaptured response, and a 400 the operator cannot see in
// Activity/Logs is the one they cannot explain to the user who got it.
//
// It runs BEFORE the active row is added and before anything is sent upstream,
// so the rejection leaves no running-connections row and consumes no upstream
// capacity. ex.raw is the client's own bytes, which is what the capture keeps.
func (s *Server) rejectInvalidOutputConfig(w http.ResponseWriter, r *http.Request, ex nativeExchange, cause error) {
	slog.Warn("inference native passthrough rejected: invalid output_config",
		"path", r.URL.Path, "api_flavor", ex.req.APIFlavor, "model", ex.req.Model,
		"server", ex.serverName, "code", codeMessagesInvalidOutputConfig, "reason", cause.Error())
	body := writeJSONCaptured(w, http.StatusBadRequest, apierror.Response(codeMessagesInvalidOutputConfig, cause.Error(), ""))
	s.recordUsage(ex.start, ex.token, ex.req, ex.target, provider.Response{}, codeMessagesInvalidOutputConfig, "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: http.StatusBadRequest, ContentType: jsonContentType, BillingUnit: billingUnitFor(ex.req.APIFlavor), Endpoint: ex.endpoint}, ex.id, buildCaptureInput(ex.capturing, ex.token.UserID, ex.token.Secret, r, ex.raw, w.Header(), body, http.StatusBadRequest, ex.req.APIFlavor), nil)
}

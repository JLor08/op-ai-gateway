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
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strconv"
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
	errOutputConfigNotObject       = errors.New("output_config must be an object when a reasoning effort is set")
	errResponsesReasoningNotObject = errors.New("reasoning must be an object when a reasoning effort is set")
	errReasoningEffortConflict     = errors.New("the reasoning effort fields conflict (output_config.effort, reasoning.effort, reasoning_effort, chat_template_kwargs.reasoning_effort); send one of them or make them equal")
)

// wantsChatTemplateEffort reports whether a native passthrough relay of
// apiFlavor to this target gets the effort rewrite: the target is a covered
// reasoning backend (llama.cpp, vLLM, llama-swap or Strata, direct or
// agent-managed; see targetUsesChatTemplateKwargs). Every API flavor of a
// chat-template target goes through it; a target that takes the effort in the
// client's own field (Strata, nativeEffortWriteFormat) only on the Messages and
// Responses flavors, the two formats whose effort field it is rewritten in --
// any other relay to it is forwarded as before. The token plays no part. A
// relay it refuses never has its body inspected, so a body carrying malformed
// effort fields is forwarded exactly as before.
//
// The JSON content-type condition is the caller's, next to the other edits:
// it is a property of the relay, not of the target.
func wantsChatTemplateEffort(target routing.Target, apiFlavor string) bool {
	if !targetUsesChatTemplateKwargs(target) {
		return false
	}
	return nativeEffortWriteFormat(target, apiFlavor) != nativeEffortWriteNone
}

// nativeEffortWrite is where the native rewrite writes the resolved level.
type nativeEffortWrite int

const (
	// nativeEffortWriteNone: the relay is not rewritten.
	nativeEffortWriteNone nativeEffortWrite = iota
	// nativeEffortWriteKwargs: chat_template_kwargs, for a chat-template
	// backend (llama.cpp, vLLM, llama-swap), whatever the client's format.
	nativeEffortWriteKwargs
	// nativeEffortWriteMessages: the Anthropic Messages fields,
	// output_config.effort for a level and thinking disabled for off (Strata).
	nativeEffortWriteMessages
	// nativeEffortWriteResponses: the Responses reasoning.effort, "none" for
	// off (Strata).
	nativeEffortWriteResponses
)

// nativeEffortWriteFormat is where a relay of apiFlavor to target gets its
// resolved level: chat_template_kwargs for a chat-template kind, and for a
// kind that reads the client's own field (routing.KindRewritesEffortInPlace:
// Strata) that field on a Messages or Responses relay and nowhere on any
// other. It does not check coverage; wantsChatTemplateEffort does.
func nativeEffortWriteFormat(target routing.Target, apiFlavor string) nativeEffortWrite {
	if !routing.KindRewritesEffortInPlace(targetReasoningKind(target)) {
		return nativeEffortWriteKwargs
	}
	switch apiFlavor {
	case inference.APIFlavorAnthropicMessages:
		return nativeEffortWriteMessages
	case inference.APIFlavorOpenAIResponses:
		return nativeEffortWriteResponses
	}
	return nativeEffortWriteNone
}

// nativeEffortTarget is what rewriteNativeReasoningEffort needs to know about
// the relay besides the body.
type nativeEffortTarget struct {
	// lookup reads the routed mapping's reasoning setting (reasoningFor). It
	// is called at most once, and only when its answer can change the body:
	// a level was requested, or a default could apply. A body that names no
	// effort on a relay where no default applies costs no read.
	lookup func() (routing.ReasoningSetting, bool)
	// defaultApplies marks a relay where the mapping's default is written when
	// the client requests no effort: the Responses and Messages flavors, the
	// coding-agent passthrough. Other JSON relays (decisions, images, speech)
	// get only what the client asked for.
	defaultApplies bool
	// offTopLevelNone marks a llama.cpp target (targetTakesTopLevelNoneForOff):
	// off also writes the top-level reasoning_effort "none". Read for
	// nativeEffortWriteKwargs only.
	offTopLevelNone bool
	// kind is the target's effective upstream kind (targetReasoningKind),
	// whose routing.KindRequestAlias applies to the requested level before it
	// is resolved (Strata: minimal is off), as on the translate path.
	kind string
	// write is where the resolved level goes (nativeEffortWriteFormat). The
	// zero value nativeEffortWriteNone is read as nativeEffortWriteKwargs, so a
	// caller that names no format gets the chat-template rewrite.
	write nativeEffortWrite
}

// writeFormat is t.write with the zero value read as kwargs.
func (t nativeEffortTarget) writeFormat() nativeEffortWrite {
	if t.write == nativeEffortWriteNone {
		return nativeEffortWriteKwargs
	}
	return t.write
}

// nativeEffortDefaultApplies reports whether a native relay of apiFlavor gets
// the mapping's default when the client requests no effort: the Responses and
// Messages flavors only (nativeEffortTarget.defaultApplies).
func nativeEffortDefaultApplies(apiFlavor string) bool {
	return apiFlavor == inference.APIFlavorOpenAIResponses || apiFlavor == inference.APIFlavorAnthropicMessages
}

// rewriteNativeReasoningEffort turns the reasoning effort a native passthrough
// client asked for into what a covered backend is sent, the same rule the
// translate path applies (applyReasoningPolicy): the level is resolved on the
// routed mapping's setting (routing.ResolveReasoningLevel: the request mapped
// onto the levels, or the default when nothing usable is requested and
// t.defaultApplies) and delivered as chat_template_kwargs -- or, for a target
// that reads the client's own field (t.write Messages or Responses: Strata),
// in that field; see writeNativeAppliedLevel.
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
// Every one of the four effort fields present is removed (an output_config /
// reasoning / chat_template_kwargs object keeps its other keys and is dropped
// when it becomes empty), whatever else the body says, and only the resolved
// result is written:
//
//   - a level: chat_template_kwargs.reasoning_effort=<level>; in place, the
//     Messages output_config.effort or the Responses reasoning.effort;
//   - off: chat_template_kwargs.enable_thinking=false and no level anywhere,
//     plus the top-level reasoning_effort "none" for a llama.cpp target
//     (t.offTopLevelNone), which llama.cpp reads as off itself; in place,
//     the Messages thinking {"type":"disabled"} or the Responses
//     reasoning.effort "none";
//   - no setting, no levels, or neither a usable request nor a default:
//     nothing, so the model's own default applies and a value the backend
//     does not know never reaches it.
//
// A client chat_template_kwargs.enable_thinking (null counts as absent) is
// the client's own switch and stays as sent. false -- or any other non-null
// value that is not true -- means nothing is written (a level beside it is
// the conflict chat templates reject), and the setting is not even read. true
// gets the resolved level written beside it, except off, which the client's
// explicit true outranks.
//
// When a value IS written, a `thinking` whose type is "disabled" is removed as
// well: llama.cpp's Anthropic converter may, on some builds, turn it into
// enable_thinking=false beside the written reasoning_effort, the very
// conflict chat templates reject, and the written value already carries the
// client's off. When nothing is written it is kept as sent -- on a mapping
// without levels it is the client's own native off switch for a model that
// knows only enable_thinking, and removing it would silently turn thinking
// on. A `thinking` of any other type (enabled with a budget, adaptive) never
// contradicts and is always forwarded as the client wrote it.
//
// A chat_template_kwargs that is present, not null and not an object is
// errChatTemplateKwargsNotObject only when a value from the client's own
// request is about to be written into it; a default is simply not written
// there (a request that named no effort never fails because of one), and with
// nothing to write the value is the client's own business. The in-place
// formats apply the same rule to the object they write into: output_config
// (errOutputConfigNotObject, a Messages level) and reasoning
// (errResponsesReasoningNotObject).
//
// It returns the body, the requested level as the client wrote it (trimmed;
// "off" for thinking:disabled), the level applied ("" when none), and an
// invalid-request error. Apart from t.lookup it is a pure function of its
// arguments: the input slice is never written to, and a changed body is
// always a FRESH slice from json.Marshal. That is load-bearing at the call
// site -- proxyNative reads the CLIENT's bytes (rel.raw) again after dispatch
// to build the payload capture. The body is re-serialized, so it is
// VALUE-lossless rather than byte-identical (keys reordered, <>& HTML-escaped),
// and UseNumber keeps numbers lossless too.
//
// The body is returned unchanged with a nil error when it is not a JSON object
// or decodes to a nil map (a bare `null`), injectTimingsPerToken's own guards,
// and when json.Marshal fails, which no decoded value can make it do.
func rewriteNativeReasoningEffort(raw []byte, t nativeEffortTarget) (out []byte, requested, applied string, err error) {
	obj := decodeNativeBodyObject(raw)
	if obj == nil {
		return raw, "", "", nil
	}

	fields, err := readNativeEffortFields(obj)
	if err != nil {
		return raw, "", "", err
	}
	requested = fields.requested

	kw := readClientKwargs(obj)

	// Whether the setting can matter: something was requested, or nothing
	// was and a default may apply. Never beside a client enable_thinking off.
	consult := !kw.thinkingOff && (requested != "" || t.defaultApplies)
	if !fields.found && !consult {
		return raw, requested, "", nil
	}

	changed := removeNativeEffortFields(obj)
	applied, err = resolveNativeAppliedLevel(obj, requested, t, consult, kw)
	if err != nil {
		return raw, "", "", err
	}
	if applied != "" {
		writeNativeAppliedLevel(obj, kw, applied, t)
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

// decodeNativeBodyObject decodes raw as one JSON object with numbers kept
// lossless. It returns nil when raw is not a JSON object or decodes to a nil
// map (a bare `null`).
func decodeNativeBodyObject(raw []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil {
		return nil
	}
	return obj
}

// nativeClientKwargs is the client's chat_template_kwargs as the rewrite reads
// it: the raw value and whether the key is present, the object when it is one,
// and the client's own enable_thinking switch (null counts as absent).
type nativeClientKwargs struct {
	value       any
	present     bool
	object      map[string]any
	isObject    bool
	thinkingOn  bool
	thinkingOff bool
}

func readClientKwargs(obj map[string]any) nativeClientKwargs {
	var kw nativeClientKwargs
	kw.value, kw.present = obj[chatTemplateKwargsKey]
	kw.object, kw.isObject = kw.value.(map[string]any)
	clientThinking := kw.object[enableThinkingKey]
	kw.thinkingOn = clientThinking == true
	kw.thinkingOff = clientThinking != nil && !kw.thinkingOn
	return kw
}

// lookupNativeLevel is the level the target's setting resolves for requested,
// "" when the setting is not consulted, not found, or nothing applies.
func lookupNativeLevel(requested string, t nativeEffortTarget, consult bool) string {
	if !consult || t.lookup == nil {
		return ""
	}
	setting, ok := t.lookup()
	if !ok {
		return ""
	}
	if !t.defaultApplies {
		setting.Default = ""
	}
	applied, _ := routing.ResolveReasoningLevel(routing.KindRequestAlias(t.kind, requested), setting)
	return applied
}

// resolveNativeAppliedLevel is the level to write: the setting's resolution,
// cleared where the client's own enable_thinking outranks it or a default
// would land in a non-object container (nativeWriteContainer); that
// container's not-an-object error when a level from the client's request
// would.
func resolveNativeAppliedLevel(obj map[string]any, requested string, t nativeEffortTarget, consult bool, kw nativeClientKwargs) (string, error) {
	applied := lookupNativeLevel(requested, t, consult)
	if applied == reasoningLevelOff && kw.thinkingOn {
		return "", nil // the client's explicit enable_thinking true stands
	}
	if applied == "" {
		return "", nil
	}
	key, notObject := nativeWriteContainer(t.writeFormat(), applied)
	if value, present := obj[key]; key != "" && present && value != nil {
		if _, isObject := value.(map[string]any); !isObject {
			if _, fromRequest := routing.NormalizeReasoningLevel(requested); fromRequest {
				return "", notObject
			}
			return "", nil // a default is never written into a non-object
		}
	}
	return applied, nil
}

// nativeWriteContainer is the body key of the object applied is written into
// for format, and the error a non-object there earns: chat_template_kwargs,
// output_config for a Messages level, reasoning for Responses. A Messages off
// is written as the top-level thinking, so it has none ("").
func nativeWriteContainer(format nativeEffortWrite, applied string) (string, error) {
	switch format {
	case nativeEffortWriteMessages:
		if applied == reasoningLevelOff {
			return "", nil
		}
		return outputConfigKey, errOutputConfigNotObject
	case nativeEffortWriteResponses:
		return responsesReasoningKey, errResponsesReasoningNotObject
	default:
		return chatTemplateKwargsKey, errChatTemplateKwargsNotObject
	}
}

// writeNativeAppliedLevel writes the applied level into obj in t's format.
//
// chat_template_kwargs (writeNativeKwargsLevel): off as enable_thinking=false,
// plus top-level "none" when t.offTopLevelNone, and a thinking:disabled that
// would contradict the written value is removed: llama.cpp's Anthropic
// converter may, on some builds, turn it into enable_thinking=false beside our
// reasoning_effort, which Qwen templates reject. Without a written value it
// stays, because there it is the client's own off switch for a model that
// knows only enable_thinking.
//
// In place (Strata), the client's own fields, never chat_template_kwargs and
// never a top-level reasoning_effort:
//
//   - Messages: a level is output_config.effort (merged into an existing
//     output_config object), and a thinking:disabled beside it is removed,
//     as for kwargs; off is thinking {"type":"disabled"}, which replaces any
//     client thinking (an enabled budget included) and leaves no
//     output_config.effort. A thinking of any other type stays beside a
//     level: an enabled budget_tokens is the client's own thinking cap.
//   - Responses: reasoning.effort (merged into an existing reasoning object),
//     "none" for off, the value Strata's Responses API reads as no thinking.
func writeNativeAppliedLevel(obj map[string]any, kw nativeClientKwargs, applied string, t nativeEffortTarget) {
	switch t.writeFormat() {
	case nativeEffortWriteMessages:
		if applied == reasoningLevelOff {
			obj[thinkingKey] = map[string]any{"type": "disabled"}
			return
		}
		nativeObjectAt(obj, outputConfigKey)[outputConfigEffortKey] = applied
		if thinkingDisabledField(obj[thinkingKey]) {
			delete(obj, thinkingKey)
		}
	case nativeEffortWriteResponses:
		level := applied
		if level == reasoningLevelOff {
			level = "none"
		}
		nativeObjectAt(obj, responsesReasoningKey)[outputConfigEffortKey] = level
	default:
		writeNativeKwargsLevel(obj, kw, applied, t.offTopLevelNone)
	}
}

// nativeObjectAt is the object under key in obj, created (replacing an absent
// or null value) when there is none. resolveNativeAppliedLevel has already
// refused or skipped a non-object there.
func nativeObjectAt(obj map[string]any, key string) map[string]any {
	inner, ok := obj[key].(map[string]any)
	if !ok {
		inner = map[string]any{}
		obj[key] = inner
	}
	return inner
}

// writeNativeKwargsLevel is writeNativeAppliedLevel's chat_template_kwargs
// format.
func writeNativeKwargsLevel(obj map[string]any, kw nativeClientKwargs, applied string, offTopLevelNone bool) {
	kwargs := kw.object
	if kwargs == nil {
		kwargs = map[string]any{}
	}
	if applied == reasoningLevelOff {
		kwargs[enableThinkingKey] = false
		if offTopLevelNone {
			obj[reasoningEffortKey] = "none"
		}
	} else {
		kwargs[reasoningEffortKey] = applied
	}
	obj[chatTemplateKwargsKey] = kwargs
	if thinkingDisabledField(obj[thinkingKey]) {
		delete(obj, thinkingKey)
	}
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
	var agreement effortAgreement
	for i, src := range nativeEffortSources(body) {
		value, present := src.container[src.key]
		if !present {
			continue
		}
		res.found = true
		key, s, isString, usable, err := effortSourceKey(i, src, value)
		if err != nil {
			return nativeEffortFields{}, err
		}
		if !usable {
			continue
		}
		if err := agreement.add(key, s, isString); err != nil {
			return nativeEffortFields{}, err
		}
	}
	res.requested = agreement.requested
	if !agreement.hasValue && thinkingDisabledField(body[thinkingKey]) {
		res.requested = "off"
	}
	return res, nil
}

// nativeEffortSource is one place an effort value may sit; strict means a
// non-string value there is an error rather than merely no level.
type nativeEffortSource struct {
	container map[string]any
	key       string
	strict    bool
}

func nativeEffortSources(body map[string]any) []nativeEffortSource {
	outputConfig, _ := body[outputConfigKey].(map[string]any)
	reasoning, _ := body[responsesReasoningKey].(map[string]any)
	kwargs, _ := body[chatTemplateKwargsKey].(map[string]any)
	return []nativeEffortSource{
		{outputConfig, outputConfigEffortKey, true},
		{reasoning, outputConfigEffortKey, false},
		{body, reasoningEffortKey, false},
		{kwargs, reasoningEffortKey, false},
	}
}

// effortSourceKey is the comparison key of one present effort value: usable is
// false for a null or blank value (no level, no conflict). s is the trimmed
// string when isString.
func effortSourceKey(i int, src nativeEffortSource, value any) (key, s string, isString, usable bool, err error) {
	if value == nil {
		return "", "", false, false, nil
	}
	s, isString = value.(string)
	if !isString && src.strict {
		return "", "", false, false, errOutputConfigEffortNotString
	}
	s = strings.TrimSpace(s)
	if isString && s == "" {
		return "", "", false, false, nil
	}
	// A non-string value is no level, and it equals nothing: its key is
	// the NUL-prefixed source index, which no normalised string and no
	// other source's value can spell, so any second value conflicts
	// with it -- even a second non-string under the same key name.
	if isString {
		return normalizedEffortKey(s), s, true, true, nil
	}
	return "\x00" + strconv.Itoa(i), s, false, true, nil
}

// effortAgreement tracks the normalised value every set effort field must
// equal, and the spelling of the first one when it was a string.
type effortAgreement struct {
	agreed    string
	requested string
	hasValue  bool
}

func (a *effortAgreement) add(key, s string, isString bool) error {
	if a.hasValue {
		if key != a.agreed {
			return errReasoningEffortConflict
		}
		return nil
	}
	a.hasValue, a.agreed = true, key
	if isString {
		a.requested = s
	}
	return nil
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

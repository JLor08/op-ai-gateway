// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package inference

import (
	"strings"
	"time"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleDeveloper Role = "developer"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ContentType string

const (
	ContentText       ContentType = "text"
	ContentToolResult ContentType = "tool_result"
	ContentImage      ContentType = "image"
)

type ContentPart struct {
	Type       ContentType    `json:"type"`
	Text       string         `json:"text,omitempty"`
	ToolName   string         `json:"tool_name,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	JSON       map[string]any `json:"json,omitempty"`
	ImageURL   string         `json:"image_url,omitempty"`
}

type Message struct {
	Role    Role          `json:"role"`
	Content []ContentPart `json:"content"`
	Name    string        `json:"name,omitempty"`
	// ToolCallID links a tool-result message (Role == RoleTool) back to the
	// assistant tool call it answers.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ToolCalls holds the tool/function calls an assistant message makes. Such a
	// message may have empty Content (a pure tool-call turn).
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// Reasoning is the assistant turn's chain-of-thought (the harmony "analysis"
	// channel), replayed from a client's prior `reasoning` output item. It is
	// forwarded to the upstream as `reasoning_content` on the assistant message so a
	// reasoning model keeps its train of thought across a multi-turn agent loop
	// (matching what llama.cpp does natively). Set only on assistant messages.
	Reasoning string `json:"reasoning,omitempty"`
}

func (m Message) Text() string {
	parts := make([]string, 0, len(m.Content))
	for _, part := range m.Content {
		if part.Type == ContentText && part.Text != "" {
			parts = append(parts, part.Text)
		}
	}
	return strings.Join(parts, "\n")
}

type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Arguments is the raw JSON-string arguments exactly as produced by the model
	// / sent by the client. Both the OpenAI Chat Completions and Responses wire
	// formats carry function arguments as a JSON string, so keeping it as a string
	// round-trips losslessly (no reparse/reserialize).
	Arguments string `json:"arguments,omitempty"`
}

type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
	// CachedTokens are prompt tokens served from the upstream's prompt cache (cache
	// READ). It is a subset of the OpenAI-canonical InputTokens above (which INCLUDES
	// both cache reads and cache-creation writes).
	CachedTokens int `json:"cached_tokens,omitempty"`
	// CacheWriteTokens are prompt tokens WRITTEN to the cache this turn (Anthropic
	// cache_creation_input_tokens). Only the Anthropic format reports this — OpenAI /
	// Responses have no cache-write count, so it stays 0 there. It too is a subset of
	// the canonical InputTokens.
	CacheWriteTokens int     `json:"cache_write_tokens,omitempty"`
	PromptPerSecond  float64 `json:"prompt_per_second,omitempty"`
	TokensPerSecond  float64 `json:"tokens_per_second,omitempty"`
	// DraftTokens is llama.cpp's own `timings.draft_n`: the number of tokens a
	// speculative-decoding draft model proposed for this turn. It is carried as
	// INFORMATION ONLY, so a later stage can record that an endpoint was
	// OBSERVED speculating -- it must never itself be treated as a routing
	// input or a capability verdict.
	//
	// Zero means "no evidence", never "does not speculate". llama.cpp's server
	// only emits `draft_n` when it is > 0 (the timings serialiser guards with
	// `if (n_draft_tokens > 0)`), so when speculation is off -- or was never
	// attempted -- the key is ABSENT from the response, not present as 0.
	// There is no wire state that means "confirmed not speculating".
	//
	// Present on: the non-streaming OpenAI-compatible/chat-completions
	// response; the FINAL frame of a chat-completions stream (llama.cpp
	// assigns `timings` to `deltas.back()`, which -- with `include_usage` set,
	// always true here -- is the same chunk that carries the terminal
	// `usage`); and the terminal frame of a Responses-API stream.
	// Absent (always 0) from: the non-streaming `/v1/responses` body, every
	// Anthropic shape, and ASR.
	//
	// Deliberately excludes llama.cpp's sibling `draft_n_accepted`: an
	// acceptance RATE is a performance measure, not a capability signal, and
	// belongs with metrics rather than this field.
	DraftTokens int `json:"draft_tokens,omitempty"`
	// LiveOutputTokens is llama.cpp's own `timings.predicted_n`: the number of
	// tokens the upstream reports having GENERATED so far. It exists for the
	// running-connections panel's live CELLS and for nothing else.
	//
	// Cells, plural: it is the mid-stream count the active-requests DTO reports
	// for this flavor, and on a row where no upstream rate has arrived it also
	// decides the live RATE cell. liveProgressDTO derives a rate only over an
	// exact upstream count, labels such a row `gateway`, and the panel's tooltip
	// for that label interpolates this very number ("computed by the gateway from
	// N tokens the server reported"). So a wrong value here is not confined to
	// one cell.
	//
	// It is deliberately NOT OutputTokens and NOT TotalTokens. Those two are what
	// usageScanner.usage hands recordUsage, and thence usage_events, the Activity
	// totals, the usage timeseries and the principal rate limiter's input.
	// Measured on llama.cpp build b10448-ad1de39e0: on a NATURALLY ENDING
	// generation the TERMINAL predicted_n equals that response's
	// usage.output_tokens exactly, reasoning tokens included. So the live count
	// CONVERGES on the recorded total rather than competing with it -- which is
	// precisely why it must not also be written there: it would rewrite every one
	// of those surfaces with a number carrying no information they do not already
	// have.
	//
	// Mid-stream it is neither contiguous nor equal to that total. llama.cpp
	// attaches `timings` to most partials but not all -- the measured stream
	// skipped 28 and 29 across the output_item.added/content_part.added pair,
	// which carry none -- and the highest value any PARTIAL carried was short of
	// the terminal total. This is therefore an upstream count of what has been
	// generated, never a count of what the client has received, and nothing may
	// assert equality between the last partial's value and the recorded total:
	// such an assertion passes on a cap-truncated generation, where both numbers
	// are just the cap, and fails on a naturally ending one.
	//
	// Written only by mergeResponsesUsage (native_passthrough.go); read only by
	// usageScanner.publishProgress (passthrough_usage_scan.go). Anthropic's merge
	// writes it never, which is what keeps message_start's placeholder count off
	// the live row through this door. `json:"-"` because it belongs to no
	// recorded and no wire representation of usage: recordUsage assembles
	// usage.Event field by field and has no member for it, and the client-facing
	// bodies compat builds carry usage structs of their own.
	LiveOutputTokens int `json:"-"`
	// PromptPerSecondGatewayMeasured marks a PromptPerSecond the gateway derived
	// itself (usageScanner.usage: processed prompt tokens over the time to first
	// content, #426) rather than one the upstream reported. Such a figure is
	// recorded on the usage row for analytics and never fed into the mapping's
	// PromptTokensPerSecond EWMA (recordUsage): it includes queueing and network,
	// and an upstream that reuses a prefix cache without reporting it makes it
	// read high. Not serialized.
	PromptPerSecondGatewayMeasured bool `json:"-"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// APIFlavorOpenAIResponses is the FINE api-flavor of an inbound OpenAI Responses
// request (/v1/responses): the value stamped onto Request.APIFlavor by
// compat.ParseOpenAIResponses, and the one routing, the native-passthrough
// dispatch and the usage scan switch on. It lives here, next to Request, because
// every one of those packages already depends on this one; one definition keeps
// a rename from silently desyncing a comparison from the value it is compared
// against.
const APIFlavorOpenAIResponses = "openai_responses"

// APIFlavorAnthropicMessages is the FINE api-flavor of an inbound Anthropic
// Messages request (/v1/messages), the counterpart of APIFlavorOpenAIResponses.
const APIFlavorAnthropicMessages = "anthropic_messages"

// The values of Request.ReasoningEffortSource: the client field a reasoning
// effort was read from.
const (
	// ReasoningEffortSourceChat is the chat-completions `reasoning_effort`.
	ReasoningEffortSourceChat = "chat"
	// ReasoningEffortSourceResponses is the Responses `reasoning.effort`.
	ReasoningEffortSourceResponses = "responses"
	// ReasoningEffortSourceAnthropic is the Messages `output_config.effort`
	// or `thinking: {"type":"disabled"}`.
	ReasoningEffortSourceAnthropic = "anthropic"
)

// OutputSchema asks a provider client for structured output: the model must
// answer with JSON that matches Schema. Name labels the schema for the
// upstream, Strict asks for strict schema adherence. Three clients
// render it: the OpenAI subscription Responses client (text.format
// json_schema), the OpenAI-compatible buffered client (response_format
// json_schema) and the Ollama buffered client (top-level format); every
// other provider client ignores it. Set only by the decision emulator
// (compat.BuildDecisionEmulation, #380).
type OutputSchema struct {
	Name   string
	Schema map[string]any
	Strict bool
}

// PromptCacheDirective asks a provider that supports prompt caching (Anthropic
// translate) to place cache_control breakpoints on this request. nil or
// Enabled=false means no caching (today's behavior). Providers without caching
// support ignore it. The gateway computes it from the flag + request shape
// (see gateway.applyAnthropicCachePolicy); the provider only honors it.
type PromptCacheDirective struct {
	Enabled bool
	TTL     string // "" / "5m" = ephemeral default; "1h" reserved (not emitted in v1)
}

type Request struct {
	ID        string `json:"id,omitempty"`
	APIFlavor string `json:"api_flavor"`
	// RequiredCapabilities are capability names a candidate mapping MUST carry a
	// "yes" verdict for, or it is not a routing candidate at all -- except
	// routing.CapabilityImageEdit, which is DERIVED (routing.ImpliedImageEdit:
	// an image "yes" and no operator image_edit "no"). Nil for chat,
	// responses and messages -- which is what keeps this a no-op on every
	// existing path -- and set by an endpoint handler from its own identity,
	// never from the request body.
	//
	// This is the axis the capability gate keys on, deliberately instead of the
	// API flavor. The flavor does filter at candidacy -- openai_images is a
	// coarse flavor of its own, and an application that does not declare it is
	// no images candidate -- but a flavor is a property of the route, not of the
	// model: it cannot say whether the model behind that route generates images.
	// This list asks the mapping's own verdict, and needs no store change at all
	// (routing.Store already has MappingCapabilitiesForMappings). See ADR-042
	// and ADR-044.
	RequiredCapabilities []string `json:"-"`
	// RequiredVoice is the TTS voice name the client asked for (the speech
	// request's "voice" field, exactly as sent), or "" when it named none. It is
	// routing input for /v1/audio/speech only, set by that handler from the raw
	// body and nil-equivalent ("") on every other endpoint (#251).
	//
	// It is a PREFERENCE, never a gate: when at least one candidate mapping's
	// cached voice list (the voices model_mapping_cache) names the voice, routing
	// is restricted to the candidates that do, and when none does -- a free-text
	// or unknown voice, a mapping whose list was never cached -- routing is left
	// exactly as it is without a voice. That is the opposite of
	// RequiredCapabilities, which fails closed (an unknown verdict refuses), and
	// the reason this is a field of its own rather than a capability name: an
	// existing bearer client that sends a voice the gateway has never heard of
	// must keep working as it always did, and the upstream remains the authority
	// on whether it accepts the name. See routing.Resolver (voiceScope).
	RequiredVoice string `json:"-"`
	Model         string `json:"model"`
	// RequestedModel is the model name exactly as the client sent it, before
	// any token model override rewrote Model. Recorded on the usage event so
	// the activity list can show the pre-override name (issue #7).
	RequestedModel string `json:"-"`
	SessionID      string `json:"session_id,omitempty"`
	// ClientSessionID is the best-effort session id EXTRACTED from the client's
	// natural signal (explicit X-OP-AI-Gateway-Session-ID header, Codex session_id
	// header / prompt_cache_key, Claude Code x-claude-code-session-id, portal chat
	// id, generic prompt_cache_key/user/metadata.user_id). Always populated for
	// display; drives route affinity in the "client_session" mode. SessionID above
	// stays = the explicit header only (legacy affinity input).
	ClientSessionID string `json:"client_session_id,omitempty"`
	// SessionSource labels where ClientSessionID came from: header|chat|codex|
	// claude-code|openai|anthropic (empty when none).
	SessionSource string `json:"session_source,omitempty"`
	// AgentID is the Claude Code subagent id (x-claude-code-agent-id), empty otherwise.
	AgentID  string    `json:"agent_id,omitempty"`
	Messages []Message `json:"messages"`
	Tools    []Tool    `json:"tools,omitempty"`
	// ToolChoice is forwarded to the upstream verbatim ("auto"/"none"/"required"
	// or a specific-function selector); empty means the upstream default.
	ToolChoice any  `json:"tool_choice,omitempty"`
	Stream     bool `json:"stream"`
	// IncludeUsage requests that a streaming response emit a final usage chunk
	// (OpenAI `stream_options.include_usage`). Only consumed by the chat-completions
	// streaming path; empty means no usage chunk.
	IncludeUsage bool     `json:"include_usage,omitempty"`
	MaxTokens    int      `json:"max_tokens,omitempty"`
	Temperature  *float64 `json:"temperature,omitempty"`
	// Stop holds stop sequences forwarded to the upstream verbatim; empty means none.
	Stop []string `json:"stop,omitempty"`
	// ReasoningEffort is the requested reasoning effort, as the client wrote it
	// (trimmed): the chat `reasoning_effort`, the Responses `reasoning.effort`,
	// or the Anthropic `output_config.effort` (`thinking: {"type":"disabled"}`
	// reads as "off"). Empty means the upstream default. On the upstream copy
	// the gateway reasoning policy (gateway.applyReasoningPolicy) replaces it
	// with the level the routed mapping offers, or clears it.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// ReasoningEffortSource names the client field ReasoningEffort was read
	// from: ReasoningEffortSourceChat, ReasoningEffortSourceResponses,
	// ReasoningEffortSourceAnthropic, or "" for an internally set effort
	// (decision emulation). The reasoning policy clears a chat or Anthropic
	// effort on a target without per-mapping levels and keeps a Responses one,
	// as before those fields were read. Internal only: set by the parsers,
	// never parsed from or serialized to a client body.
	ReasoningEffortSource string `json:"-"`
	// ServerOverrideID, when non-empty, forces routing.Resolver to serve this request
	// from exactly this AI-server id, bypassing resource-group provisioning, route
	// affinity, and the maintenance-status routing exclusion — the gateway handler is
	// responsible for authorizing the principal against this specific server BEFORE
	// setting this field; the resolver only re-checks that the server actually offers
	// the requested model and is enabled + reachable (unless ServerOverrideForceUnreachable).
	ServerOverrideID string `json:"server_override_id,omitempty"`
	// ServerOverrideForceUnreachable, when true alongside ServerOverrideID, routes to the
	// named server even if it is currently unhealthy/unreachable (still refused if the
	// server is disabled). Ignored when ServerOverrideID is empty.
	ServerOverrideForceUnreachable bool `json:"server_override_force_unreachable,omitempty"`
	// PromptCache, when set and Enabled, directs the Anthropic translate builder
	// to place cache_control breakpoints. Internal only: set by the gateway, never
	// parsed from or serialized to a client body.
	PromptCache *PromptCacheDirective `json:"-"`
	// OutputSchema, when set, asks for structured output (see OutputSchema).
	// Internal only: set by the gateway's decision emulation, never parsed from
	// or serialized to a client body.
	OutputSchema *OutputSchema `json:"-"`
	// ReasoningEffortViaTemplateKwargs, when true alongside a non-empty
	// ReasoningEffort, directs the OpenAI-compatible provider to send the
	// effort through chat_template_kwargs, so a covered backend (llama.cpp,
	// vLLM, llama-swap; Strata reads the top-level field and the kwargs
	// enable_thinking) actually applies it: a level as
	// chat_template_kwargs.reasoning_effort (plus the top-level
	// reasoning_effort), the level "off" as chat_template_kwargs.enable_thinking
	// = false and no level anywhere (see ReasoningOffTopLevelNone for the
	// top-level "none" llama.cpp also gets). Internal only: set by the
	// gateway reasoning policy (gateway.applyReasoningPolicy) once the effort is
	// mapped onto the routed mapping's levels; never parsed from or serialized
	// to a client body.
	ReasoningEffortViaTemplateKwargs bool `json:"-"`
	// ReasoningOffTopLevelNone, when true alongside ReasoningEffort "off" and
	// ReasoningEffortViaTemplateKwargs, adds the top-level reasoning_effort
	// "none" beside chat_template_kwargs.enable_thinking = false. Set by the
	// gateway reasoning policy for a llama.cpp kind only: llama.cpp's server
	// turns a top-level none into enable_thinking=false itself and, for a
	// template that lists none, renders kwargs reasoning_effort=none too
	// (tools/server/server-common.cpp). vLLM validates reasoning_effort and
	// llama-swap may front vLLM, so neither gets it. Internal only.
	ReasoningOffTopLevelNone bool `json:"-"`
	// LiveSession marks the resolve of a live-transcription session, which
	// holds its instance's one live slot for its whole life. Routing then
	// passes over an instance whose live slot is already held, and parks the
	// session when every instance's slot is. Internal only: set by the live
	// endpoint, never parsed from a client body.
	LiveSession bool `json:"-"`
	// ExcludeInstanceKeys are gateway instance keys (routing.InstanceKey)
	// routing must not select for this request, on any admission turn:
	// instances it already tried and found gone -- retired between the
	// telemetry that reported them running and the dispatch. An instance
	// that is only busy is never listed: a live slot another session took
	// first is held, routing passes over a held slot by itself, and the
	// session may still take that slot once it frees. The one other use is
	// the gateway's realtime target selection, which lists an instance whose
	// agent cannot serve a realtime session at all. Internal only: set by the
	// gateway when it re-selects, never parsed from a client body.
	ExcludeInstanceKeys []string `json:"-"`
	// ExcludeVendorAccountIDs are vendor account ids a vendor account group must
	// not pick for this request: members already tried that answered with a limit
	// error. Only the resolver's group step honours the list (and a non-empty one
	// disables the group's all-blocked fallback); the single-account loop does
	// NOT, so a re-resolve can still land on an excluded account outside the
	// group, which is why the gateway's failover accepts only a target of the same
	// group that is not excluded (vendorGroupFailover). Internal only: set by the
	// gateway when it re-resolves, never parsed from a client body.
	ExcludeVendorAccountIDs []string `json:"-"`
	// SkipVendorAccounts makes the resolve ignore every vendor account: no
	// own, shared or group account is considered, only the self-hosted and
	// shared-server routes. The gateway sets it when the principal's vendor cost
	// budget is used up, to find a self-hosted route of the same model. Internal
	// only: never parsed from a client body.
	SkipVendorAccounts bool `json:"-"`
	// ProbeVendorAccounts makes the resolve a probe: it answers the vendor
	// target the request would get from the vendor accounts alone and never
	// runs the self-hosted/shared path, so it never waits in an admission
	// queue, writes or refreshes an affinity pin, reserves a session slot or
	// signals demand. Without a vendor target it answers
	// routing.ErrNoModelRoute. The gateway probes before it re-resolves for
	// another member of a vendor account group (vendorGroupFailover, the
	// vendor cost gate), and resolves for real only when the probe found one.
	// Internal only: never parsed from a client body.
	ProbeVendorAccounts bool `json:"-"`
	// AdmissionStart, when set, is when this request's admission began (wall
	// clock): a bounded admission-queue timeout counts from it instead of from
	// the resolve's own start, so one client call that resolves more than once
	// -- a live session that loses races for a slot -- waits at most one
	// timeout in all, and is refused without another wait once it has run out.
	// Zero: the resolve's own start, as for every request that resolves once.
	// Internal only: set by the gateway, never parsed from a client body.
	AdmissionStart time.Time `json:"-"`
	// NoPark marks a resolve that must never wait in the admission queue: a
	// gate that only selects -- the voice-chat gate, the live-transcription
	// ticket mint -- answers a browser POST, which must not block behind the
	// requests that will actually use the model. With every candidate at its
	// cap it is served by the least loaded instance anyway, and signals the
	// demand for another instance itself, since no park turn will. Internal
	// only: set by the gateway, never parsed from a client body.
	NoPark bool `json:"-"`
	// CheckOnly marks a resolve that only checks which target a request about
	// to follow would get -- the voice-chat replay's synth pre-check, before
	// its own admitted relay. Like NoPark it never waits in the admission
	// queue (with every candidate at its cap it is answered from them), but it
	// signals no demand either: the request it checks for resolves, parks and
	// signals on its own. Internal only: set by the gateway, never parsed from
	// a client body.
	CheckOnly bool `json:"-"`
	// RealtimeRequired marks a request that must keep up with real time: a
	// voice chat's speech or transcription leg, at the ticket mint and on
	// every turn. Routing then drops every candidate whose mapping was
	// measured slower than the real-time threshold (an unmeasured one stays),
	// and refuses with routing.ErrNoRealtimeCandidate when none is left.
	// Internal only: set by the gateway -- by the voice gate itself, and from
	// the X-OP-Realtime-Required header on the internal loopback pair a voice
	// turn calls the gateway with -- never parsed from a client body.
	RealtimeRequired bool `json:"-"`
	// PreferredInstanceKey names the gateway instance (routing.InstanceKey) this
	// request would like to be served on: a voice chat's leg, the instance its
	// previous turn used, so a conversation stays on the process that already holds
	// its model warm. It is advisory: routing selects it only when it is an instance
	// of a replicable spec among the candidates the selection chooses from -- through
	// every filter they pass, the real-time gate and a held live slot included --
	// under its cap, and in the partition the selection settles on (the swap
	// protection, and its model loaded or starting where a sibling's is), where it
	// wins over the score; otherwise routing selects as it would without it, and a
	// mapping without instances is never preferred. It never refuses a request
	// because of it. Internal only: set by the gateway from the X-OP-Preferred-Instance
	// header on the internal loopback pair a voice turn calls the gateway with,
	// never parsed from a client body.
	PreferredInstanceKey string `json:"-"`
}

func (r Request) Validate() *Error {
	if r.Model == "" {
		return &Error{Code: "request.model_required", Message: "model is required"}
	}
	if len(r.Messages) == 0 {
		return &Error{Code: "request.messages_required", Message: "at least one message is required"}
	}
	for _, msg := range r.Messages {
		if msg.Role == "" {
			return &Error{Code: "request.role_required", Message: "message role is required"}
		}
		// A pure tool-call turn (assistant) may carry tool calls with no text
		// content, so content is required only when there are no tool calls.
		if len(msg.Content) == 0 && len(msg.ToolCalls) == 0 {
			return &Error{Code: "request.content_required", Message: "message content is required"}
		}
	}
	return nil
}

type StreamEventType string

const (
	StreamEventTextDelta StreamEventType = "text_delta"
	StreamEventToolCall  StreamEventType = "tool_call"
	StreamEventCompleted StreamEventType = "completed"
	StreamEventError     StreamEventType = "error"
)

// StreamProgress is a running, UPSTREAM-REPORTED measurement of a stream in
// flight. It is advisory and is attached only to intermediate events whose chunk
// actually carried an exact count -- it is never derived, never estimated, and
// never a substitute for the terminal Usage on StreamEventCompleted.
type StreamProgress struct {
	// OutputTokens is the upstream's own cumulative generated-token count
	// (llama.cpp `timings.predicted_n`, vLLM's continuous `completion_tokens`).
	OutputTokens int
	// TokensPerSecond is the upstream's own rate. 0 when the upstream reports a
	// count but no rate (vLLM); the consumer then derives a rate from the count.
	TokensPerSecond float64
}

type StreamEvent struct {
	Type         StreamEventType `json:"type"`
	Text         string          `json:"text,omitempty"`
	Reasoning    string          `json:"reasoning,omitempty"`
	ToolCall     *ToolCall       `json:"tool_call,omitempty"`
	Usage        *Usage          `json:"usage,omitempty"`
	Progress     *StreamProgress `json:"progress,omitempty"`
	FinishReason string          `json:"finish_reason,omitempty"`
	Error        *Error          `json:"error,omitempty"`
}

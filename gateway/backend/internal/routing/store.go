// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"op-ai-gateway/internal/inference"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	ProviderMock      = "mock"
	ProviderOllama    = "ollama"
	ProviderVLLM      = "vllm"
	ProviderLlamaCPP  = "llama_cpp"
	ProviderLlamaSwap = "llama_swap"
	ProviderLiteLLM   = "litellm"
	// ProviderServerAgent marks an application as an agent-managed model
	// runtime (the agent-runtime-manager feature): its launch spec, per-GPU
	// VRAM rows, and co-residency rules live in RuntimeStore. Routing treats
	// it like any other application type otherwise.
	ProviderServerAgent = "server_agent"
	// ProviderStableDiffusionCpp is an OpenAI-compatible stable-diffusion.cpp
	// server (sd-server). It shares the OpenAI-compatible provider client, so
	// the images relay's native passthrough works; ProviderOllama is the one
	// type that must NOT be borrowed for this, since it is bound to its own
	// client which does not implement provider.NativeProxyClient.
	ProviderStableDiffusionCpp = "stable_diffusion_cpp"
	// ProviderAudioCpp is an OpenAI-compatible audio.cpp server
	// (audiocpp_server) started and run by the operator, not launched by an
	// agent: a static application, so it has no runtime spec. It shares the
	// OpenAI-compatible provider client, which is also what reads the server's
	// /v1/models listing for the speech capability verdict (the health loop
	// probes every application of this type). The string equals
	// RuntimeSpecTypeAudioCpp, but it is a different namespace: that one names
	// the kind of an agent-managed runtime spec on a server_agent application.
	ProviderAudioCpp = "audio_cpp"
	// ProviderVllmSR is an operator-run vLLM Semantic Router in Engine mode
	// (ADR-099): a static application with no runtime spec that serves only the
	// decision endpoints (System One at /v1/systemone, listed at
	// /v1/systemone/models). It shares the OpenAI-compatible provider client.
	// The string equals RuntimeSpecTypeVllmSR, but it is a different namespace:
	// that one names the kind of an agent-launched vllm-srun worker on a
	// server_agent application.
	ProviderVllmSR = "vllm_sr"
	// ProviderStrata is an operator-run Strata server (a llama.cpp-style local
	// LLM server that speaks the OpenAI and Anthropic dialects). It shares the
	// OpenAI-compatible provider client. The string equals
	// RuntimeSpecTypeStrata, but it is a different namespace: that one names
	// the kind of an agent-launched Strata runtime spec on a server_agent
	// application. Upstream pin: Niko1221/Strata@c6f6427 (release 0.2.17,
	// engine 0.1.63).
	ProviderStrata = "strata"
	// ProviderVendorOpenAI and ProviderVendorAnthropic are the provider kinds of
	// a vendor-account target: inference served by a hosted vendor API
	// (api.openai.com / api.anthropic.com) instead of an on-prem application.
	// vendor_openai speaks the OpenAI-compatible dialect and shares that client;
	// vendor_anthropic has its own native /v1/messages client
	// (provider.AnthropicClient), so its translate path is /v1/messages rather
	// than /v1/chat/completions.
	ProviderVendorOpenAI    = "vendor_openai"
	ProviderVendorAnthropic = "vendor_anthropic"
	// ProviderVendorOpenAISubscription is the provider kind of an OpenAI
	// SUBSCRIPTION (Codex ChatGPT Pro/Plus/Team OAuth) target (Milestone 5c). Its
	// upstream is the reverse-engineered ChatGPT backend
	// (https://chatgpt.com/backend-api/codex), which speaks the Responses protocol
	// ONLY — it has no /v1/chat/completions surface. The dedicated
	// provider.OpenAIResponsesClient therefore serves BOTH paths of such a target:
	// a lossless native passthrough of an inbound /v1/responses (Codex) request,
	// and a TRANSLATE path that renders a chat/completions (portal-chat) request as
	// a Responses body and parses the Responses SSE back. Kept distinct from the
	// api-key ProviderVendorOpenAI (api.openai.com, OpenAI-compatible client) so the
	// two never share a client or an endpoint. EXPERIMENTAL / ToS-sensitive.
	ProviderVendorOpenAISubscription = "vendor_openai_subscription"
	// ProviderVendorGemini selects the native Google Gemini dialect client,
	// which speaks generateContent directly (translate) rather than the
	// OpenAI-compatibility shim used by VendorGoogle.
	ProviderVendorGemini = "vendor_gemini"

	ServerStatusActive      = "active"
	ServerStatusDisabled    = "disabled"
	ServerStatusMaintenance = "maintenance"

	HealthUnknown   = "unknown"
	HealthHealthy   = "healthy"
	HealthDegraded  = "degraded"
	HealthUnhealthy = "unhealthy"

	// HealthCheckMode* select how an application's reachability is determined by
	// the background probe loop:
	//   - always_reachable: never probed, always counted reachable.
	//   - health_path:      HTTP GET of HealthCheckPath must return 2xx.
	//   - model_sync:       the model-discovery endpoint (ListModels) must
	//                        succeed; every successful check also reconciles the
	//                        application's model mappings (same as a manual sync).
	HealthCheckModeAlwaysReachable = "always_reachable"
	HealthCheckModeHealthPath      = "health_path"
	HealthCheckModeModelSync       = "model_sync"

	APIFlavorOpenAI    = "openai"
	APIFlavorAnthropic = "anthropic"
	// APIFlavorOpenAIImages is a COARSE flavor of its own rather than a
	// refinement of APIFlavorOpenAI, which is what lets an application serve
	// images and not text (or the reverse) through applicationServesEndpoint's
	// ordinary default branch — no per-endpoint mode, no new filter case.
	//
	// It is strictly OPT-IN: normalizeFlavors' empty-list default stays
	// [openai, anthropic] exactly, because adding images there would make every
	// existing text-only application a candidate for image requests it cannot
	// serve.
	APIFlavorOpenAIImages = "openai_images"
	// APIFlavorOpenAIAudio is the speech twin of APIFlavorOpenAIImages: a COARSE
	// flavor of its own, for the same reason and with the same opt-in rule.
	// It is what lets an application serve POST /v1/audio/speech and not text
	// (or the reverse), and normalizeFlavors' empty-list default stays
	// [openai, anthropic] exactly, so no existing text-only application becomes
	// a candidate for a speech request it cannot serve. It is unrelated to
	// CapabilityAudio, which means the model ACCEPTS audio input: this flavor
	// names the endpoint that PRODUCES audio.
	APIFlavorOpenAIAudio = "openai_audio"
	// APIFlavorDecisions is the System One decision twin of APIFlavorOpenAIAudio:
	// a COARSE flavor of its own with the same opt-in rule. It is what lets an
	// application serve the decision endpoints and not text (or the reverse), and
	// normalizeFlavors' empty-list default stays [openai, anthropic] exactly.
	// See docs/architecture/09-architecture-decisions.md ADR-097.
	APIFlavorDecisions = "decisions"
	// APIFlavorOpenAIDecisions is the FINE request flavor of OpenAI's
	// /v1/decisions endpoint, the twin of the fine openai_responses: it is
	// never stored (the coarse stored flavor stays APIFlavorDecisions) and
	// NormalizeAPIFlavor folds it onto that coarse flavor. It exists so
	// applicationServesEndpoint can apply the decisions mode to it while the
	// /v1/systemone request, flavored APIFlavorDecisions, applies the System
	// One mode (ADR-098).
	APIFlavorOpenAIDecisions = "openai_decisions"

	// PrincipalTypeService / PrincipalTypeUser are the two supported
	// principal_limits owner kinds (Phase 2 of the service-accounts work):
	// PrincipalTypeService matches usage_events.service_id, PrincipalTypeUser
	// matches usage_events.user_id. See LimitConfig + Store.PrincipalLimits.
	PrincipalTypeService = "service"
	PrincipalTypeUser    = "user"
)

// IsOpenAIVendorProvider reports whether provider is one of the two OpenAI vendor
// provider kinds: the api-key ProviderVendorOpenAI (api.openai.com) or the
// subscription ProviderVendorOpenAISubscription (the ChatGPT backend). The
// dispatch, usage-scrape and account-header paths that are OpenAI-vendor-specific
// but auth-type-agnostic key on this so neither provider is forgotten when one is
// added. It is deliberately NOT true for ProviderVendorAnthropic.
func IsOpenAIVendorProvider(provider string) bool {
	return provider == ProviderVendorOpenAI || provider == ProviderVendorOpenAISubscription
}

type AIServer struct {
	ID     string
	Name   string
	Domain string
	// ServerPathSuffix is an optional URL path segment appended to the origin
	// (after Domain:Port) when composing the reachable base URL. Empty = none.
	ServerPathSuffix string
	// NetBird integration (migration v18). NetbirdEnabled marks the server as a
	// NetBird network peer whose Domain is auto-managed from the peer's DNS name.
	// NetbirdSetupKeyID + NetbirdGroupID are stored so the setup key can be
	// regenerated and the peer correlated via the per-server tracking group;
	// NetbirdPeerID + NetbirdConnected are the state kept fresh by the sync loop.
	// Routing never reads these (they are absent from the candidate join).
	NetbirdEnabled    bool
	NetbirdSetupKeyID string
	NetbirdGroupID    string
	NetbirdPeerID     string
	NetbirdConnected  bool
	// NetbirdGroupIDs is the portal's mirror of the peer's NetBird POLICY groups
	// (excluding the per-server tracking group) — an OPAQUE JSON string
	// [{"id","name"}] the store treats as a dumb value (like a benchmark's
	// capacity curve). Routing never reads it (absent from the candidate join).
	NetbirdGroupIDs string
	// NetbirdPeerManaged marks a server whose NetBird peer + setup key originated
	// from a gateway-generated setup key (create hook / enroll / regenerate), so the
	// delete-peer checkbox can be pre-checked; a manually-linked peer stays false.
	// Routing never reads it (absent from the candidate join).
	NetbirdPeerManaged bool
	// NetbirdPolicyOverride is the per-server policy opt-in/opt-out override:
	// "" (default) / "include" / "exclude". Meaning depends on the effective
	// policy scope. Routing never reads it (absent from the candidate join).
	NetbirdPolicyOverride string
	// NetbirdAllowPing lets the gateway ICMP-ping this server (managed policy
	// op-gw-ping-servers). Routing never reads it — absent from the candidate join.
	NetbirdAllowPing bool
	// NetbirdPingExclude opts this server OUT of ping when the account-wide
	// "all servers pingable" switch is on (mutually exclusive with NetbirdAllowPing).
	NetbirdPingExclude bool
	// AgentPresenceTimeoutSeconds is the per-server override for "the agent is
	// delivering values" (the ServerAgent-presence window). 0 = follow the
	// system-wide agent_presence_timeout_seconds setting. Routing never reads
	// it (absent from the candidate join).
	AgentPresenceTimeoutSeconds int
	// Energy-attribution config (migration v35, purely additive — no engine
	// consumes these yet; a later phase attributes per-request energy using
	// them). All default 0 = "unset / use default". Routing never reads them
	// (absent from the candidate join).
	//
	// EstimatedWatts is the operator's estimate of the server's typical draw
	// under load, in watts. 0 = no estimate.
	EstimatedWatts float64
	// IdleWatts is the operator's estimate of the server's idle draw, in
	// watts. 0 = auto (a later phase may derive a default).
	IdleWatts float64
	// PricePerKwh is the electricity price used to cost the server's energy
	// use, in currency units per kWh. 0 = unset.
	PricePerKwh float64
	// Pue is the datacenter Power Usage Effectiveness multiplier applied on
	// top of the server's own draw. 0 = use the system-wide default.
	Pue float64
	// PriceUnit is the display unit for PricePerKwh (migration v37, additive
	// display metadata only — the canonical price VALUE stays EUR/kWh; this
	// field never changes what is stored, only how it is shown/entered).
	// portal.NormalizePriceUnit governs valid values; "" reads back as the
	// default "eur_cent". Routing never reads it (absent from the candidate
	// join).
	PriceUnit string
	// SystemGroupID is the admin-group permissions Phase B containment root
	// (migration v50): the id of the system-tier user_group this server
	// belongs to, "" for an ungrouped legacy server. A denormalized pointer
	// (no foreign key, opaque to routing), like NetbirdGroupIDs — a later
	// task (Task 3/4) consumes it for authorization; routing never reads it
	// (absent from the candidate join).
	SystemGroupID string
	// CertificateOverride is the per-server ACME opt-in/opt-out:
	// "" (follow cert_server_scope) / "include" / "exclude". Routing never reads
	// it (absent from the candidate join).
	CertificateOverride string
	// HTTPSSwitchOverride is the per-server https-auto-switch opt-in/opt-out
	// (P4): "" (follow cert_https_switch_mode) / "include" / "exclude". A
	// SINGLE 3-state column (not two booleans) so a global-mode flip can never
	// resurrect a stale opposite flag -- mirrors CertificateOverride exactly.
	// MEANING is mode-dependent (see httpsSwitchInScope): under "auto" this opts
	// a server OUT; under "selected" this opts a server IN. Routing never reads
	// it (absent from the candidate join).
	HTTPSSwitchOverride string
	// RuntimeMaxProcesses caps how many agent-managed runtime processes
	// (server_agent applications, migration 66, Task 3) may run concurrently
	// on this server. 0 = unlimited. Enforced by the agent-runtime-manager
	// admission logic (Task 6+); routing never reads it (absent from the
	// candidate join).
	RuntimeMaxProcesses int
	// ManagedRuntimeOnly restricts this server to agent-managed runtime
	// applications only, gating whether a non-runtime application may be
	// created on it (migration 66, Task 3; enforced in Task 6+). Routing
	// never reads it (absent from the candidate join).
	ManagedRuntimeOnly bool
	// NetbirdIP is the server's NetBird mesh address (migration 103), the
	// address an RPC cluster head reaches the server's members on over the
	// mesh. "" = unknown. Routing never reads it. Written only by the NetBird
	// state writes, never by UpdateAIServer.
	NetbirdIP string
	// LANAddress is the server's LAN address (migration 103) for cluster
	// networks that bypass NetBird. "" = none. Routing never reads it.
	LANAddress string
	// LANBindOnly makes a member listen on LANAddress only instead of every
	// interface (migration 103).
	LANBindOnly bool
	// LANSource says where the server's effective LAN address comes from
	// (migration 116): LANSourceAuto (derive it), LANSourceInterface (the
	// reported interface named by LANInterfaceID) or LANSourceManual
	// (LANAddress as typed). "" (a row written before migration 116) is read
	// as manual when LANAddress is set, else as auto. Routing never reads it.
	LANSource string
	// LANInterfaceID is the stable id of the chosen reported interface under
	// LANSourceInterface ("" otherwise).
	LANInterfaceID string
	// LANInterfaces is the agent-reported LAN interface list (migration 116): a
	// sanitized JSON array, "" = never reported, "[]" = reported empty. Written
	// only by UpdateServerLANInterfaces, never by UpdateAIServer.
	LANInterfaces string
	// Roles is what the server is for (migration 126): ServerRoleAI and/or
	// ServerRoleStorage in canonical order. nil/empty reads as [ai]. Set by
	// CreateAIServer and written afterwards only by UpdateServerRoles, never by
	// UpdateAIServer.
	Roles []string
	// RPCMemberEnabled offers the server as an automatic llama.cpp RPC
	// cluster member (migration 103).
	RPCMemberEnabled bool
	// RPCAllowedHeadGroups is the member side's consent (migration 103): an
	// opaque JSON array of user-group ids whose cluster heads may use this
	// server as a member. "[]" = none.
	RPCAllowedHeadGroups string
	// GPULegacyVendor is the vendor the empty GPU vendor stands for on this
	// server (migration 119, #434): set by every GPU-vendor backfill from the
	// first vendor-reporting hardware report (LegacyGPUVendor), and kept when
	// a later report carries no vendors, so a downgraded agent does not change
	// it. "" = never backfilled. Written by CreateAIServer and the backfill
	// writers, never by UpdateAIServer. Routing never reads it.
	GPULegacyVendor string
	// GPUVendorNote marks a server whose backfill rewrote legacy GPU rows on
	// a report listing more than one vendor, so the portal shows an
	// informational note until the operator dismisses it (migration 119).
	// Written like GPULegacyVendor. Routing never reads it.
	GPUVendorNote bool
	Provider      string
	Endpoint      string
	Status        string
	HealthStatus  string
	LastSeenAt    *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

const (
	VendorOpenAI    = "openai"
	VendorAnthropic = "anthropic"

	// OpenAI-compatible hosted providers (api-key only; reached through the
	// shared OpenAICompatibleClient against the account's own BaseURL). Their
	// endpoints and path prefixes are data in vendor_presets.go.
	VendorXAI        = "xai"
	VendorOpenRouter = "openrouter"
	VendorKilo       = "kilo"
	VendorGoogle     = "google"
	// VendorGoogleNative is a Google account served by the native Gemini
	// dialect. VendorGoogle ("google") remains the OpenAI-shim account.
	VendorGoogleNative     = "google_native"
	VendorOpenAICompatible = "openai_compatible"

	VendorAuthAPIKey       = "api_key"
	VendorAuthSubscription = "subscription"

	VendorAccountStatusActive         = "active"
	VendorAccountStatusDisabled       = "disabled"
	VendorAccountStatusNeedsReconnect = "needs_reconnect"

	// The vendor_accounts.share_level values (migration 91): how far an account
	// is shared beyond its owner. 'none' is the column DEFAULT, a private
	// account. The store keeps the value verbatim, like auth_type and status;
	// which transitions are allowed, and to whom, is the service layer's call.
	VendorShareLevelNone   = "none"
	VendorShareLevelShared = "shared"
	VendorShareLevelFull   = "full"
)

// VendorAccount is a per-user external AI vendor account ("Anbieter"): either a
// plain API key or a consumer-subscription OAuth connection. Credentials are
// SEALED (enc:/plain:); routing never decrypts them. Distinct from the
// provider-adapter "Provider*" constants and from AIServer.
type VendorAccount struct {
	ID          string
	OwnerUserID string
	Vendor      string // VendorOpenAI | VendorAnthropic | an OpenAI-compatible id (see vendor_presets.go)
	AuthType    string // VendorAuthAPIKey | VendorAuthSubscription
	Name        string
	Status      string // VendorAccountStatus*
	// APIKey holds the sealed API key when AuthType == api_key, else "".
	APIKey string
	// OAuthTokens holds the sealed JSON token blob when AuthType == subscription,
	// else "". Shape (plaintext, before sealing): {access, refresh, expires_at,
	// account_id, plan_type, scope}. See internal/vendorauth.TokenSet.
	OAuthTokens string
	// ModelPrefix is the optional per-account namespace for the account's gateway
	// model ids (migration 83): "" = none. The service validates it (printable
	// ASCII, no spaces, bounded length); the store keeps it verbatim.
	ModelPrefix string
	// BaseURL is the upstream ROOT url of an OpenAI-compatible account (no /v1 or
	// other path prefix — the client adds the preset's prefix). "" for the bespoke
	// openai/anthropic accounts. Set at create and immutable thereafter.
	BaseURL string
	// ShareLevel is how far the account is shared beyond its owner
	// (VendorShareLevelNone | VendorShareLevelShared | VendorShareLevelFull,
	// migration 91). It is read off the row by every reader and decides which of
	// the two write gates a non-owner can pass (portal.authorizeVendorAccountOperate
	// / authorizeVendorAccountCredential). Like the sibling AuthType and Status it is
	// a plain string the store keeps verbatim; the service validates transitions.
	// CreateVendorAccount ignores it: a new account is always 'none' (the column
	// DEFAULT), and the level changes only through UpdateVendorAccountShareLevel
	// and ClearVendorAccountSharing. UpdateVendorAccount never writes it either, so a
	// full-row write of a stale struct cannot revert a concurrent raise or downgrade.
	ShareLevel string
	// SystemGroupID is the containment root (migration 91): the parent system group
	// the account's management groups share while it is shared/full, "" while it is
	// private. Same write rules as ShareLevel -- UpdateVendorAccountSystemGroup and
	// ClearVendorAccountSharing only.
	SystemGroupID string
	// ShareUsageWithMembers is the owner's opt-in (migration 110) to let members who
	// reach this account through sharing also see its usage figures: the rate-limit
	// windows and spend in the portal (account page, member view and dashboard) and the
	// subscription's usage limits in Claude Code; the owner always sees them. Written only by
	// UpdateVendorAccountShareUsage and, for the initial value, by CreateVendorAccount
	// (the portal service defaults it to true for new accounts; the column default and
	// existing rows stay false). UpdateVendorAccount never writes it.
	ShareUsageWithMembers bool
	// DecisionEmulation is the owner's opt-in (migration 120, #380) to let tokens
	// that enable decision emulation answer the decision endpoints through this
	// OpenAI subscription account by emulating them on a chat model. Written only
	// by UpdateVendorAccountDecisionEmulation; CreateVendorAccount and
	// UpdateVendorAccount never write it, so a new account starts off.
	DecisionEmulation bool
	// AutoUsageRefresh is the owner's per-account switch (migration 122) that
	// lets the gateway pull the subscription's usage after a served request
	// (traffic-coupled, rate-spaced) to derive the vendor-cost share. Written
	// only by SetVendorAccountAutoUsageRefresh; CreateVendorAccount and
	// UpdateVendorAccount never write it, so a new account starts off.
	AutoUsageRefresh bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// VendorAccountPrice is one entry of an account's subscription price history
// (vendor_account_prices, migration 122): from ValidFrom on the subscription
// costs MonthlyPrice in Currency ("EUR" or "USD"). ManualFactor, when set, is
// the owner's own window-percent-per-USD figure replacing the derived one; nil
// means none.
type VendorAccountPrice struct {
	ID, AccountID string
	ValidFrom     time.Time
	MonthlyPrice  float64
	Currency      string // "EUR" | "USD"
	ManualFactor  *float64
	CreatedAt     time.Time
	CreatedBy     string
}

// VendorCreditReading is one spend reading the usage pull took for an account
// (vendor_account_credit_readings, migration 122), keyed by (AccountID, At).
type VendorCreditReading struct {
	AccountID             string
	At                    time.Time
	SpendUsed, SpendLimit float64
	SpendResetAt          *time.Time
}

// VendorAccountOperatePatch is a change to the OPERATE columns of a vendor account
// -- name, status and model_prefix, the only columns a co-manager of a `shared`
// account may change -- as UpdateVendorAccountOperateFields applies it: a nil field
// leaves its column alone, so the patch can never carry a credential column
// (api_key, oauth_tokens) or auth_type by construction. UpdatedAt is written as
// updated_at.
type VendorAccountOperatePatch struct {
	Name        *string
	Status      *string
	ModelPrefix *string
	UpdatedAt   time.Time
}

// VendorAccountModel is one model a vendor account serves: the public id a
// caller asks the gateway for (GatewayModel), the id sent to the vendor
// (UpstreamModel), the wire dialect used to reach it (APIFlavor, one of
// APIFlavorOpenAI / APIFlavorAnthropic) and the vendor's human-readable name for
// it (DisplayName, migration 83; "" when the vendor supplied none). The two ids
// coincide only for an account with no ModelPrefix: with a prefix GatewayModel is
// ModelPrefix + UpstreamModel, the resolver matches the request model against
// GatewayModel and always dispatches UpstreamModel upstream, so nothing may treat
// the two as interchangeable. (AccountID, GatewayModel) is the primary key.
type VendorAccountModel struct {
	AccountID     string
	GatewayModel  string
	UpstreamModel string
	APIFlavor     string
	DisplayName   string
}

// VendorAccountUsage is the latest rate-limit usage snapshot scraped from a
// vendor account's upstream responses (vendor_account_usage, one row per account,
// migration 82). The two percentages are NORMALIZED to a percent scale (0..100)
// across vendors (Anthropic reports a 0..1 utilization fraction, OpenAI/Codex a
// 0..100 used-percent); a value of -1 means UNKNOWN -- the header was absent or
// unparseable, deliberately distinct from a real 0% so the panel can show "n/a"
// rather than a false "0% used". The reset times are nil when the vendor sent no
// reset; CreditBalance is the vendor's raw credit string ("" when none). The
// scraper upserts this best-effort after a served request; a parse/store failure
// never faults the inference request.
//
// The Spend* fields and CreditStatus (migration 84, #195) carry the Business-plan
// spend control and the credit state the active Codex usage fetch reports; the
// passive header scrape never sets them. The vendor's amounts (SpendLimit,
// SpendUsed, SpendRemaining) are kept as the raw strings it sent, never parsed to
// a float, so the unit (SpendUnit, for example "credit") and the exact digits
// survive. They use the same unknown sentinels as the windows above: "" for a
// string, -1 for SpendUsedPct and nil for SpendResetAt. A writer building a
// snapshot that has no spend data MUST therefore set SpendUsedPct to -1 -- the
// zero value 0 is a KNOWN 0 % and would overwrite a stored percent in the merge.
type VendorAccountUsage struct {
	AccountID       string
	FiveHourPct     float64    // 0..100, or -1 = unknown (the five-hour / "primary" window)
	FiveHourResetAt *time.Time // when the five-hour window resets; nil = unknown
	WeeklyPct       float64    // 0..100, or -1 = unknown (the weekly / "secondary" window)
	WeeklyResetAt   *time.Time // when the weekly window resets; nil = unknown
	CreditBalance   string     // the vendor's raw credit-balance string; "" = unknown/none
	SpendUnit       string     // the unit of the spend-control figures (e.g. "credit"); "" = unknown
	SpendLimit      string     // the vendor's raw spend-control limit string; "" = unknown
	SpendUsed       string     // the vendor's raw spend-control used string; "" = unknown
	SpendRemaining  string     // the vendor's raw spend-control remaining string; "" = unknown
	SpendUsedPct    float64    // 0..100 share of the spend-control limit used, or -1 = unknown
	SpendResetAt    *time.Time // when the spend-control period resets; nil = unknown
	CreditStatus    string     // "unlimited" | "has_credits" | "none"; "" = unknown
	UpdatedAt       time.Time
}

// MergeVendorAccountUsage combines the stored usage snapshot (existing) with a
// freshly obtained one (incoming) so a partial reading never blanks a field the
// stored row already knows -- the rule every usage writer follows, so the passive
// header scrape and the active fetch cannot clobber each other. For each field the
// result takes incoming when incoming KNOWS it and keeps existing otherwise:
// FiveHourPct/WeeklyPct are known when >= 0 (-1 = unknown; a real 0 is known),
// FiveHourResetAt/WeeklyResetAt/SpendResetAt when non-nil, CreditBalance and the
// other string fields (SpendUnit, SpendLimit, SpendUsed, SpendRemaining,
// CreditStatus) when non-empty, SpendUsedPct when >= 0. AccountID and UpdatedAt
// always come from incoming (it is the newer observation of the same account).
// Pure: no I/O, and no unknown field is ever turned into a fabricated 0.
func MergeVendorAccountUsage(existing, incoming VendorAccountUsage) VendorAccountUsage {
	merged := incoming
	if incoming.FiveHourPct < 0 {
		merged.FiveHourPct = existing.FiveHourPct
	}
	if incoming.FiveHourResetAt == nil {
		merged.FiveHourResetAt = existing.FiveHourResetAt
	}
	if incoming.WeeklyPct < 0 {
		merged.WeeklyPct = existing.WeeklyPct
	}
	if incoming.WeeklyResetAt == nil {
		merged.WeeklyResetAt = existing.WeeklyResetAt
	}
	if incoming.CreditBalance == "" {
		merged.CreditBalance = existing.CreditBalance
	}
	if incoming.SpendUnit == "" {
		merged.SpendUnit = existing.SpendUnit
	}
	if incoming.SpendLimit == "" {
		merged.SpendLimit = existing.SpendLimit
	}
	if incoming.SpendUsed == "" {
		merged.SpendUsed = existing.SpendUsed
	}
	if incoming.SpendRemaining == "" {
		merged.SpendRemaining = existing.SpendRemaining
	}
	if incoming.SpendUsedPct < 0 {
		merged.SpendUsedPct = existing.SpendUsedPct
	}
	if incoming.SpendResetAt == nil {
		merged.SpendResetAt = existing.SpendResetAt
	}
	if incoming.CreditStatus == "" {
		merged.CreditStatus = existing.CreditStatus
	}
	return merged
}

// Service is a Service Account (Phase 1 service accounts): an autonomous
// principal that owns 0..N service tokens (api_tokens with kind="service"),
// managed like an AI-Server — created by an admin, then administered by its
// delegates (ServiceDelegate) or any admin/system-admin. Status reuses the
// same active/disabled vocabulary as AIServer.Status; a disabled service's
// tokens are all rejected at LookupBearer (no per-token edit needed).
type Service struct {
	ID          string
	Name        string
	Description string
	Status      string // ServerStatusActive | ServerStatusDisabled
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// SystemGroupID is the admin-group permissions Phase C containment root
	// (migration v52): the id of the system-tier user_group this service
	// belongs to, "" for an ungrouped legacy service. A denormalized pointer
	// (no foreign key, opaque to routing), mirroring AIServer.SystemGroupID —
	// a later task consumes it for authorization; routing never reads it.
	SystemGroupID string
}

// ServiceDelegate is one user delegated to manage a Service (service_delegates,
// composite primary key service_id+user_id — no own id). CanManageSettings is
// the delegate STAGE: false = Token-Delegate (tokens + read only), true =
// Full-Delegate (also name/description/status/allowlist/delegate-list/delete).
type ServiceDelegate struct {
	UserID            string
	CanManageSettings bool
}

// ResourceGroup is a management structure (Resource Groups Phase 1, spec
// 2026-08-11 — Task 2, migration v54): a named container linking, via two n:m
// join tables, the admin groups that may MANAGE it
// (resource_group_admin_groups, consumed by a later task) and the AI-servers
// that are MEMBERS of it (resource_group_servers). Status reuses the same
// active/disabled vocabulary as AIServer.Status/Service.Status.
type ResourceGroup struct {
	ID     string
	Name   string
	Status string // ServerStatusActive | ServerStatusDisabled
	// SystemGroupID is the containment root (mirroring AIServer.SystemGroupID /
	// Service.SystemGroupID): the id of the system-tier user_group this
	// resource group belongs to, "" for an ungrouped resource group. A
	// denormalized pointer (no foreign key, opaque to routing) — a later task
	// consumes it for authorization; routing never reads it.
	SystemGroupID string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ResourceGroupProvision is one "provisioned-for" target of a resource group
// (Resource Groups Phase 2 provisioning, migration v55, resource_group_provisions).
// Kind is one of the ProvisionKind* consts; TargetID is the id of a
// user-group / admin-group / user / service depending on Kind. There is no FK
// on TargetID (polymorphic, opaque to the store); a dangling target simply
// never matches.
type ResourceGroupProvision struct {
	Kind     string
	TargetID string
}

const (
	ProvisionKindUserGroup  = "user_group"
	ProvisionKindAdminGroup = "admin_group"
	ProvisionKindUser       = "user"
	ProvisionKindService    = "service"
)

type ServerTelemetry struct {
	ServerID       string
	ReportedAt     time.Time
	AgentVersion   string
	OS             string
	Arch           string
	CPULoad        float64
	RAMUsedBytes   int64
	RAMTotalBytes  int64
	GPUCount       int
	VRAMUsedBytes  int64
	VRAMTotalBytes int64
	ActiveRequests int
	QueueDepth     int
	LatencyMS      int
	ErrorRate      float64
	ProviderHealth string
	Capabilities   string
	RawSummary     string
	UpdatedAt      time.Time
}

// ServerHardware is the latest static hardware inventory reported by a server's
// ServerAgent (server_hardware). 1:1 per server, upsert-overwrite. ReportJSON is a
// validated canonical JSON blob of the agent's SystemReport, opaque to the store —
// it never contains serials, board/chassis UUIDs, or MAC addresses (privacy D4).
type ServerHardware struct {
	ServerID    string
	CollectedAt time.Time
	UpdatedAt   time.Time
	ReportJSON  string
}

// TelemetrySample is one rich per-server performance sample pushed by the
// ServerAgent. It is persisted (server_telemetry_samples) and fanned out live;
// distinct from ServerTelemetry (the single latest routing-scorer summary row).
type TelemetrySample struct {
	ServerID   string
	ReportedAt time.Time
	CPUUtilPct float64
	// CPUCores is per-core utilization %. Live-only: carried in the in-memory
	// perf ring + SSE + DTO, NOT persisted to server_telemetry_samples.
	CPUCores       []float64
	MemUsedBytes   int64
	MemTotalBytes  int64
	SwapUsedBytes  int64
	SwapTotalBytes int64
	Load1          float64
	Load5          float64
	Load15         float64
	ActiveRequests int
	QueueDepth     int
	GPUs           []GPUSample
	Net            []NetSample
	// CPUPowerW / SystemPowerW are best-effort, NULLABLE host-level power draw in
	// watts. Unlike CPUCores, these ARE persisted (server_telemetry_samples,
	// migration v28) so they appear in history windows. nil = not measured.
	CPUPowerW    *float64
	SystemPowerW *float64
	// CPUTempC is the best-effort, NULLABLE CPU package temperature (°C); nil = not measured.
	CPUTempC *float64
	// Disks is the per-volume capacity and I/O counters of the volumes holding
	// the agent's configured storage/install directories (disk_telemetry).
	// Persisted (migration 127); empty when the agent reports none.
	Disks []DiskSample
}

// DiskSample is one volume of a telemetry sample. Dirs holds only the wire kind
// names (storage_binaries, storage_models, install_binaries, install_models,
// storage_mirror), never paths. Volume is the mount point / drive, or
// "unresolved:<kind>" when the agent could not resolve it.
// ReadBytes/WriteBytes are cumulative device counters (nil = unknown);
// consumers derive rates.
type DiskSample struct {
	Volume     string   `json:"volume"`
	Dirs       []string `json:"dirs"`
	TotalBytes uint64   `json:"total_bytes"`
	FreeBytes  uint64   `json:"free_bytes"`
	ReadBytes  *uint64  `json:"read_bytes,omitempty"`
	WriteBytes *uint64  `json:"write_bytes,omitempty"`
}

// ServerAvailabilitySample is one point in a server's availability history: the
// derived health state + whether the ServerAgent was reporting at that time.
// Persisted (server_availability_samples); event-sourced by the health loop.
type ServerAvailabilitySample struct {
	ServerID       string
	ReportedAt     time.Time
	Health         string // routing.Health* value ("unknown" is valid; "" only pre-persist)
	ReachableCount int
	ActiveCount    int
	AgentReporting bool
	// NetbirdConnected is whether the server's linked NetBird peer was connected at
	// this time (the netbird_connected column, written by the sync loop, sampled by
	// the health loop). Constantly false for a server with no NetBird peer.
	NetbirdConnected bool
	// GapBefore is true when this sample's RAW predecessor was more than the gap
	// floor away in time (an observer gap — the gateway was not sampling). It is
	// set only on read by the reduction, never stored (no DB column).
	GapBefore bool
}

// BenchmarkRun is one benchmarked mapping's measured metrics from a single
// benchmark run, appended to the model_mapping_benchmarks history table (one row
// per benchmarked mapping per run). ServerID has no FK (the run survives server
// churn); the mapping FK cascade is enough. A non-empty Error records a failed
// measurement (the metric fields are then their zero "unknown" value).
type BenchmarkRun struct {
	ID                    string
	MappingID             string
	ServerID              string
	CreatedAt             time.Time
	GenTokensPerSecond    float64
	PromptTokensPerSecond float64
	LoadTimeMS            int
	ContextSize           int
	Error                 string
	// Kind is what the row records, one of:
	//   - "speed": a text speed run (the P3b default, and the value for a legacy row
	//     where the column is empty);
	//   - "capacity": a text capacity ramp;
	//   - "vision": the vision-acceptance probe (VisionCapable);
	//   - "vram": the VRAM benchmark (VRAMJSON);
	//   - "speech": the speech benchmark, which measures a mapping's output byte rate
	//     (TTFTMS, WallMS, RTF);
	//   - BenchmarkKindAudio ("audio"): the audio speed run of a speech or
	//     transcription mapping (TTFTMS, WallMS, RTF, LoadTimeMS and its
	//     AudioSpeedHistory in CapacityCurve);
	//   - BenchmarkKindAudioCapacity ("audio_capacity"): that mapping's audio
	//     concurrency ramp (its AudioCapacityHistory in CapacityCurve).
	Kind string
	// CapacityCurve is the row's kind-specific JSON: a CapacityReport for a
	// kind=="capacity" row, an AudioSpeedHistory for a BenchmarkKindAudio row, an
	// AudioCapacityHistory for a BenchmarkKindAudioCapacity row, and empty for
	// every other kind. The store treats it as an opaque string; the gateway
	// marshals it and the portal decodes it with the same types — mirroring how
	// `Error` is a plain column.
	CapacityCurve string
	// VisionCapable is the definitive vision-acceptance verdict for a kind=="vision"
	// row (false/unused for any other kind). An inconclusive vision run still writes
	// a row with VisionCapable=false and Error set — the caller distinguishes the two
	// via Error, mirroring how a failed speed row's metric fields are zero/unknown.
	VisionCapable bool
	// VRAMJSON is the raw JSON of a VRAM benchmark's per-GPU result for a
	// kind=="vram" row (empty for every other kind, and empty for a VRAM run
	// that reached no result at all — Error then says why). Its own column
	// (`vram_json`), NOT a second tenant of CapacityCurve: the store treats it
	// as an opaque string, the gateway marshals it and the portal decodes it,
	// exactly like CapacityCurve above.
	//
	// The row is EVIDENCE, never authority. Nothing in admission, scoring or
	// the launch spec reads it: `vram_measured_mb` stays agent-owned and
	// `vram_estimate_mb` operator-owned, and the operator applies a measured
	// number to their own field themselves (see the agent-runtime-manager
	// cross-cutting doc's ownership split).
	VRAMJSON string
	// TTFTMS, WallMS and RTF are the audio perf metrics of a kind=="speech" row
	// (migration 95, #263) and of a BenchmarkKindAudio row (#340), and are zero for
	// every other kind and for a run of either kind that failed or measured none of
	// them: zero is "not measured", and the SQL driver stores it as NULL (the
	// columns are nullable), so a real measurement is never confused with an
	// absent one. A measurement is never exactly zero -- the benchmarks round a
	// sub-millisecond time up to 1 -- so the two readings cannot collide.
	//
	// For a kind=="speech" row:
	//   - TTFTMS is the time from sending the synthesis request to the first byte
	//     of the response, in milliseconds. The speech benchmark's request does not
	//     stream, and audio.cpp answers a non-stream call only once the whole clip
	//     is synthesized, so this is close to the synthesis time itself, not the
	//     time to the first audio of a streamed call.
	//   - WallMS is the synthesis wall time in milliseconds: audio.cpp's own
	//     X-AudioCPP-Wall-Ms when it reported one, else the benchmark's measured
	//     elapsed time.
	//   - RTF is the real-time factor, wall time over the length of audio produced
	//     (below 1 is faster than real time): audio.cpp's own X-AudioCPP-RTF when it
	//     reported one, else WallMS over the WAV's duration.
	//
	// For a BenchmarkKindAudio row, the warm pass of the audio speed run:
	//   - TTFTMS is the time to the first output a client could use: the first
	//     audio of a streamed synthesis, the first transcript text of a live
	//     transcription, the whole answer of a one-shot synthesis or transcription;
	//   - WallMS is the time from the send to the end of the output;
	//   - RTF is WallMS over the length of the audio synthesized or transcribed.
	TTFTMS int64
	WallMS int64
	RTF    float64
}

// CapacityLevel is one concurrency level measured during a capacity ramp. Every
// ATTEMPTED level is recorded (including the one that tripped a stop-check, whose
// StopReason is set), so the history view can show why the ramp stopped.
type CapacityLevel struct {
	Concurrency               int     `json:"concurrency"`
	AggregateTokensPerSecond  float64 `json:"aggregate_tokens_per_second"`
	PerRequestTokensPerSecond float64 `json:"per_request_tokens_per_second"`
	MeanLatencyMS             int64   `json:"mean_latency_ms"`
	Successes                 int     `json:"successes"`
	Errors                    int     `json:"errors"`
	VRAMFreePct               float64 `json:"vram_free_pct,omitempty"`
	RAMFreePct                float64 `json:"ram_free_pct,omitempty"`
	RequestsDeferred          int     `json:"requests_deferred,omitempty"`
	RequestsProcessing        int     `json:"requests_processing,omitempty"`
	TotalSlots                int     `json:"total_slots,omitempty"`
	// StopReason is "" for a level that passed every check, else the name of the
	// signal that stopped the ramp at this level ("error"|"memory"|"queue"|"latency"|"slot_ceiling").
	StopReason string `json:"stop_reason,omitempty"`
}

// CapacityReport is the full result of a capacity ramp: the distilled headline
// scalars plus the per-level curve. It is JSON-serialized into
// BenchmarkRun.CapacityCurve for a kind=="capacity" history row.
type CapacityReport struct {
	MaxConcurrency               int             `json:"max_concurrency"`
	RecommendedConcurrency       int             `json:"recommended_concurrency"`
	GenTokensPerSecondAtCapacity float64         `json:"gen_tokens_per_second_at_capacity"`
	MemoryObserved               bool            `json:"memory_observed"`
	Levels                       []CapacityLevel `json:"levels,omitempty"`
}

// The Kind of the audio benchmark's history rows (#340): BenchmarkKindAudio for
// a speed run of a speech or transcription mapping, BenchmarkKindAudioCapacity
// for its concurrency ramp. A row of either kind carries its own figures as
// JSON in BenchmarkRun.CapacityCurve -- AudioSpeedHistory and
// AudioCapacityHistory, the one definition the gateway writes and the portal
// reads.
const (
	BenchmarkKindAudio         = "audio"
	BenchmarkKindAudioCapacity = "audio_capacity"
)

// AudioLevel is one level k of an audio concurrency ramp: k streams at once,
// and the slowest one's and the mean of their rates (seconds of audio per wall
// second), each the rate the ramp judged the stream by.
type AudioLevel struct {
	K         int     `json:"k"`
	MinRateX  float64 `json:"min_rate_x"`
	MeanRateX float64 `json:"mean_rate_x"`
}

// AudioSpeedHistory is a BenchmarkKindAudio row's CapacityCurve payload: the
// single-stream rate, the one speed figure the row has no column for (its time
// to first output, wall time, real-time factor and load time have theirs).
type AudioSpeedHistory struct {
	RateX float64 `json:"audio_rate_x"`
}

// AudioCapacityHistory is a BenchmarkKindAudioCapacity row's CapacityCurve
// payload: the ramp's pair -- the last good level and why the ramp stopped
// there, one of the AudioLimit* constants -- and its curve, one AudioLevel per
// level measured. A ramp that failed carries no limit, and then its count
// means nothing; with a limit the count is a result even at 0 (AudioMetrics).
type AudioCapacityHistory struct {
	RealtimeConcurrency int          `json:"audio_realtime_concurrency"`
	ConcurrencyLimit    string       `json:"audio_concurrency_limit,omitempty"`
	Curve               []AudioLevel `json:"audio_curve"`
}

// GPUSample is one GPU of a telemetry sample, persisted only inside the
// sample's JSON (no column of its own), so a sample stored before a field
// existed decodes it empty. Vendor is the GPU's vendor (GPUVendorNVIDIA,
// GPUVendorAMD, GPUVendorApple; "" from an agent that reports none) and Index
// its vendor-local index, so (Vendor, Index) is its GPUKey; PCIBusID is its
// PCI address as the agent reported it ("" when unknown).
type GPUSample struct {
	Vendor        string
	Index         int
	PCIBusID      string
	Name          string
	UUID          string
	UtilPct       float64
	MemUsedBytes  int64
	MemTotalBytes int64
	TempC         int
	VRAMTempC     int
	PowerW        float64
	FanPct        float64
}

type NetSample struct {
	Name    string
	RxBytes int64
	TxBytes int64
}

type RouteAffinity struct {
	ID         string
	APITokenID string
	UserID     string
	Model      string
	// ResolvedModel is the concrete member gateway model a group request was
	// pinned to (sticky/climb_up failover). Empty for a plain single-model pin
	// (Model then IS the resolved model). Used only by the model-group resolver.
	ResolvedModel string
	APIFlavor     string
	SessionID     string
	ApplicationID string
	ServerID      string
	// Instance is the instance of the mapping's spec the pin chose
	// (route_affinity.instance, migration 102), so a pinned client keeps
	// landing on the same process: k for the instance addressed `m#k`, and 0
	// both for instance 0 and for every non-replicable mapping -- the address
	// every pin meant before the column existed, which is why the zero value
	// needs no translation.
	Instance   int
	ExpiresAt  time.Time
	LastUsedAt time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// ModelGroup is a named priority-failover group offered to clients as a synthetic
// gateway model. Its members are gateway model names, walked in priority order.
type ModelGroup struct {
	ID               string
	GatewayModelName string // the client-facing name; offered as a model
	DisplayName      string
	Status           string // ServerStatusActive | ServerStatusDisabled
	FailoverMode     string // "sticky" | "climb_up"
	Traversal        string // "depth" | "breadth" | "round_robin" — subgroup expansion order
	CreatedAt        time.Time
	UpdatedAt        time.Time
	// LoadedOnly restricts selection to members with an already-loaded candidate,
	// so serving a request does not trigger a model load. When nothing is loaded
	// the restriction is dropped for that request (never a dead end).
	LoadedOnly bool
	// MemberOrder is how the group's members are ordered for the walk:
	// MemberOrderPriority (the manual order) or MemberOrderSpeed (fastest
	// effective generation speed first). Unknown values fail open to priority.
	MemberOrder string
	// ClimbSpeedMarginPercent is how much faster a member must be before a
	// SPEED-ordered climb_up leaves an available pin. Priority-ordered groups
	// ignore it (no fluctuating measurement is involved).
	ClimbSpeedMarginPercent int
	// MinTokensPerSecond is the minimum effective generation speed a candidate
	// must reach to count as available; 0 disables the floor. An unmeasured
	// candidate (0) never satisfies a floor.
	MinTokensPerSecond float64
	// MinSpeedFallback is what happens when no candidate reaches the floor:
	// MinSpeedFallbackError (ErrNoHealthyHost, 503) or MinSpeedFallbackIgnore
	// (retry without it).
	MinSpeedFallback string
}

const (
	MemberOrderPriority = "priority"
	MemberOrderSpeed    = "speed"

	MinSpeedFallbackError  = "error"
	MinSpeedFallbackIgnore = "ignore"

	// DefaultClimbSpeedMarginPercent is the shipped default margin.
	DefaultClimbSpeedMarginPercent = 20
)

// GroupMember is one ordered member of a ModelGroup: a gateway model NAME (loose
// reference, not a mapping id) and its priority (lower = higher priority / earlier
// failover). Visibility is NOT here — it lives on the model (ModelSetting).
type GroupMember struct {
	ID                string
	GroupID           string
	MemberGatewayName string
	Priority          int
	CreatedAt         time.Time
}

// ModelSetting is per-MODEL metadata keyed by the gateway model NAME (the logical
// model shown in the models list). Holds visibility now; extensible for more info.
type ModelSetting struct {
	GatewayModelName string
	Visibility       string // "shown" (default) | "hidden" | "locked"
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type AffinityKey struct {
	APITokenID string
	Model      string
	APIFlavor  string
	SessionID  string
}

type Application struct {
	ID                 string
	ServerID           string
	Type               string
	Port               int
	Scheme             string
	APIFlavors         []string
	Priority           int
	Weight             int
	TimeoutMS          int
	AffinityTTLSeconds int
	// AdmissionQueueTimeoutSeconds bounds how long an unpinned request -- or a pinned
	// one that needs a free live slot on this application's server, the one pinned
	// request that waits -- waits in the CP4 admission queue for a free concurrency slot
	// on this application's server. 0 = wait until the client aborts (no server-side
	// deadline).
	AdmissionQueueTimeoutSeconds int
	Status                       string
	AlwaysReachable              bool
	HealthCheckPath              string
	HealthCheckMode              string
	// HealthCheckIntervalSeconds is the per-application probe cadence. 0 means
	// "follow the system-wide health_check_interval_seconds setting" (and keep
	// following it as that setting changes); a value > 0 is a custom fixed cadence.
	HealthCheckIntervalSeconds int
	// ResponsesMode / MessagesMode are the per-application three-state endpoint
	// controls (design 2026-09-03) that replaced the native_responses /
	// native_messages booleans: for the Codex /v1/responses and Claude Code
	// /v1/messages endpoints respectively — EndpointModeDisabled (not served),
	// EndpointModeTranslate (translate to /v1/chat/completions, the old
	// native_*=false) or EndpointModePassthrough (proxy raw to the upstream's
	// native path, the old native_*=true). Whether the endpoint is served at all
	// also depends on the matching APIFlavors entry (see applicationServesEndpoint).
	ResponsesMode EndpointMode
	MessagesMode  EndpointMode
	// DecisionsMode / SystemOneMode are the per-application modes of the two
	// decision endpoints (migration 107, ADR-098, ADR-100): DecisionsMode (POST
	// /v1/decisions) is EndpointModeDisabled, Translate, Passthrough or
	// EndpointModeAuto; SystemOneMode (POST /v1/systemone) is EndpointModeAuto,
	// Passthrough, Translate or Disabled. A create defaults both to auto. The
	// store scan maps an empty stored value to auto for DecisionsMode and to
	// passthrough for SystemOneMode (a row written by an older binary, the
	// Phase 1 behavior; migration 107 backfilled existing rows the same way).
	// Whether the endpoint is served also depends on the decisions APIFlavors
	// entry (see applicationServesEndpoint).
	DecisionsMode EndpointMode
	SystemOneMode EndpointMode
	// LoadedModelsPath is an optional upstream endpoint path the gateway (and/or the
	// server-agent) polls to learn which model(s) are currently LOADED/RUNNING (e.g.
	// llama-swap "/running", llama.cpp "/props", "/v1/models"). Empty = not tracked.
	// LoadedModelsFormat selects the response parser: "" / "auto" (tolerant,
	// multi-shape), "openai" (/v1/models data[].id), "llama_swap" (/running),
	// "llama_cpp" (/props), "litellm" (LiteLLM /health), "sdcpp_models"
	// (stable-diffusion.cpp /sdapi/v1/sd-models).
	LoadedModelsPath   string
	LoadedModelsFormat string
	// ContextProbePath is an optional upstream path GET to learn context size
	// (llama.cpp /props); empty = off.
	ContextProbePath string
	// CapacityProbePath is an optional upstream path GET to learn the saturation
	// signal used by the capacity benchmark (llama.cpp /metrics Prometheus, or
	// /props|/slots JSON); empty = off.
	CapacityProbePath string
	// AppPathSuffix is an optional URL path segment appended to the origin (after
	// the server's ServerPathSuffix) when composing the reachable base URL. Empty = none.
	AppPathSuffix string
	// APIToken is the per-application upstream credential the gateway attaches to
	// every upstream call, stored SEALED (enc:/plain: envelope via capture.Cipher);
	// empty = none. Routing NEVER decrypts it — the sealed string only rides Target
	// to the cipher-holding layers (gateway *Server + app-health loop).
	APIToken string
	// APITokenHeader is an optional custom header name for APIToken; empty ⇒ the
	// default "Authorization: Bearer <token>".
	APITokenHeader string
	// BenchmarkScheduleEnabled / BenchmarkScheduleIntervalSeconds configure the P5
	// scheduled benchmark mode: when enabled, the health loop periodically re-runs
	// the model benchmark for this application's mappings on the given cadence
	// (0 = off / unset). OpportunisticMetricsEnabled turns on the P5 opportunistic
	// mode: an EWMA of gen/prompt tok/s derived from real usage events updates the
	// mappings' metrics (honoring metrics_locked). All default 0/false = feature OFF.
	BenchmarkScheduleEnabled         bool
	BenchmarkScheduleIntervalSeconds int
	OpportunisticMetricsEnabled      bool
	// ResponsesLiveTimingsEnabled is the operator's per-application opt-in to
	// asking a capable upstream for MID-STREAM timings on a passthrough
	// /v1/responses stream (migration 80). It is ORTHOGONAL to ResponsesMode,
	// not a fourth value of it: passthrough and telemetry are two axes, and an
	// unknown EndpointMode is served as translate by tryProxyNative's default
	// branch, so a fourth enum value would silently downgrade Codex traffic on a
	// rollback while a boolean defaulting off cannot. Default false = off, so an
	// upgrade changes no running deployment's behaviour. For a server_agent
	// mapping the RESOLVED RuntimeSpec's own copy of this field wins -- see
	// RuntimeSpec.ResponsesLiveTimingsEnabled and Resolver.targetFrom.
	ResponsesLiveTimingsEnabled bool
	// ProxyListenPort is the TLS port the agent's local proxy listens on for this
	// application (P4 gateway-guided HTTPS switch: the app's Port stays the local
	// plaintext upstream the gateway reaches directly; ProxyListenPort is the
	// separate TLS-terminating port the agent exposes and the gateway routes to
	// once the app is switched to proxied HTTPS). 0 = not yet assigned; the
	// gateway auto-assigns it (see AssignProxyListenPort) the first time the app
	// needs one. An operator may also set it explicitly (validated unique per
	// server, same as Port).
	ProxyListenPort int
	// ProxyExcluded is the operator's explicit opt-out from the gateway-guided
	// TLS proxy, orthogonal to Scheme: an excluded application is never given a
	// proxy listener and the gateway never changes its scheme -- the operator
	// runs it on http or https themselves. It is the first expression this
	// system has of "leave this application alone", which no combination of
	// (Scheme, ProxyListenPort) could state for a PLAIN-HTTP application.
	//
	// AUTHORITATIVE: this is the ONLY representation of that decision.
	// Migration 70 backfilled the retired implicit encoding (https with
	// ProxyListenPort == 0) into it, so no reader anywhere needs to consult
	// that encoding to learn participation.
	//
	// INVARIANT: ProxyExcluded == true implies ProxyListenPort == 0, enforced
	// at the end of the mutation block in portal CreateApplication and
	// UpdateApplication. That invariant is why ApplicationEndpoint,
	// activePortStrings, revertScopeExit and HTTPSSwitchUnreachableApps need no
	// knowledge of this field: each of them tests
	// scheme == "https" && ProxyListenPort != 0, which an excluded application
	// can never satisfy.
	ProxyExcluded bool
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

type ModelMapping struct {
	ID               string
	ApplicationID    string
	GatewayModelName string
	AppModelName     string
	Status           string
	// Per-mapping performance metrics used (in later phases) for server
	// selection. A zero value means "unknown": all metrics default to
	// 0/false/'' and no selection behavior depends on them in this phase.
	// Later phases populate them (measured or manually entered) and
	// MetricsSource / MetricsUpdatedAt record provenance.
	GenTokensPerSecond    float64    // generation throughput (tokens/s); 0 = unknown
	PromptTokensPerSecond float64    // prompt (prefill) throughput (tokens/s); 0 = unknown
	LoadTimeMS            int        // model load/swap time in ms; 0 = unknown
	ContextSize           int        // usable context window in tokens; 0 = unknown
	EnergyWhPerToken      float64    // per-token energy coefficient (watt-hours/token); 0 = unknown
	MetricsLocked         bool       // metrics are manually pinned (do not auto-overwrite)
	MetricsUpdatedAt      *time.Time // when the metrics were last set; nil = never
	MetricsSource         string     // provenance of the metrics (e.g. "manual"); '' = unknown
	// A CAPABILITY IS NOT A FIELD HERE. There is deliberately no IsMTP,
	// VisionCapable, LiveProgressSupport or Cap* on this struct: every
	// per-mapping capability verdict is a CapabilityRow in
	// model_mapping_capabilities, read through MappingCapabilities /
	// MappingCapabilitiesForMappings and keyed by CapabilityRowsByName.
	// Migration 79 dropped the eleven columns they used to be (see
	// migration79Up).
	//
	// The shape is not cosmetic; it is what the columns could not express:
	//
	//   - Three states, not a bool. A bool conflates "never probed" with
	//     "no", and the models list AND-aggregates vision fail-closed, so one
	//     unprobed mapping silently disabled a whole model's image
	//     attachment. Absence of a row IS unknown, so nothing has to encode
	//     it.
	//   - Per-capability PROVENANCE, not one mapping-wide MetricsSource every
	//     writer stamped over the last one's. That is what
	//     WritableCapabilityRows' precedence rank is built on, and what
	//     retired the mapping-wide vision SYNC rather than merely fixing it:
	//     with one source of truth per capability there is nothing to sync.
	//   - An OPEN vocabulary. cap_extra existed because the upstream set is
	//     open-ended (Ollama passes manifest-declared capabilities through
	//     unchanged); a row per name needs no escape hatch.
	//
	// Capabilities also sit OUTSIDE the MetricsLocked group this table
	// otherwise guards every automated writer with, which is the other reason
	// they are not simply renamed fields here: see
	// MappingStore.UpsertMappingCapabilities, which carries that argument.

	// Per-mapping concurrency-capacity metrics (later phases populate them).
	// 0 = unknown everywhere.
	MaxConcurrency               int     // max concurrent requests the model can serve; 0 = unknown
	RecommendedConcurrency       int     // recommended concurrent requests before throughput degrades; 0 = unknown
	GenTokensPerSecondAtCapacity float64 // aggregate generation throughput at MaxConcurrency (tokens/s); 0 = unknown

	// Per-mapping AUDIO performance metrics (migration 101, #340), the audio
	// counterpart of the text metrics above, for a mapping with the speech
	// (TTS) or transcription (ASR) capability. The audio benchmark's speed and
	// capacity runs write them through UpdateMappingAudioMetrics, under the
	// same MetricsLocked guard and stamping the same MetricsSource /
	// MetricsUpdatedAt as the text writers. They live on the mapping, not on a
	// running process, so routing and the scaler can read them whether or not
	// the model is loaded. 0 / "" / nil = unknown, except for the concurrency
	// ramp's count: it and AudioConcurrencyLimit are one result -- the last
	// level whose slowest stream still met the real-time threshold, and why
	// the ramp stopped there -- so they read together. With no limit, no ramp
	// has run and the count is unknown. Under AudioLimitPerformance the count
	// is a measured ceiling, so 0 means not real-time even with a single
	// stream: a ceiling of 0, which the scaler honours like any other. Under
	// AudioLimitResources or AudioLimitCap the ramp stopped before it found a
	// ceiling and the count is a lower bound, so 0 there means nothing could
	// be measured -- under AudioLimitResources the ramp's very first instance
	// start was refused -- never "not real-time".
	AudioRateX               float64    // audio seconds produced (TTS) or transcribed (ASR) per wall second, one stream; 0 = unknown
	AudioTTFAMS              int64      // time to the first audio (TTS) or first transcript text (ASR), ms; 0 = unknown
	AudioRealtimeConcurrency int        // the ramp's last good level: most concurrent streams whose slowest still met the real-time threshold; unknown only while AudioConcurrencyLimit is ""
	AudioConcurrencyLimit    string     // why that ramp stopped: AudioLimitPerformance (a measured ceiling) | AudioLimitResources | AudioLimitCap (the count is a lower bound); "" = no ramp yet
	AudioMetricsUpdatedAt    *time.Time // when an audio benchmark last wrote these; nil = never
	CreatedAt                time.Time
	UpdatedAt                time.Time
}

// LimitConfig is a principal's (a Service or a User — see PrincipalType*)
// optional rate/quota/budget limits (migration v41, principal_limits; Phase 2
// of the service-accounts work). Every field's zero value means "that
// specific limit is off": RateRequests<=0 disables the rate limit,
// RequestQuota<=0/RequestQuotaPeriod=="" disables the request quota,
// TokenQuota<=0/TokenQuotaPeriod=="" disables the token quota,
// CostBudget<=0/CostBudgetPeriod=="" disables the cost budget. A zero-value
// LimitConfig is therefore a full no-op (no limit enforced at all) — the
// convention every store implementation's PrincipalLimits(ok=false) return
// also satisfies (see Store.PrincipalLimits).
//
// TokenQuota is int64 (bigint column), not int, because a monthly token-quota
// threshold — and the UsageAggregateSince sum it is compared against — can
// exceed int32 (the int4-overflow lesson from server_telemetry's byte
// columns, migration4Up).
type LimitConfig struct {
	RateRequests       int
	RateWindowSeconds  int
	RequestQuota       int
	RequestQuotaPeriod string
	TokenQuota         int64
	TokenQuotaPeriod   string
	CostBudget         float64
	CostBudgetPeriod   string
	// VendorCostBudget is the admin vendor-cost budget (migration 123): the
	// principal's cost on vendor accounts per VendorCostBudgetPeriod, with a
	// VendorCostTolerancePct warning band above it. Zero = unset.
	VendorCostBudget         float64
	VendorCostBudgetCurrency string // "EUR" | "USD"
	VendorCostBudgetPeriod   string // LimitPeriod*
	VendorCostTolerancePct   float64
}

// VendorCostLimitScope says whom a VendorAccountCostLimit caps: each user of
// the account separately, or the account's total.
type VendorCostLimitScope string

const (
	VendorCostLimitPerUser VendorCostLimitScope = "per_user"
	VendorCostLimitTotal   VendorCostLimitScope = "total"
)

// VendorAccountCostLimit is one owner-set cost limit on a vendor account
// (migration 123, vendor_account_cost_limits; at most one row per scope).
type VendorAccountCostLimit struct {
	AccountID    string
	Scope        VendorCostLimitScope
	Amount       float64
	Currency     string
	Period       string
	TolerancePct float64
	UpdatedAt    time.Time
}

type AgentToken struct {
	ID           string
	ServerID     string
	SecretPrefix string
	LastUsedAt   *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// EffectiveHealthCheckIntervalSeconds resolves an application's probe cadence:
// its custom HealthCheckIntervalSeconds when set (> 0), otherwise the supplied
// system-wide default. The custom value is clamped to [min,max] so a stored or
// out-of-range value can never produce a degenerate cadence.
func EffectiveHealthCheckIntervalSeconds(app Application, systemDefault, minSeconds, maxSeconds int) int {
	if app.HealthCheckIntervalSeconds <= 0 {
		return systemDefault
	}
	if app.HealthCheckIntervalSeconds < minSeconds {
		return minSeconds
	}
	if app.HealthCheckIntervalSeconds > maxSeconds {
		return maxSeconds
	}
	return app.HealthCheckIntervalSeconds
}

// EffectiveAgentPresenceTimeoutSeconds resolves a server's agent-presence
// window: its custom AgentPresenceTimeoutSeconds when set (> 0), otherwise the
// supplied system-wide default. The custom value is clamped to [min,max] so a
// stored or out-of-range value can never produce a degenerate window.
func EffectiveAgentPresenceTimeoutSeconds(server AIServer, systemDefault, minSeconds, maxSeconds int) int {
	if server.AgentPresenceTimeoutSeconds <= 0 {
		return systemDefault
	}
	if server.AgentPresenceTimeoutSeconds < minSeconds {
		return minSeconds
	}
	if server.AgentPresenceTimeoutSeconds > maxSeconds {
		return maxSeconds
	}
	return server.AgentPresenceTimeoutSeconds
}

// EffectiveHealthCheckMode resolves an application's health-check mode,
// deriving it from the legacy AlwaysReachable bool when the mode is unset (empty
// string), so pre-mode rows keep their behaviour: always_reachable -> "always
// reachable", otherwise the health-path probe. New rows always store an explicit
// mode.
func EffectiveHealthCheckMode(app Application) string {
	switch app.HealthCheckMode {
	case HealthCheckModeAlwaysReachable, HealthCheckModeHealthPath, HealthCheckModeModelSync:
		return app.HealthCheckMode
	default:
		if app.AlwaysReachable {
			return HealthCheckModeAlwaysReachable
		}
		return HealthCheckModeHealthPath
	}
}

// AssignProxyListenPort resolves the TLS proxy-listen port for app. When app
// already has one (ProxyListenPort != 0) it is returned unchanged — the
// assignment is idempotent, so re-running it against an already-assigned
// application never reassigns or churns its port. Otherwise it picks the
// lowest port >= base that is not already used as ProxyListenPort by another
// application in serverApps (typically every application on app's server,
// e.g. from Store.ApplicationsByServer), so the result is unique per server.
// It does not persist anything; the caller writes the result back via
// UpdateApplication.
func AssignProxyListenPort(serverApps []Application, app Application, base int) int {
	if app.ProxyListenPort != 0 {
		return app.ProxyListenPort
	}
	taken := make(map[int]struct{}, len(serverApps))
	for _, other := range serverApps {
		if other.ID == app.ID {
			continue
		}
		if other.ProxyListenPort != 0 {
			taken[other.ProxyListenPort] = struct{}{}
		}
	}
	port := base
	for {
		if _, used := taken[port]; !used {
			return port
		}
		port++
	}
}

// joinURLPath appends path segments to a base origin, trimming each segment's
// surrounding slashes and dropping empties, so an origin + optional server/app
// suffixes compose into a clean base URL (no doubled or trailing slashes). Empty
// segments ⇒ the origin unchanged.
func joinURLPath(base string, segments ...string) string {
	out := strings.TrimRight(base, "/")
	for _, seg := range segments {
		seg = strings.Trim(strings.TrimSpace(seg), "/")
		if seg == "" {
			continue
		}
		out += "/" + seg
	}
	return out
}

// ApplicationEndpoint returns the reachable base URL for an application: the
// origin (scheme://domain:port) with the server's and application's optional path
// suffixes appended.
//
// P4 proxied-HTTPS branch: when the app is in proxied state -- Scheme "https"
// AND a non-zero ProxyListenPort (the gateway-guided auto-switch flipped it, see
// the switch reconcile) -- the reachable origin is the agent's TLS-terminating
// proxy listener (ProxyListenPort), NOT the plaintext upstream Port the gateway
// reaches directly in the http/normal-https cases. A normal https app
// (ProxyListenPort 0, its own TLS on Port) and an http app are unchanged.
func ApplicationEndpoint(server AIServer, app Application) string {
	scheme := app.Scheme
	if scheme == "" {
		scheme = "http"
	}
	port := app.Port
	if scheme == "https" && app.ProxyListenPort != 0 {
		port = app.ProxyListenPort
	}
	origin := fmt.Sprintf("%s://%s:%d", scheme, server.Domain, port)
	return joinURLPath(origin, server.ServerPathSuffix, app.AppPathSuffix)
}

// MappingCandidate is one routable path for a gateway model: an active model
// mapping, the application that serves it, and that application's server.
type MappingCandidate struct {
	Server      AIServer
	Application Application
	Mapping     ModelMapping
	// Instance is the index k of the mapping's instance this candidate
	// addresses: 0 for the mapping itself, k >= 1 for a running further
	// instance of a replicable spec (expandInstances). Every store read
	// yields instance 0.
	Instance int
	// InstanceCapable and InstanceParallelism are the instance view this
	// candidate was expanded from: whether its mapping runs instances on
	// this server, and how many requests one instance serves at once (at
	// least 1 when capable, 0 otherwise). expandInstances sets both on every
	// candidate of a capable mapping, instance 0 included, so the capacity
	// filter judges the same view the candidates came from without asking
	// the source again. Every store read yields false and 0.
	InstanceCapable     bool
	InstanceParallelism int
	// InstancePool is set on the candidate a selection returns: whether the pool
	// it was selected from held an instance candidate (Target.InstancePool).
	// Every store read and every candidate not yet selected yields false.
	InstancePool bool
	// LiveProgressSupport is the mapping's "live_progress" capability verdict
	// (model_mapping_capabilities, migration 78), filled by
	// ActiveMappingsForModel's joined query (SQL) or its MemoryStore mirror
	// from the same capability map, via LiveProgressSupportFromVerdict: "" for
	// no row (never determined), "supported" for a "yes" row, "unsupported"
	// for a "no" row -- the same vocabulary Target.LiveProgressSupport speaks.
	//
	// It sits on the CANDIDATE rather than on Mapping because "this came from
	// the join" is then a fact the TYPE carries instead of one a caller has to
	// remember. ModelMapping deliberately has no capability field of its own
	// (migration 79 dropped the columns they were), so a mapping loaded
	// through MappingByID -- which never joins the capability table -- cannot
	// present a plausible-looking but unpopulated verdict. Anything holding
	// only a ModelMapping has to ask for the rows explicitly
	// (MappingCapabilities), which is exactly the reminder the type is there
	// to give.
	//
	// targetFrom reads THIS field when building a Target from a
	// MappingCandidate, whether the candidate came from
	// ActiveMappingsForModel's join or from resolveAffinity, which issues its
	// own keyed MappingCapabilities read because its mapping comes from
	// MappingsByApplication and is therefore unjoined (see resolveAffinity's
	// comment).
	//
	// The benchmark path is the third producer of this verdict and does not
	// go through a MappingCandidate at all: internal/gateway's
	// benchmarkTargetFor reads the row itself
	// (Server.benchmarkLiveProgressSupport) and carries it on
	// benchmarkTarget. All three read the SAME row through the SAME
	// LiveProgressSupportFromVerdict, so none of them can drift into its own
	// spelling of "supported".
	LiveProgressSupport string
}

// LiveProgressSupportFromVerdict translates the "live_progress" capability
// row's Verdict ("yes" / "no" / absent) into the "" / "supported" /
// "unsupported" vocabulary that MappingCandidate.LiveProgressSupport,
// Target.LiveProgressSupport and wantsLiveProgress's three-layer rule speak:
// CapabilityYes -> "supported", CapabilityNo -> "unsupported", anything else
// -- in practice only "", an absent row -- -> "". It is the inverse of
// LiveProgressCapabilityVerdict above (which goes the other way, from the
// probe's support vocabulary to a row's verdict).
//
// Both ActiveMappingsForModel (SQL) and MemoryStore's mirror call this SAME
// function on their respective source of the verdict, which is what keeps
// the conformance suite's cross-driver comparison meaningful: a divergence
// in either implementation's plumbing would surface as a suite failure, not
// a difference in what this conversion itself does.
func LiveProgressSupportFromVerdict(verdict string) string {
	switch verdict {
	case CapabilityYes:
		return "supported"
	case CapabilityNo:
		return "unsupported"
	default:
		return ""
	}
}

// Certificate is one ACME-managed TLS certificate, keyed by its FQDN. Kind is
// "gateway" | "server" | "public"; ServerID is set only for "server". Status is
// "pending" | "active" | "error" | "skipped" — a non-active row carries no PEM
// and zero times, only the reason in LastError. KeySealed holds the private key
// in the shared enc:/plain: sealed form (never the raw key). NotBefore/NotAfter
// are PARSED FROM THE LEAF, never assumed. Routing never reads this type.
type Certificate struct {
	Domain       string
	Kind         string
	ServerID     string
	FullchainPEM string
	KeySealed    string
	Fingerprint  string
	// IssuerFingerprint is the SHA-256 of the signing root (hex), set only in the
	// self_signed mode. The reconcile compares it against the CURRENT CA to spot a
	// leaf that still belongs to a rotated-out root and re-issue it.
	IssuerFingerprint string
	NotBefore         time.Time
	NotAfter          time.Time
	IssuedAt          time.Time
	Status            string
	LastError         string
	AttemptCount      int
	NextAttemptAt     time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// The LAN address sources a server can resolve its LANAddress from.
const (
	LANSourceAuto      = "auto"
	LANSourceInterface = "interface"
	LANSourceManual    = "manual"
)

// ServerStore is AI-Server CRUD plus the cross-cutting per-server admin
// surfaces (owner list, admin-group links, system-group containment,
// certificate/https-switch overrides, energy config). NetBird peer-sync state
// lives in NetbirdStateStore; agent tokens live in AgentTokenStore.
type ServerStore interface {
	CreateAIServer(ctx context.Context, host AIServer) error
	// UpdateAIServer writes the server row from host, except netbird_ip,
	// lan_interfaces, roles, gpu_legacy_vendor and gpu_vendor_note: the mesh
	// address is written only by the NetBird state writes below
	// (UpdateServerNetbirdState, UpdateServerNetbirdLink,
	// ClearServerNetbirdIP), the reported interface list only by
	// UpdateServerLANInterfaces, the roles only by UpdateServerRoles and the
	// two GPU-vendor fields only by the GPU-vendor backfill writers, so a
	// full-row write from a stale read cannot bring an old value back.
	UpdateAIServer(ctx context.Context, host AIServer) error
	// UpdateServerLastSeen writes only last_seen_at and updated_at, the agent
	// telemetry heartbeat, so a sample cannot write back a row it read before
	// a concurrent portal save. An unknown id is ErrNotFound.
	UpdateServerLastSeen(ctx context.Context, id string, lastSeenAt, updatedAt time.Time) error
	AIServerByID(ctx context.Context, id string) (AIServer, error)
	AIServers(ctx context.Context) ([]AIServer, error)
	SetServerHealth(ctx context.Context, serverID, health string) error
	// UpdateServerEnergyConfig writes only the five per-server energy-config
	// columns (estimated_watts, idle_watts, price_per_kwh, pue, price_unit) — a
	// targeted UPDATE that touches only those columns, so it cannot race a
	// concurrent full-row write. An unknown id is ErrNotFound.
	UpdateServerEnergyConfig(ctx context.Context, id string, estimatedWatts, idleWatts, pricePerKwh, pue float64, priceUnit string) error
	DeleteAIServer(ctx context.Context, id string) error
	SetServerOwners(ctx context.Context, serverID string, userIDs []string) error
	ServerOwners(ctx context.Context, serverID string) ([]string, error)
	ServersByOwner(ctx context.Context, userID string) ([]AIServer, error)
	// UpdateServerSystemGroup writes only system_group_id — the admin-group
	// permissions Phase B containment root (migration v50) — with a targeted
	// UPDATE (only that one column), so it cannot race a concurrent full-row
	// write. An unknown id is ErrNotFound.
	UpdateServerSystemGroup(ctx context.Context, serverID, systemGroupID string) error
	// UpdateServerCertificateOverride writes only certificate_override (the
	// per-server ACME opt-in/opt-out). Unknown id -> ErrNotFound.
	UpdateServerCertificateOverride(ctx context.Context, id, override string) error
	// UpdateServerHTTPSSwitchOverride writes only https_switch_override (the
	// per-server https-auto-switch opt-in/opt-out, P4). Unknown id -> ErrNotFound.
	UpdateServerHTTPSSwitchOverride(ctx context.Context, id, override string) error
	// SetServerAdminGroup links serverID to groupID (a server_admin_groups
	// row). Idempotent (on-conflict-do-nothing on the (server_id, group_id)
	// unique pair, mirrors SetProjectGroup); a missing serverID or groupID is
	// ErrNotFound (FK violation).
	SetServerAdminGroup(ctx context.Context, serverID, groupID string) error
	// RemoveServerAdminGroup unlinks serverID from groupID. A no-op
	// (non-error) when the link does not exist.
	RemoveServerAdminGroup(ctx context.Context, serverID, groupID string) error
	// ServerAdminGroups lists every admin-group id linked to serverID,
	// ordered by created_at then group_id. Always non-nil, empty when none.
	ServerAdminGroups(ctx context.Context, serverID string) ([]string, error)
	// ServersByAdminGroups returns every server linked to ANY of groupIDs
	// (deduped by server id). An empty groupIDs returns an empty slice
	// without issuing a query.
	ServersByAdminGroups(ctx context.Context, groupIDs []string) ([]AIServer, error)
}

// LANInterfacesStore is the targeted write of the agent-reported LAN interface
// list.
type LANInterfacesStore interface {
	// UpdateServerLANInterfaces writes only lan_interfaces (a sanitized JSON
	// array, "[]" = reported empty) with a targeted UPDATE, so it cannot race a
	// concurrent full-row write. An unknown id is ErrNotFound.
	UpdateServerLANInterfaces(ctx context.Context, id, interfacesJSON string) error
}

// NetbirdStateStore is the set of targeted per-column UPDATEs that keep a
// server's NetBird peer-sync state (enabled flag, setup key, tracking group,
// peer id/domain, policy groups, provenance, ping opt-in/out) fresh without
// racing a concurrent full-row write.
type NetbirdStateStore interface {
	// UpdateServerNetbirdKey records the NetBird enabled flag + setup-key id +
	// tracking-group id for a server (a targeted UPDATE that touches only those
	// three columns), set when the setup key is created/regenerated. enabled is
	// always true from the create hook + enroll/regenerate path (so enrolling a
	// non-NetBird server flips the flag on).
	UpdateServerNetbirdKey(ctx context.Context, id string, enabled bool, setupKeyID, groupID string) error
	// UpdateServerNetbirdLink is the system-admin linkage editor: it sets the
	// NetBird enabled flag + peer id and RESETS netbird_connected and netbird_ip
	// (a targeted UPDATE), so a stale connection state or mesh address is not
	// shown until the sync loop re-confirms from the new peer id.
	UpdateServerNetbirdLink(ctx context.Context, id string, enabled bool, peerID string) error
	// UpdateServerNetbirdState writes the peer-synced server state — the domain
	// (from the peer's DNS name), the peer id, the peer's mesh IP, and the
	// connected flag — as a targeted UPDATE (only those four columns), so it
	// overwrites no other column. A full-row UpdateAIServer from an older read
	// can still write back the domain, peer id and connected flag (the next
	// sync pass restores them), never the mesh IP. An empty ip clears
	// netbird_ip.
	UpdateServerNetbirdState(ctx context.Context, id, domain, peerID, ip string, connected bool) error
	// ClearServerNetbirdIP empties only netbird_ip, for a server whose NetBird
	// flag was turned off (the peer sync no longer refreshes its address). An
	// unknown id is ErrNotFound.
	ClearServerNetbirdIP(ctx context.Context, id string) error
	// UpdateServerNetbirdGroups writes only netbird_group_ids — the opaque JSON
	// mirror of the peer's policy groups (a targeted UPDATE that touches only that
	// one column), so it cannot race a concurrent full-row or state write.
	UpdateServerNetbirdGroups(ctx context.Context, id, groupsJSON string) error
	// UpdateServerNetbirdPeerManaged writes only netbird_peer_managed — the
	// provenance flag marking a gateway-created NetBird peer (a targeted UPDATE that
	// touches only that one column), so it cannot race a concurrent full-row write.
	UpdateServerNetbirdPeerManaged(ctx context.Context, id string, managed bool) error
	// UpdateServerNetbirdPolicyOverride writes only netbird_policy_override — the
	// per-server policy opt-in/opt-out override (a targeted UPDATE that touches
	// only that one column), so it cannot race a concurrent full-row write.
	UpdateServerNetbirdPolicyOverride(ctx context.Context, id string, override string) error
	// UpdateServerNetbirdAllowPing writes only netbird_allow_ping — the per-server
	// flag letting the gateway ICMP-ping this server (a targeted UPDATE that touches
	// only that one column), so it cannot race a concurrent full-row write.
	UpdateServerNetbirdAllowPing(ctx context.Context, id string, allow bool) error
	// UpdateServerNetbirdPingExclude writes only netbird_ping_exclude (the per-server
	// ping opt-out). An unknown id is ErrNotFound.
	UpdateServerNetbirdPingExclude(ctx context.Context, id string, exclude bool) error
}

// AgentTokenStore manages the single ServerAgent bearer credential per server
// (agent_tokens: create/rotate, lookup by server, and the reverse hash lookup
// used to authenticate an inbound agent connection).
type AgentTokenStore interface {
	UpsertAgentToken(ctx context.Context, token AgentToken, secretHash string) error
	AgentTokenByServer(ctx context.Context, serverID string) (AgentToken, bool, error)
	DeleteAgentTokenByServer(ctx context.Context, serverID string) error
	LookupAgentToken(ctx context.Context, secretHash string) (serverID string, ok bool, err error)
}

// TelemetryStore holds the single latest routing-scorer summary row per
// server (ServerTelemetry) plus the latest static hardware inventory
// (ServerHardware). Historical per-sample series live in SampleStore.
type TelemetryStore interface {
	UpsertTelemetry(ctx context.Context, telemetry ServerTelemetry) error
	TelemetryByServer(ctx context.Context, serverID string) (ServerTelemetry, bool, error)
	UpsertServerHardware(ctx context.Context, hardware ServerHardware) error
	ServerHardwareByServer(ctx context.Context, serverID string) (ServerHardware, bool, error)
}

// SampleStore holds the two persisted, time-ranged sample histories: rich
// per-server performance samples (TelemetrySample) and derived
// health/availability samples (ServerAvailabilitySample). Both support a
// bounded window read and a prune-before-cutoff for retention.
type SampleStore interface {
	InsertTelemetrySample(ctx context.Context, sample TelemetrySample) error
	TelemetrySamples(ctx context.Context, serverID string, from, to time.Time, limit int) ([]TelemetrySample, error)
	PruneTelemetrySamples(ctx context.Context, before time.Time) error
	InsertServerAvailabilitySample(ctx context.Context, sample ServerAvailabilitySample) error
	ServerAvailabilitySamples(ctx context.Context, serverID string, from, to time.Time, limit int) ([]ServerAvailabilitySample, error)
	PruneServerAvailabilitySamples(ctx context.Context, before time.Time) error
}

// BenchmarkStore is the append-only history of benchmark runs
// (model_mapping_benchmarks) — speed, capacity-ramp, and vision-probe rows —
// keyed by mapping with retention pruning.
type BenchmarkStore interface {
	InsertBenchmarkRun(ctx context.Context, run BenchmarkRun) error
	BenchmarkRunsByMapping(ctx context.Context, mappingID string, limit int) ([]BenchmarkRun, error)
	PruneBenchmarkRuns(ctx context.Context, before time.Time) error
}

// AffinityStore is the sticky-routing pin (route_affinity): upsert on a
// successful resolve, read on the next request from the same
// token/model/session, and best-effort delete when a pin is stale.
type AffinityStore interface {
	UpsertAffinity(ctx context.Context, affinity RouteAffinity) error
	Affinity(ctx context.Context, key AffinityKey) (RouteAffinity, bool, error)
	DeleteAffinity(ctx context.Context, key AffinityKey) error
}

// ApplicationStore is CRUD for an AI-Server's applications (the per-app
// endpoint config: port/scheme, health-check mode, native-passthrough flags,
// upstream credential, and the P4 proxied-HTTPS listen port).
type ApplicationStore interface {
	CreateApplication(ctx context.Context, app Application) error
	UpdateApplication(ctx context.Context, app Application) error
	ApplicationByID(ctx context.Context, id string) (Application, error)
	ApplicationsByServer(ctx context.Context, serverID string) ([]Application, error)
	DeleteApplication(ctx context.Context, id string) error
}

// CapabilityRow is one (mapping, capability) verdict together with WHO
// established it and when -- the unit the model_mapping_capabilities table
// stores, one row per capability.
//
// Verdict is "yes" or "no" and nothing else: "unknown" is the ABSENCE of a
// row, not a third value. That is what makes the never-overwrite-with-unknown
// discipline structural instead of a convention every writer has to remember
// -- there is no empty verdict to accidentally write.
//
// Source names the writer, and it is what makes the operator's rule
// expressible at all: a probe must never overwrite a verdict a human or a
// real measurement established. See CapabilitySource* below and
// UpsertMappingCapabilities.
type CapabilityRow struct {
	Capability string
	Verdict    string
	Source     string
	CheckedAt  time.Time
}

// ModelMappingCacheRow is one cached payload about a mapping's model, the unit
// the model_mapping_cache table stores (migration 94, #251). It is a GENERAL
// per-mapping cache: the first consumer is the TTS voice list (CacheType
// "voices", ScopeKey "", one row per mapping), and a later consumer adds a new
// CacheType rather than a new table.
//
// The key is (MappingID, CacheType, ScopeKey). ScopeKey is "" for a payload
// that is simply "the mapping's X"; a consumer whose payload varies by some
// other axis (a locale, say) names that axis in it. Payload is opaque to the
// store -- each consumer owns its encoding (the voices cache stores JSON) -- and
// may be empty, which is a legitimate value: "fetched, and there is nothing to
// offer". UpdatedAt is the caller's clock reading of the write, kept so a
// reader can tell how stale a payload is; the store never stamps it.
//
// The cached facts are about the model the mapping pointed at when they were
// written, so the rows are dropped when ModelMapping.AppModelName changes (see
// MappingStore.UpdateMapping / UpdateMappingEditable) and cascade away with the
// mapping itself.
type ModelMappingCacheRow struct {
	MappingID string
	CacheType string
	ScopeKey  string
	Payload   string
	UpdatedAt time.Time
}

// ModelMappingCacheVoices is the cache type of a mapping's TTS voice list
// (#251): ScopeKey "", Payload a JSON array of voice names -- deduplicated and
// sorted, the exact strings the model's speech request takes in its "voice"
// field. The health loop writes it while the mapping's model is observed loaded
// (and only then), and the voice picker reads it, so the names stay on offer
// after the model is unloaded.
const ModelMappingCacheVoices = "voices"

// ModelMappingCacheOutputByteRate is the cache type of a mapping's speech output
// byte rate: ScopeKey "", Payload the PCM format rate as a decimal integer of bytes
// per second (sample rate x channels x bytes per sample, 88200 for a 44.1 kHz mono
// 16-bit model). It is the constant that turns the PCM bytes of a streamed speech
// response into audio seconds, read from the `fmt` chunk of a non-stream WAV answer
// (wavByteRateFromReader) and cached because a streamed response carries no header
// to read it from. It is not a throughput.
//
// An EMPTY payload is how a rate known to be stale is retired: when the health loop sees
// that the model behind the mapping changed (ModelMappingCacheOutputByteRateModel), it
// blanks the row, which ParseOutputByteRate reads as no rate, so the streamed call bills
// the honest audio_bytes until the speech rate benchmark writes the new one.
const ModelMappingCacheOutputByteRate = "output_byte_rate"

// ModelMappingCacheOutputByteRateModel is the cache type of the loaded-model identity
// a mapping's output byte rate was measured under: ScopeKey "", Payload the identity
// string the health loop observed when it started the speech rate benchmark (the model
// file audio.cpp's listing states for a static server, a fingerprint of the launch spec
// for an agent-launched child). It is a COMPANION to the rate, written beside it and
// never inside it: the rate's own payload stays the plain decimal the streamed relay's
// billing parses (ParseOutputByteRate), so a row of this type can never be mistaken for,
// or break the reading of, a rate.
//
// A rate is a property of the MODEL, and the app-model-name rename invalidation every
// cache row gets does not see a model swapped behind the same name. The health loop
// compares the identity it observes now with this row, and a difference re-derives the
// rate instead of letting the old one bill a different model. The benchmark writes it,
// and only after it wrote the rate it vouches for. It has no row for a rate a manual
// benchmark cached (which knows no identity); the health loop writes the identity it
// observes for such a rate, to adopt it, and writes it nowhere else.
const ModelMappingCacheOutputByteRateModel = "output_byte_rate_model"

// ParseOutputByteRate reads a ModelMappingCacheOutputByteRate payload: the decimal
// integer bytes per second, surrounding whitespace tolerated, and true only for a
// positive value that fits a uint32. Everything else -- an empty payload (how a rate
// known to be stale is invalidated), zero (the caller divides by it), a negative, a
// fraction, a unit suffix, a value past the range (strconv.ParseUint hands back its
// range maximum with the error, so the value is never trusted without the error check)
// -- is no rate: (0, false).
//
// It is the ONE definition of "a usable cached rate", shared by the streamed relay's
// billing read and the health loop's gate, so the two can never disagree about whether
// a mapping has one.
func ParseOutputByteRate(payload string) (uint32, bool) {
	rate, err := strconv.ParseUint(strings.TrimSpace(payload), 10, 32)
	if err != nil || rate == 0 {
		return 0, false
	}
	return uint32(rate), true
}

// ModelMappingCacheSpeechLanguage is the cache type of a mapping's speech `language`
// fact: ScopeKey "", Payload the JSON object {"accepts":<bool>,"default":"<code>"} that
// SpeechLanguagePayload writes. "accepts" is whether the audio.cpp model behind the
// mapping declares a `language` request param (its /v1/models `params` array has the
// entry), "default" is the value that entry declares ("" when it declares none, or when
// the model declares no param at all). The health loop writes it while the mapping's
// model is observed loaded (and only then), and the composer's language gate reads it,
// so the answer stays on offer after the model is unloaded -- the voices cache's shape.
//
// A reader sees exactly TWO states, not three: NO ROW is unknown (the model was never
// observed loaded, so the composer offers no control and the model speaks its own
// default), and a ROW is a known {accepts, default}, where accepts:false is a real "this
// model declares no language param". There is no empty-payload retire state, unlike the
// byte-rate cache: a rate is tied to a loaded-model identity that can change under the
// same name, but a language param is simply re-read on every loaded tick, so a fact is
// overwritten by the next loaded read and dropped with the rest of the mapping's cache
// rows when ModelMapping.AppModelName changes.
const ModelMappingCacheSpeechLanguage = "speech_language"

// speechLanguageFact is the persisted shape of a ModelMappingCacheSpeechLanguage
// payload. The key names are what every written row carries, so they are never renamed.
type speechLanguageFact struct {
	Accepts bool   `json:"accepts"`
	Default string `json:"default"`
}

// SpeechLanguagePayload builds the ModelMappingCacheSpeechLanguage payload for a model
// that does (accepts) or does not take a `language` request param, def being the
// default the model declares for it ("" for none). ParseSpeechLanguage reads it back
// exactly, the default included, for every valid-UTF-8 default (encoding/json replaces an
// invalid byte with U+FFFD): the pair is one persisted shape.
func SpeechLanguagePayload(accepts bool, def string) string {
	// A struct of a bool and a string cannot fail to marshal.
	b, _ := json.Marshal(speechLanguageFact{Accepts: accepts, Default: def})
	return string(b)
}

// ParseSpeechLanguage reads a ModelMappingCacheSpeechLanguage payload: the JSON object
// SpeechLanguagePayload writes, surrounding whitespace tolerated, and true only for an
// object that carries the "accepts" boolean (a missing "default" reads as ""). Everything
// else -- an empty payload, malformed JSON, trailing data, a non-object (an array, null),
// an object without "accepts" (which would otherwise read as a made-up "no"), a field of
// the wrong type -- is no fact: (false, "", false), which a reader treats exactly like a
// mapping that was never probed. A usable "no" is ok == true with accepts == false (its
// default may be non-empty), a different answer.
//
// It is the ONE definition of "a usable cached language fact", shared by every reader of
// the row (the composer's language gate, and any future one), so they can never disagree
// about whether a mapping has one.
func ParseSpeechLanguage(payload string) (accepts bool, def string, ok bool) {
	var fact struct {
		Accepts *bool  `json:"accepts"`
		Default string `json:"default"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(payload)), &fact); err != nil || fact.Accepts == nil {
		return false, "", false
	}
	return *fact.Accepts, fact.Default, true
}

// ValidateModelMappingCacheRow rejects a row that cannot be a meaningful cache
// entry: one without a cache type (nothing could ever read it back by type).
// Both UpsertModelMappingCache implementations call this exact function, so the
// drivers cannot diverge on what counts as a valid row. A missing mapping is
// not checked here -- that is the foreign key's job on the SQL drivers and a
// hand-rolled existence check on MemoryStore.
func ValidateModelMappingCacheRow(r ModelMappingCacheRow) error {
	if r.CacheType == "" {
		return fmt.Errorf("model mapping cache row: cache type must not be empty")
	}
	return nil
}

// Capability names. The vocabulary is deliberately OPEN -- an upstream may
// report capabilities this codebase has never heard of (Ollama passes
// manifest-declared names through verbatim), and those are stored and
// displayed as-is rather than dropped. These constants exist only for the
// capabilities the code itself reasons about.
//
// CapabilitySpeculationObserved is the odd one out, deliberately: every other
// name above is something a build or a manifest DECLARES, while this one is an
// OBSERVATION of a deployment that already served traffic -- a relayed
// completion whose own usage reported drafted tokens
// (inference.Usage.DraftTokens, llama.cpp's timings.draft_n), which is
// evidence that the endpoint behind that mapping runs speculative decoding.
// It is INFORMATION ONLY: nothing routes, scores or filters on it, and it is
// not CapabilityMTP above (a different proposition -- "the model ships an MTP
// head" -- which is display-only itself and no longer feeds routing either).
// Its verdict is structurally positive-only; CapabilitySourceLlamaCppTimings
// below carries the reason there is no honest "no" for it.
const (
	CapabilityVision              = "vision"
	CapabilityVideo               = "video"
	CapabilityAudio               = "audio"
	CapabilityTools               = "tools"
	CapabilityMTP                 = "mtp"
	CapabilityLiveProgress        = "live_progress"
	CapabilitySpeculationObserved = "speculation_observed"

	// CapabilityImage means the model GENERATES images. It is orthogonal to
	// CapabilityVision, which means the model ACCEPTS them, and the two can
	// co-occur. Never map one onto the other: advertising a generator as a
	// consumer fails far from its cause.
	//
	// The string is "image" rather than "image_generation" because that is what
	// already has live data -- cmd/gateway/app_health.go writes it verbatim as a
	// yes-row for every Extra name, migration 78 backfilled it, and the agent's
	// probe already pins it to generation. It also equals usage.BillingUnitImage,
	// so the capability and #70's billable unit speak one vocabulary.
	CapabilityImage = "image"

	// CapabilityImageEdit means the model may be the target of an image EDIT
	// (POST /v1/images/edits). Unlike every other name here it is DERIVED, not
	// probed: stable-diffusion.cpp serves /v1/images/edits for any model that
	// supports img_gen, so no upstream document can say which models edit and
	// "which models may edit" is a gateway policy. The effective capability is
	// ImpliedImageEdit -- image:yes AND NOT an operator image_edit:no row --
	// and that one function is what the routing gate, the unknown-model
	// redirect and the portal listing all read.
	//
	// The stored vocabulary around it is deliberately thin. An (image_edit, no)
	// row is the operator's opt-out and it is the ONLY row this name ever
	// needs; (image_edit, yes) is inert, because the derivation already says
	// yes wherever image does. Nothing in the gateway writes the name itself --
	// it is on the agent ingest's reserved list for that reason -- and "no row"
	// means "derive from image", not "unknown" (ImpliedImageEdit).
	CapabilityImageEdit = "image_edit"

	// CapabilitySpeech means the model SYNTHESISES speech: it may be the target
	// of POST /v1/audio/speech. It is orthogonal to CapabilityAudio above, which
	// means the model ACCEPTS audio as input, exactly as CapabilityImage is
	// orthogonal to CapabilityVision, and the two can co-occur. Never map one
	// onto the other: advertising a synthesiser as a consumer (or the reverse)
	// fails far from its cause.
	//
	// Unlike CapabilityImage the string does NOT coincide with the billable
	// unit (usage.BillingUnitAudioSecond is "audio_second"): a capability names
	// what a model can do, the unit names what a served request is metered in.
	CapabilitySpeech = "speech"

	// CapabilityTranscription means the model TRANSCRIBES audio to text: it may
	// be the target of POST /v1/audio/transcriptions. It is orthogonal to both
	// neighbours above -- CapabilityAudio (the model ACCEPTS audio as chat input)
	// and CapabilitySpeech (the model SYNTHESISES speech) -- and any of the three
	// can co-occur on one model. Never map one onto another: advertising a
	// transcriber as a synthesiser, or as a chat model that reads audio, fails
	// far from its cause.
	//
	// Like CapabilitySpeech the string does NOT coincide with the billable unit
	// (usage.BillingUnitAudioSecond is "audio_second"): the capability names what
	// a model can do, the unit names what a served request is metered in.
	CapabilityTranscription = "transcription"

	// CapabilityRealtime means the model may be the target of GET /v1/realtime,
	// the OpenAI Realtime WebSocket. It is orthogonal to CapabilityAudio,
	// CapabilitySpeech and CapabilityTranscription above: a realtime session
	// is a long-lived duplex conversation, not one synthesis or recognition,
	// and a model may do any of the four. Never map one onto another.
	//
	// The row is MANUAL ONLY. No upstream document says which models speak the
	// realtime protocol, so no probe source writes it; an operator states it
	// (realtime:yes), and the request routes only on that literal yes. It is
	// on the agent ingest's reserved list for that reason (a verdict an agent
	// reports under the name is dropped). The request also needs the
	// coarse openai_audio flavor on the application or spec, and the gateway
	// serves a session only through a server_agent whose agent declared
	// realtime_proxy.
	CapabilityRealtime = "realtime"

	// CapabilityTranscriptionStreaming means the model can answer a STREAMED
	// transcription: POST /v1/audio/transcriptions with stream=true. It refines
	// CapabilityTranscription rather than standing beside it, and it is the one
	// name here that does not gate a route: no request declares it required, so a
	// model without it is still a transcription candidate. What reads it is the
	// transcription handler, which relays stream=true as a stream only on a yes and
	// answers the buffered one-shot for a no and for no row at all -- the absence
	// is "unknown", and the handler's retry-buffered fallback covers a yes that
	// has gone stale.
	//
	// It is DERIVED from audio.cpp's /v1/models, the per-model mode field of the same
	// listing the speech and transcription verdicts come from
	// (CapabilitySourceAudioCppModels), and for an ASR model only: mode "streaming" is
	// a yes, "offline" a no, anything else no row. The name is the transcriber's, so a
	// model that does not transcribe (tts, clone, music) carries no row on it, not even
	// a no.
	//
	// Like CapabilityTranscription the string does not coincide with the billable
	// unit (usage.BillingUnitAudioSecond).
	CapabilityTranscriptionStreaming = "transcription_streaming"

	// CapabilitySpeechClone means the model synthesises speech only IN A REFERENCE
	// VOICE: audio.cpp's task "clon", whose synthesis needs a sample of the voice to
	// copy, which a text-only caller (the portal chat's speech picker above all) has
	// no way to supply. It refines CapabilitySpeech rather than standing beside it,
	// and like CapabilityTranscriptionStreaming it is a name that does not gate a
	// route: no request declares it required, so a clone model is still a speech
	// candidate for POST /v1/audio/speech and a model without the row is still
	// routed. What reads it is the portal's model listing, which folds it into a
	// per-model flag the chat speech picker uses to leave a clone model out on a
	// yes, and treats a no and no row at all alike -- the absence is "unknown",
	// never "needs a voice".
	//
	// It is DERIVED from audio.cpp's /v1/models, the per-model task field of the same
	// listing the speech and transcription verdicts come from
	// (CapabilitySourceAudioCppModels): task "tts" is a no and task "clon" a yes. Any
	// other task, none, or a model the listing does not name carries no row on it: a
	// model that does not synthesise speech has no answer on a speech refinement, not
	// even a no.
	//
	// Like CapabilitySpeech the string does not coincide with the billable unit
	// (usage.BillingUnitAudioSecond).
	CapabilitySpeechClone = "speech_clone"

	// CapabilitySpeechStreaming means the model can answer a STREAMED speech
	// synthesis: POST /v1/audio/speech with stream=true. It is the speech twin of
	// CapabilityTranscriptionStreaming and refines CapabilitySpeech the way that
	// one refines CapabilityTranscription: it does not gate a route (no request
	// declares it required, so a model without it is still a speech candidate), and
	// what reads it is the speech handler, which relays stream=true as a stream
	// only on a yes and answers the buffered one-shot for a no and for no row at
	// all -- the absence is "unknown", and the handler's retry-buffered fallback
	// covers a yes that has gone stale.
	//
	// It is DERIVED from audio.cpp's /v1/models, the per-model mode field of the same
	// listing the speech and transcription verdicts come from
	// (CapabilitySourceAudioCppModels), and for a SPEECH model only (task "tts" or
	// "clon"): mode "streaming" is a yes, "offline" a no, anything else no row. The
	// name is the synthesiser's, so a model that does not synthesise speech (asr,
	// music) carries no row on it, not even a no -- and an asr model's mode is the
	// CapabilityTranscriptionStreaming verdict, never this one.
	//
	// Like CapabilitySpeech the string does not coincide with the billable unit
	// (usage.BillingUnitAudioSecond).
	CapabilitySpeechStreaming = "speech_streaming"

	// CapabilitySpeechVoiceDesign means the model accepts a natural-language
	// description of the voice to synthesise ("a calm, deep male voice") in the
	// speech request's top-level instructions field: VOICE DESIGN. It refines
	// CapabilitySpeech the way CapabilitySpeechClone does and, like it, gates no
	// route: no request declares it required, so a model without it is still a
	// speech candidate for POST /v1/audio/speech, and the speech relay passes an
	// instructions field through whatever this verdict says. Two readers fold it
	// per model, each as a fail-closed AND: the portal's model listing, into the
	// flag the chat speech composer uses to show a voice-description field on a
	// yes, and the chat speech run (gateway.Server.speechRunVoiceDesign), which
	// forwards the thread's stored description upstream only when every offerable
	// speech mapping of the run's model says yes. Both treat a no and no row at
	// all alike -- the absence is "unknown", never "designable".
	//
	// It is only ever set MANUALLY by the operator: no probe writes it, since the
	// backend that consumes it (sglang_omni) has no capability probe (ADR-103). It
	// is therefore no reserved manual verdict either -- no writer owns a no, and an
	// absent row already reads as one.
	//
	// Like CapabilitySpeech the string does not coincide with the billable unit
	// (usage.BillingUnitAudioSecond).
	CapabilitySpeechVoiceDesign = "speech_voice_design"

	// CapabilityDecision means the model is a System One DECISION model: it
	// answers the decision endpoints (flavor APIFlavorDecisions). It says
	// nothing about chat: a mapping whose flavors are [decisions] only is kept
	// off every chat path (decisions-only), while one that also lists openai
	// stays a chat model too. It is orthogonal to every name above. Two
	// sources write it: the systemone_probe (CapabilitySourceSystemOneProbe),
	// the only one that may establish decision: no, and an operator's manual
	// yes, which the probe never overwrites. A manual (decision, no) and an
	// agent-reported row are both refused.
	CapabilityDecision = "decision"

	// CapabilityDecisionOpenAI means the upstream serves OpenAI's /v1/decisions
	// natively, so the gateway may pass a decisions request through rather than
	// translate it to System One. It is orthogonal to CapabilityDecision (a
	// model can answer System One without serving /v1/decisions and the
	// reverse). Its probe source is CapabilitySourceDecisionsProbe; an
	// operator's manual row wins like any other (ADR-098).
	CapabilityDecisionOpenAI = "decision_openai"

	// CapabilityAnyDecision is a DERIVED requirement, never a stored row name:
	// it is satisfied when the mapping answers either decision endpoint, i.e.
	// a yes on CapabilityDecision or on CapabilityDecisionOpenAI. See
	// capabilityRowsSatisfy.
	CapabilityAnyDecision = "any_decision"

	// CapabilityEmbedding means the model produces text EMBEDDINGS: it is a
	// vector encoder, not a generator. It is orthogonal to every name above (an
	// embedding model neither accepts images nor synthesises speech), and it is
	// one of the two names -- CapabilityRerank is the other -- that exist for the
	// model ROLE (DeriveRole): an embedding model is a distinct, protected role,
	// so that a chat model asking for room is not allowed to push the encoder a
	// RAG pipeline is waiting on out of memory.
	//
	// Unlike the audio names above it has NO dedicated writer: nothing here probes
	// for it. The verdict is the OPERATOR's, stated on the mapping form (a manual
	// row, rank 3), and it is deliberately on no reserved list -- neither the
	// portal's reservedManualVerdicts nor the agent ingest's
	// reservedAgentCapabilityNames -- because the open capability vocabulary
	// already stores it and there is no dedicated probe whose answer a manual "no"
	// could outrank. The one incidental source is Ollama: its /api/show capability
	// array names "embedding" for an embedding model, and the open Extra-name
	// pass-through writes any declared name verbatim as a yes row, so such a model
	// carries the verdict without the operator doing anything. It gates NO route:
	// the gateway serves no embeddings endpoint, so no request declares it
	// required, and what reads it is the listing's ModelDTO.Embedding and the role
	// derivation (DeriveRole).
	CapabilityEmbedding = "embedding"

	// CapabilityRerank means the model RERANKS: it scores query/document pairs
	// rather than generating text. It is CapabilityEmbedding's twin in every
	// respect above -- operator-stated (no dedicated probe, no reserved pair),
	// gating no route, read by ModelDTO.Rerank and by the role derivation, where
	// it makes the "reranker" role -- except that no upstream document this
	// codebase reads declares it the way Ollama declares "embedding", so in
	// practice it is operator-stated alone. The string is "rerank", the verb, to match the
	// capability names beside it ("transcription", "speech", "embedding"), which
	// name what a model DOES; the role it yields is the noun "reranker".
	CapabilityRerank = "rerank"
)

// Capability verdicts.
const (
	CapabilityYes = "yes"
	CapabilityNo  = "no"
)

// Capability sources. Precedence between them is a strict RANK
// (capabilitySourceRank), not a probe/not-probe split: manual outranks a
// benchmark, a benchmark outranks a probe, and a probe still overwrites its
// own or a migrated guess. manual and vision_benchmark are AUTHORITATIVE in
// the sense that no probe can ever outrank them; the probe sources remain
// overwritable by a later probe of the SAME rank, which is what lets a
// verdict re-establish itself after a build changes.
//
// CapabilitySourceLegacy marks a verdict inherited by migration 78 from a
// pre-78 column whose real origin is unknowable (is_mtp came from a NAME
// HEURISTIC or an operator; vision_capable's provenance was a mapping-wide
// string every writer overwrote). It ranks alongside a probe, deliberately:
// treating a guess as authoritative would freeze it in forever.
//
// CapabilitySourceOllamaAPIShow names the second probe in the vocabulary
// (#54): the agent's POST /api/show read of what Ollama DECLARES about a
// model, as opposed to the /props document a llama.cpp build serves. It is
// named as a constant so a row's provenance is a distinguishable fact
// rather than a plausible-looking lie -- an operator reading "llama_cpp_props"
// on a verdict that came from Ollama's manifest would be reading a false
// provenance, which is the one thing this column exists to prevent. It
// ranks 1 through capabilitySourceRank's DEFAULT branch (no rank-table
// entry, and none is wanted): a probe, never able to overwrite manual (3)
// or vision_benchmark (2), always able to repair its own drift (1 vs 1).
//
// Its verdicts are additionally one-directional at the SOURCE, a property no
// rank can express: Ollama's capability array is not exhaustive, so the
// detector behind this source can only ever produce "yes" or nothing at all
// (see server-agent's collector.detectOllamaCapabilities). A row with this
// source and verdict CapabilityNo could therefore not have come from that
// probe.
//
// CapabilitySourceLlamaCppTimings names the third probe-rank source: the
// `timings` object llama.cpp attaches to a completion it has just SERVED, read
// off relayed traffic rather than fetched (inference.Usage.DraftTokens carries
// timings.draft_n; the gateway writes the row from the request path). It is
// named for the document it read, exactly as llama_cpp_props and
// ollama_api_show are and for the same reason: an operator reading
// "llama_cpp_props" on a verdict that came from a served response's timings
// would be reading a false provenance. It too ranks 1 through
// capabilitySourceRank's DEFAULT branch (no rank-table entry, and none is
// wanted) -- never able to overwrite manual (3) or vision_benchmark (2),
// always able to repair its own drift (1 vs 1).
//
// Its one-directionality is stronger than ollama_api_show's above: not a
// detector's habit but the wire format itself. llama.cpp emits draft_n only
// under `if (n_draft_tokens > 0)`, so when speculation is off the key is
// ABSENT rather than 0 -- and absence is equally what a cache hit, a short
// completion, a stream without its usage chunk, an error, or any non-llama.cpp
// upstream produce. No wire state means "confirmed not speculating", so a row
// with this source can only ever carry CapabilityYes: a CapabilityNo on it
// could not have come from anywhere real, and would be a permanent false
// claim ranked as a probe verdict.
//
// CapabilitySourceSdcppCapabilities names the fourth probe-rank source:
// stable-diffusion.cpp's own capability document, GET /sdcpp/v1/capabilities,
// from whose supported_modes the CapabilityImage verdict is derived. It has
// two producers, each reading that document from where it can reach it: the
// gateway's health loop, for a stable_diffusion_cpp application
// (provider.SdcppCapabilitiesProber), and the agent's GET
// /sdcpp/v1/capabilities read of an sd-server child it launched (see
// server-agent's collector.ProbeSdcppVerdicts), which the gateway's agent
// ingest accepts under this source for CapabilityImage only. It is named for
// the document it read, exactly as the three above are and for the same
// reason. It too ranks 1 through capabilitySourceRank's DEFAULT branch (no
// rank-table entry, and none is wanted) -- never able to overwrite manual (3)
// or vision_benchmark (2), always able to repair its own drift (1 vs 1).
//
// What sets it apart is narrower than direction in general -- llama_cpp_props
// already writes a real "no" for vision, video, audio and tools -- and is
// specific to CapabilityImage: it is the only source that answers IMAGE in
// both directions. The only other probe that reports image at all is
// ollama_api_show (Ollama's "image" capability name, carried as an implicit
// yes), and that one cannot say no, because, as its paragraph above puts it,
// "Ollama's capability array is not exhaustive, so the detector behind this
// source can only ever produce 'yes' or nothing at all". supported_modes IS
// exhaustive -- the server lists every mode it serves -- so a document whose
// list lacks "img_gen" is a real CapabilityNo for image, not an absence. That
// makes it the first writer entitled to establish (image, no), the pair the
// portal's reservedManualVerdicts keeps out of an operator's hands so that a
// rank-3 manual "no" cannot outrank it forever. A document with NO
// supported_modes list at all is still no verdict: an absent list is not an
// exhaustive one.
//
// CapabilitySourceAudioCppModels names the fifth probe-rank source: audio.cpp's
// own model listing, GET /v1/models, from whose per-model task field the
// CapabilitySpeech, CapabilityTranscription and CapabilitySpeechClone verdicts are
// derived, and from whose mode field the CapabilityTranscriptionStreaming and
// CapabilitySpeechStreaming verdicts are. It is named for the document it read, like the sources above, and
// ranks 1 through capabilitySourceRank's DEFAULT branch for the same reason:
// never able to overwrite manual (3) or vision_benchmark (2), always able to
// repair its own drift (1 vs 1).
//
// It has two producers, each reading that listing from where it can reach it:
// the gateway's health loop, for an audio_cpp application (audioCppCapabilityRows
// in cmd/gateway), and the agent's own read of the /v1/models of an audio.cpp
// child it launched, which the gateway's agent ingest accepts under this source
// for the speech, transcription, transcription_streaming, speech_clone and
// speech_streaming rows only (and only when the gateway declares the
// capability_source_audiocpp feature).
//
// It is the sdcpp_capabilities source's twin in the one respect that matters:
// it is entitled to establish a "no" as well as a "yes", for each of its rows.
// The listing states each model's task, so a model it names with a task that
// does not serve a capability is a real CapabilityNo for that capability, not
// an absence (a tts or clone model is (speech, yes) with (transcription, no),
// an asr model the reverse, any other task no for both) -- while a model the
// listing does not name at all is still no verdict, because a missing entry
// says nothing about that model. The streaming row is the transcriber's own,
// so it exists for an asr model only (mode "streaming" a yes, "offline" a
// no, any other mode no row) and a model of any other task carries none, not
// even a no. The speech_clone row is the speech synthesiser's own, so it exists
// for a tts model (a no) and a clone model (a yes) only, and a model of any other
// task carries none, not even a no. The speech_streaming row is the speech
// synthesiser's twin of the streaming row, so it exists for a tts or clone model
// only (mode "streaming" a yes, "offline" a no, any other mode no row) and a model
// of any other task carries none, not even a no. It writes the speech,
// transcription, transcription_streaming, speech_clone and speech_streaming
// rows, and no other.
//
// CapabilitySourceStrataModels names the probe-rank source read from a Strata
// application's own model listing, GET /v1/models: an entry whose
// architecture.input_modalities lists "image" is a CapabilityVision yes. It
// writes that one row, and only ever a yes: a listing without "image" (or
// without the field) is no verdict, because nothing pins the modality list as
// exhaustive. Its one producer is the gateway's health loop, for a strata
// application without its own context probe path (recordListedModelInfos in
// cmd/gateway). It ranks 1 through capabilitySourceRank's DEFAULT branch like
// the sources above.
const (
	CapabilitySourceManual            = "manual"
	CapabilitySourceVisionBenchmark   = "vision_benchmark"
	CapabilitySourceLlamaCppProps     = "llama_cpp_props"
	CapabilitySourceOllamaAPIShow     = "ollama_api_show"
	CapabilitySourceLlamaCppTimings   = "llama_cpp_timings"
	CapabilitySourceSdcppCapabilities = "sdcpp_capabilities"
	CapabilitySourceAudioCppModels    = "audiocpp_models"
	CapabilitySourceStrataModels      = "strata_models"
	CapabilitySourceSystemOneProbe    = "systemone_probe"
	CapabilitySourceDecisionsProbe    = "decisions_probe"
	CapabilitySourceLegacy            = "legacy"
)

// capabilitySourceRank orders a capability row's source into the strict,
// total precedence WritableCapabilityRows enforces: the higher rank always
// wins a write, and an EQUAL rank is always overwritable -- a probe repairs
// its own drift; two sources of the same rank negotiate nothing between
// them.
//
//	3  CapabilitySourceManual             an operator's verdict.
//	2  CapabilitySourceVisionBenchmark    a real measurement -- an actual
//	                                      image sent to the actual
//	                                      upstream, an actual answer read
//	                                      back.
//	1  CapabilitySourceLlamaCppProps,     a probe: re-reads the same
//	   CapabilitySourceOllamaAPIShow,     document (llama.cpp's /props,
//	   CapabilitySourceLegacy,            Ollama's /api/show,
//	   CapabilitySourceLlamaCppTimings,   stable-diffusion.cpp's
//	   CapabilitySourceSdcppCapabilities, /sdcpp/v1/capabilities,
//	   CapabilitySourceAudioCppModels     audio.cpp's /v1/models) every
//	   or any unrecognised source         time, reads the timings llama.cpp
//	                                      put on a completion it just
//	                                      served, or replays a migrated
//	                                      heuristic. EVERY probe source
//	                                      ranks here, and so does an
//	                                      unrecognised one -- fail SAFE
//	                                      toward "treat it as a probe"
//	                                      rather than silently handing an
//	                                      unknown writer manual's immunity,
//	                                      which is also why none of
//	                                      ollama_api_show, llama_cpp_timings,
//	                                      sdcpp_capabilities and
//	                                      audiocpp_models needs a case of
//	                                      its own below.
//	0  no stored row at all               "unknown" -- see
//	                                      CapabilityRowsByName.
//
// WritableCapabilityRows is the primary caller -- a write is permitted iff
// rank(incoming) >= rank(current) -- but no longer the only one: since issue
// #79 MemoryStore.UpsertMappingCapabilities mirrors this ordering as its
// backstop, and the exported CapabilitySourceRank wrapper (just below) hands
// the same numbers to the SQL guard and the test that pins the two equal.
func capabilitySourceRank(source string) int {
	switch source {
	case CapabilitySourceManual:
		return 3
	case CapabilitySourceVisionBenchmark:
		return 2
	case CapabilitySourceLlamaCppProps, CapabilitySourceLegacy,
		CapabilitySourceSystemOneProbe, CapabilitySourceDecisionsProbe:
		return 1
	case "":
		return 0
	default:
		return 1
	}
}

// CapabilitySourceRank is the exported view of capabilitySourceRank, for the
// store's SQL upsert precedence guard (issue #79) and the test that pins the
// SQL CASE against this ordering. It is the SAME ordering
// WritableCapabilityRows enforces in Go; the SQL guard is the backstop for the
// interleaving that check-then-act cannot see.
func CapabilitySourceRank(source string) int { return capabilitySourceRank(source) }

// LiveProgressCapabilityVerdict maps the live-progress verdict vocabulary
// ("supported" / "unsupported", what provider.detectLiveProgressSupport
// produces and what the pre-78 live_progress_support column stored) onto the
// row model's own ("yes" / "no"), returning "" for anything else -- an older
// producer's empty string, or a value neither writer here recognises.
//
// The two vocabularies were never different facts, only different spellings,
// and the row model has exactly one: CapabilityYes or CapabilityNo, with
// "unknown" expressed by the ABSENCE of a row. Both probe write paths (the
// telemetry write-back in internal/gateway and the app-health pass in
// cmd/gateway) translate through this one function rather than each
// re-spelling the switch, so they cannot disagree about what "supported"
// means.
func LiveProgressCapabilityVerdict(support string) string {
	switch strings.TrimSpace(support) {
	case "supported":
		return CapabilityYes
	case "unsupported":
		return CapabilityNo
	default:
		return ""
	}
}

// CapabilityRowsByName keys a mapping's stored capability rows by capability
// name -- the shape every write path compares a fresh probe result against,
// and the memo shape the telemetry write-back folds its own writes back into.
// A capability with no row is simply absent from the map, so a zero-value
// lookup is "unknown": its empty Source is rank 0, below every real writer's,
// which is what makes a first-ever verdict always writable.
func CapabilityRowsByName(rows []CapabilityRow) map[string]CapabilityRow {
	out := make(map[string]CapabilityRow, len(rows))
	for _, r := range rows {
		out[r.Capability] = r
	}
	return out
}

// CapabilityRowsPlainTTS reports whether a mapping's stored capability rows say
// its model is a PLAIN text-to-speech one -- (speech, yes) and NOT
// (speech_clone, yes) -- the models whose voice list is a fixed set of names a
// speech request can ask for by name (#251). An absent row is unknown, so an
// unstated speech verdict is not tts, and an unstated or negative clone verdict
// does not exclude: only an affirmative one does (a clone model synthesises only
// in a reference voice it is handed, so it has no named voices to offer).
//
// It is the ONE definition of the plain-tts rule. The routing voice filter classifies a plain
// tts mapping by it (whatever its cache state) and, since #305, a clone model that has a voices
// cache row as well, so it no longer decides the filter alone. Since #301 it does not decide the
// voices cache or the portal's streaming gate either: the
// producers ask any speech model (CapabilityRowsSpeech), the readers offer a clone model's
// list too when it is non-empty, and the portal streaming and language gates use the offerable
// set (CapabilityRowsOfferableTTS). Since #306 the speech benchmark and its health-loop rate
// trigger use the offerable set as well, so a clone model with presets is benchmarked (with a
// preset voice) and then streams.
func CapabilityRowsPlainTTS(rows []CapabilityRow) bool {
	byName := CapabilityRowsByName(rows)
	return byName[CapabilitySpeech].Verdict == CapabilityYes &&
		byName[CapabilitySpeechClone].Verdict != CapabilityYes
}

// CapabilityRowsSpeech reports whether a mapping's stored capability rows say its
// model synthesises speech at all -- (speech, yes), clone or not (#301). An absent
// row is unknown, so an unstated speech verdict is not speech.
//
// It is the producer eligibility for the voices cache: a model that is a
// speech-synthesis one is worth asking for its voices, whether those are the fixed
// named voices of a plain tts model or the named presets a configured clone model
// ships. Unlike CapabilityRowsPlainTTS it does not exclude a clone model, because
// a clone model with named presets is offerable too.
func CapabilityRowsSpeech(rows []CapabilityRow) bool {
	return CapabilityRowsByName(rows)[CapabilitySpeech].Verdict == CapabilityYes
}

// CapabilityRowsOfferableTTS reports whether a speech model may be offered to a
// caller as one it can ask for by voice -- (speech, yes) and either NOT
// (speech_clone, yes), or it has a non-empty voice list to pick from (#301).
//
// hasNonEmptyVoices is the caller's answer to "does this model have at least one
// named voice on file": a plain tts model is offerable without it (it is not a
// clone, so an empty list is just a model that does not advertise its voices),
// while a clone model synthesises only in a reference voice it is handed, so it is
// offerable only once it has named presets to pick instead. An absent speech row
// is unknown, so an unstated speech verdict is never offerable.
//
// It is the reader rule for the voice picker, the language gate and the portal's
// streaming gate, and (#306) the target rule of the speech benchmark and its health-loop
// rate trigger, so every mapping the portal may stream is one whose rate can be benchmarked.
// CapabilityRowsPlainTTS keeps its narrower meaning -- reference-free named-voice
// tts -- and is not changed by this.
func CapabilityRowsOfferableTTS(rows []CapabilityRow, hasNonEmptyVoices bool) bool {
	byName := CapabilityRowsByName(rows)
	return byName[CapabilitySpeech].Verdict == CapabilityYes &&
		(byName[CapabilitySpeechClone].Verdict != CapabilityYes || hasNonEmptyVoices)
}

// WritableCapabilityRows answers the one question every capability writer --
// a probe, or the vision benchmark -- has to ask -- which of the verdicts I
// just determined may I actually write, given what is already on file -- and
// is the primary place that answer lives: it also decides what is worth writing
// at all (an unchanged verdict is skipped, so the write is not even issued).
// Pure: no I/O, no store access, table-testable on its own. Because its read
// and the write are separate store calls, the SQL upsert repeats the SAME
// rank(incoming) >= rank(current) guard inside its on-conflict as a backstop for
// the interleaving this check cannot see -- see capabilityRankCase and
// UpsertMappingCapabilities (issue #79). The Go rule and the SQL rule are pinned
// to the same ordering (CapabilitySourceRank) by a test.
//
// Three rules, in order:
//
//  0. ONE ROW PER CAPABILITY NAME: where reported names the same capability
//     twice, the FIRST occurrence decides and every later one is dropped --
//     whether or not the first was itself written. The capability vocabulary
//     is open on purpose (an upstream may report any name), so a reported
//     name CAN collide with one this code reasons about: Ollama's
//     manifest-declared capabilities literally include "vision", and
//     runtimeSampleCapabilityRows carries a dedicated live-progress verdict
//     beside an agent's open verdict list. Both producers therefore emit
//     their STRUCTURED verdicts first and their open-vocabulary ones after,
//     which is what makes first-wins mean "structured beats unstructured".
//     Before this rule, two rows for one capability both passed and both
//     reached the store, where the upsert loop's ordering made the last one
//     win -- the opposite outcome, arrived at by an emergent property of a
//     loop in another package rather than by a rule anyone had stated.
//
//  1. PRECEDENCE, the operator's rule and the reason this table carries a
//     per-row source at all: a write is permitted iff
//     capabilitySourceRank(incoming) >= capabilitySourceRank(current). Three
//     consequences fall out of that, and every existing caller relies on all
//     three:
//
//     - A probe (rank 1) against another probe's or a legacy row's rank-1
//     verdict is a TIE, and a tie is writable (>= holds at equality) -- so
//     a probe still repairs its own drift after a build changes, exactly
//     as before this rule was generalised from a boolean split.
//     - No stored row at all is rank 0, always lower than any incoming rank,
//     so a first-ever verdict from ANY source is always writable.
//     - The vision benchmark (rank 2) now loses only to a manual verdict
//     (rank 3) -- it still outranks and overwrites a probe or a legacy
//     row exactly as before. manual outranks everything, including the
//     benchmark, so an operator's verdict is permanent with no lock
//     needed at all -- see UpsertMappingCapabilities' own doc for what
//     this table has instead of metrics_locked.
//
//  2. CHANGE DETECTION: a write is dropped when the stored row already
//     agrees on BOTH the verdict and the rank -- i.e. there is nothing left
//     to record. This check runs only AFTER rule 1 permits the write, which
//     matters for one case worth stating rather than leaving a reader to
//     wonder: a benchmark verdict that AGREES with a stored MANUAL row never
//     reaches this rule at all, because rule 1 already blocked it. That
//     means it cannot refresh CheckedAt either. That is correct, not a gap:
//     the operator's row is the record, and a benchmark agreeing with it is
//     not a new measurement of anything the operator didn't already say.
//
//     Absent that interaction, this rule exists because a build capability
//     is stable by nature -- the same child build reports the same verdict
//     every second for its whole life -- so without it every telemetry
//     sample would drive one write per capability per mapping, forever, for
//     a value that cannot change short of an operator swapping the upstream
//     binary. That is why an EQUAL rank plus an equal verdict is dropped:
//     the row would be rewritten with the identical facts.
//
//     The rank is part of the comparison because it is itself a fact worth
//     recording, and one only a WRITE can change. A vision benchmark that
//     CONFIRMS a legacy or probe row's verdict is a real measurement of a
//     value only a document-reader had asserted before: leaving the row at
//     rank 1 would misattribute a measured verdict to a probe in the
//     per-capability tooltip, and -- worse -- leave the row overwritable by
//     the next probe, so a real measurement could still be talked over.
//     Comparing the verdict alone hid that upgrade behind an agreement.
//     This cannot reintroduce write amplification: a rank only ever RISES
//     for a given (mapping, capability), at most twice, and a repeat from
//     the same writer ties.
//
//     An ABSENT row has an empty verdict and rank 0, so a first-ever
//     verdict always passes this rule too.
//
// reported must already hold only the verdicts this writer actually
// determined, each with Verdict CapabilityYes or CapabilityNo and a
// non-empty Capability and Source: "unknown" is the ABSENCE of a row, so
// there is no empty verdict to express it with, and UpsertMappingCapabilities
// rejects a malformed row loudly (ValidateCapabilityRow) rather than
// half-writing a set. Projecting a writer's own answer shape onto rows --
// and dropping whatever it determined nothing about -- is each caller's own
// step, because only the caller knows what it reports and at what rank.
//
// Returns nil (not an empty slice) when nothing may be written, so a caller's
// len(rows) == 0 skips the store call entirely.
func WritableCapabilityRows(reported []CapabilityRow, stored map[string]CapabilityRow) []CapabilityRow {
	var out []CapabilityRow
	// rule 0's bookkeeping. Starts nil and is built on the first row, so a
	// nil or empty reported slice allocates nothing at all -- a nil map
	// reads as empty, which is exactly what "no name claimed yet" means.
	var seen map[string]struct{}
	for _, r := range reported {
		if _, dup := seen[r.Capability]; dup {
			continue // rule 0: the first occurrence of a name decides
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(reported))
		}
		seen[r.Capability] = struct{}{}
		cur := stored[r.Capability]
		incomingRank := capabilitySourceRank(r.Source)
		currentRank := capabilitySourceRank(cur.Source)
		if incomingRank < currentRank {
			continue // outranked -- e.g. a probe (rank 1) against a manual verdict (rank 3)
		}
		if cur.Verdict == r.Verdict && incomingRank == currentRank {
			continue // already on file at this rank, no write amplification
		}
		out = append(out, r)
	}
	return out
}

// ValidateCapabilityRow rejects a CapabilityRow that could not have come from
// a caller behaving correctly: an empty Capability or Source, or a Verdict
// that is neither CapabilityYes nor CapabilityNo. That is not a stricter rule
// than the type already documents -- CapabilityRow's own doc comment says
// "there is no empty verdict to accidentally write" -- it is what makes the
// claim true instead of aspirational.
//
// Both UpsertMappingCapabilities implementations call this exact function
// (rather than each re-stating the check), so the two drivers cannot drift
// apart. Every caller of UpsertMappingCapabilities is best-effort -- it logs
// an error and carries on -- so failing loudly here costs nothing, and a
// caller passing an empty Verdict/Capability/Source has a bug worth
// surfacing rather than hiding.
func ValidateCapabilityRow(r CapabilityRow) error {
	if r.Capability == "" {
		return fmt.Errorf("capability row: capability must not be empty")
	}
	if r.Source == "" {
		return fmt.Errorf("capability row %q: source must not be empty", r.Capability)
	}
	if r.Verdict != CapabilityYes && r.Verdict != CapabilityNo {
		return fmt.Errorf("capability row %q: verdict must be %q or %q, got %q", r.Capability, CapabilityYes, CapabilityNo, r.Verdict)
	}
	return nil
}

// MappingMetricsMask names which of a mapping's machine-owned metric columns a
// partial edit actually supplies. UpdateMappingEditable writes each column only
// when its flag is set, leaving the rest to their narrow probe/benchmark
// writers — so an operator config edit cannot revert a concurrently probed
// metric (issue #65). Any() reports whether any metric is supplied, which also
// gates whether metrics_source/metrics_updated_at are (re)stamped.
type MappingMetricsMask struct {
	GenTokensPerSecond           bool
	PromptTokensPerSecond        bool
	LoadTimeMS                   bool
	ContextSize                  bool
	EnergyWhPerToken             bool
	MaxConcurrency               bool
	RecommendedConcurrency       bool
	GenTokensPerSecondAtCapacity bool

	// The audio metrics (migration 101). AudioConcurrencyPair supplies
	// audio_realtime_concurrency and audio_concurrency_limit together: they are one
	// result (the count means nothing without the reason the ramp stopped), so they
	// are written as a pair or not at all, exactly as the benchmark writes them.
	AudioRateX           bool
	AudioTTFAMS          bool
	AudioConcurrencyPair bool
}

// Any reports whether the mask supplies at least one metric column.
func (m MappingMetricsMask) Any() bool {
	return m.GenTokensPerSecond || m.PromptTokensPerSecond || m.LoadTimeMS || m.ContextSize ||
		m.EnergyWhPerToken || m.MaxConcurrency || m.RecommendedConcurrency || m.GenTokensPerSecondAtCapacity ||
		m.AnyAudio()
}

// AnyAudio reports whether the mask supplies at least one audio metric column,
// which also gates whether audio_metrics_updated_at is (re)stamped and whether the
// writer validates the audio columns (ValidateMappingAudioMetrics) before it writes.
func (m MappingMetricsMask) AnyAudio() bool {
	return m.AudioRateX || m.AudioTTFAMS || m.AudioConcurrencyPair
}

// AudioMetrics is what one audio benchmark run measured, for
// UpdateMappingAudioMetrics: a speed run yields RateX and TTFAMS (and
// LoadTimeMS from a confirmed cold start), a capacity ramp yields
// RealtimeConcurrency and ConcurrencyLimit. A rate of 0, or a TTFA or load
// time of 0 or below, means "this run did not measure it" and keeps the
// stored column, so a speed-only run never erases the capacity figures and a
// capacity-only run never erases the speed ones. A negative or non-finite
// rate is no measurement any run yields, and ValidateAudioMetrics refuses
// the whole call.
//
// The ramp's two fields are one result and follow their own rule
// (RampMeasured): the level and the reason the ramp stopped there are written
// together or not at all. A ramp always reports why it stopped, so a
// non-empty ConcurrencyLimit is what marks a ramp result, and its
// RealtimeConcurrency counts even at 0: under AudioLimitPerformance the ramp
// found no good level and the model is not real-time even with one stream,
// under AudioLimitResources its first instance start was refused and nothing
// could be measured. Judging the count by its own sign instead would keep a
// stored count next to the new limit and stamp: a fresh-looking ceiling, or
// lower bound, that the latest ramp contradicts. ConcurrencyLimit is "" or
// one of the three stop reasons; ValidateAudioMetrics refuses anything else,
// wrapping ErrAudioMetricsInvalid.
type AudioMetrics struct {
	RateX               float64 // -> ModelMapping.AudioRateX
	TTFAMS              int64   // -> ModelMapping.AudioTTFAMS
	RealtimeConcurrency int     // -> ModelMapping.AudioRealtimeConcurrency, only together with ConcurrencyLimit
	ConcurrencyLimit    string  // -> ModelMapping.AudioConcurrencyLimit; "" or an AudioLimit* constant, non-empty marks a ramp result
	LoadTimeMS          int64   // -> ModelMapping.LoadTimeMS, the cold-start figure a text benchmark writes too
}

// The three reasons a concurrency ramp stops: the only non-empty values of
// AudioMetrics.ConcurrencyLimit and ModelMapping.AudioConcurrencyLimit
// (model_mappings.audio_concurrency_limit). Only AudioLimitPerformance -- a
// level fell below the real-time threshold -- makes the ramp's count a
// measured ceiling. The other two stop the ramp before it found one, so the
// count is a lower bound: AudioLimitResources because an instance start was
// refused (its neighbours held the room at that moment), AudioLimitCap
// because the spec's max_instances or the ramp's own cap was reached.
const (
	AudioLimitPerformance = "performance"
	AudioLimitResources   = "resources"
	AudioLimitCap         = "cap"
)

// ErrAudioMetricsInvalid is wrapped by every refusal of ValidateAudioMetrics
// and ValidateMappingAudioMetrics, so a caller can tell an audio figure no
// measurement could yield -- a request's fault, answered as a bad request --
// from a store failure with errors.Is.
var ErrAudioMetricsInvalid = errors.New("audio metrics invalid")

// ValidateAudioMetrics rejects a run that could not have come from a caller
// behaving correctly: a RateX that is not a finite number of 0 or more, or a
// ConcurrencyLimit that is neither "" (no ramp result) nor one of the three
// stop reasons. Both UpdateMappingAudioMetrics implementations call this
// exact function before they write anything, so the drivers cannot disagree
// about which strings are a limit, and audio_concurrency_limit only ever
// holds a value its readers -- the scaler and the portal -- know how to
// read. The call is refused rather than its bad half dropped, the rule
// ValidateCapabilityRow follows: the benchmark passes one of the constants
// and a rate it divided out of two positive durations, so anything else is a
// bug worth surfacing, and a broken producer's other figures are not worth
// storing either. An infinite rate in particular would pass the writers'
// "> 0" measured test, reach the column, and then fail every JSON encoding of
// the mapping that carries it.
func ValidateAudioMetrics(m AudioMetrics) error {
	if math.IsNaN(m.RateX) || math.IsInf(m.RateX, 0) || m.RateX < 0 {
		return fmt.Errorf("%w: rate must be a finite number of 0 or more, got %v", ErrAudioMetricsInvalid, m.RateX)
	}
	switch m.ConcurrencyLimit {
	case "", AudioLimitPerformance, AudioLimitResources, AudioLimitCap:
		return nil
	}
	return fmt.Errorf("%w: concurrency limit must be %q, %q or %q, got %q", ErrAudioMetricsInvalid,
		AudioLimitPerformance, AudioLimitResources, AudioLimitCap, m.ConcurrencyLimit)
}

// ValidateMappingAudioMetrics is ValidateAudioMetrics for a whole mapping
// row, the check the full-row writers (CreateMapping, UpdateMapping) make in
// every driver before they store one, so the audio columns hold only what
// UpdateMappingAudioMetrics itself could have written: a usable rate, a known
// limit, the ramp's count and limit as the one result they are -- a count
// beside the reason the ramp stopped, never a count without one, and never a
// negative level, which no ramp ends on -- and a TTFA and load time of 0 (not
// measured) or more. The narrow writer skips a negative TTFA or load time as
// "not measured"; a full row has no "keep the stored column" to fall back on,
// so it would store the figure, and is refused instead. Every refusal wraps
// ErrAudioMetricsInvalid.
func ValidateMappingAudioMetrics(m ModelMapping) error {
	if err := ValidateAudioMetrics(AudioMetrics{RateX: m.AudioRateX, ConcurrencyLimit: m.AudioConcurrencyLimit}); err != nil {
		return err
	}
	if m.AudioTTFAMS < 0 {
		return fmt.Errorf("%w: time to first audio must be 0 or more ms, got %d", ErrAudioMetricsInvalid, m.AudioTTFAMS)
	}
	if m.LoadTimeMS < 0 {
		return fmt.Errorf("%w: load time must be 0 or more ms, got %d", ErrAudioMetricsInvalid, m.LoadTimeMS)
	}
	if m.AudioRealtimeConcurrency < 0 {
		return fmt.Errorf("%w: realtime concurrency must be 0 or more, got %d", ErrAudioMetricsInvalid, m.AudioRealtimeConcurrency)
	}
	if m.AudioConcurrencyLimit == "" && m.AudioRealtimeConcurrency != 0 {
		return fmt.Errorf("%w: a realtime concurrency of %d needs the concurrency limit the ramp stopped at", ErrAudioMetricsInvalid, m.AudioRealtimeConcurrency)
	}
	return nil
}

// RampMeasured reports whether the run carries a concurrency-ramp result: a
// stop reason together with the level the ramp stopped at, 0 or more. Only
// then are the two written, and always as a pair, so the stored count and
// limit always come from the same ramp. A count without its reason, or a
// reason with a negative level no ramp can end on, is no ramp result and
// keeps both stored fields.
func (m AudioMetrics) RampMeasured() bool {
	return m.ConcurrencyLimit != "" && m.RealtimeConcurrency >= 0
}

// Measured reports whether the run measured anything at all -- a positive
// rate, TTFA or load time, or a ramp result (RampMeasured). A run that did not
// writes nothing, provenance included, the rule UpdateMappingBenchmarkMetrics
// applies to a text run.
func (m AudioMetrics) Measured() bool {
	return m.RateX > 0 || m.TTFAMS > 0 || m.RampMeasured() || m.LoadTimeMS > 0
}

// MappingStore is CRUD for model mappings (gateway model name -> app model
// name) plus the family of targeted, metrics_locked-respecting metric updates
// -- six writers: context probe, benchmark, opportunistic EWMA, capacity,
// audio benchmark and energy EWMA -- and the routing-candidate lookup
// (ActiveMappingsForModel).
//
// It also owns the per-capability child rows (model_mapping_capabilities,
// migration 78): one row per (mapping, capability) carrying the verdict, its
// SOURCE and when it was established, where the ABSENCE of a row is
// "unknown". Those are the only writers here that do NOT respect
// metrics_locked, because they record a capability rather than a metric --
// UpsertMappingCapabilities carries the full argument, and it is the one this
// table's capability columns and migrations 76/77/78 all cite. See
// CapabilityRow.
type MappingStore interface {
	// CreateMapping and UpdateMapping write the whole row, its audio columns
	// included, so both refuse a row ValidateMappingAudioMetrics refuses
	// before they write anything: those columns hold only what
	// UpdateMappingAudioMetrics could have stored.
	CreateMapping(ctx context.Context, mapping ModelMapping) error
	// UpdateMapping, like UpdateMappingEditable below, is one of the two
	// writers of app_model_name, and both drop the mapping's model_mapping_cache
	// rows (DeleteModelMappingCache) in the same atomic step when the stored
	// app_model_name differs from the incoming one: a cached payload describes
	// the model the mapping pointed at when it was written. A same-name update
	// leaves the cache alone, and an update the store refuses (missing mapping,
	// unknown application, name conflict) does not delete it either.
	UpdateMapping(ctx context.Context, mapping ModelMapping) error
	// UpdateMappingEditable writes a mapping's operator-editable columns
	// (application_id, gateway_model_name, app_model_name, status,
	// metrics_locked, updated_at) and only the machine-owned metric columns the
	// caller supplies in metrics — plus metrics_source/metrics_updated_at when
	// metrics.Any(). Every unsupplied metric column is left exactly as stored,
	// so a portal edit that carries a stale metric value can no longer revert a
	// concurrently probed one (issue #65). With an audio metric supplied
	// (metrics.AnyAudio) it also stamps audio_metrics_updated_at, and refuses
	// a mapping ValidateMappingAudioMetrics refuses (ErrAudioMetricsInvalid)
	// before it writes anything. ErrNotFound on a missing row. It
	// invalidates the mapping's cache rows on an app_model_name change exactly
	// as UpdateMapping above documents.
	UpdateMappingEditable(ctx context.Context, mapping ModelMapping, metrics MappingMetricsMask) error
	// UpdateMappingContextProbe sets a mapping's context_size + provenance from a
	// context probe, atomically and ONLY when metrics_locked is false (a no-op,
	// non-error, when the mapping is missing or locked). It touches only the three
	// columns, so it cannot clobber a concurrent edit of other fields.
	UpdateMappingContextProbe(ctx context.Context, id string, contextSize int, at time.Time) error
	// UpdateMappingBenchmarkMetrics sets a mapping's measured throughput + load time
	// from a benchmark run, atomically and ONLY when metrics_locked is false (a no-op,
	// non-error, when the mapping is missing or locked). A run writes only what it
	// measured: a value of 0 or below means not measured and keeps the stored column.
	// A call that measured nothing writes nothing, provenance included. Touches only
	// these three columns + provenance, so it cannot clobber a concurrent edit of
	// other fields.
	UpdateMappingBenchmarkMetrics(ctx context.Context, id string, genTPS, promptTPS float64, loadMS int, at time.Time) error
	// UpdateMappingOpportunisticMetrics EWMA-updates gen/prompt tok/s from a live sample,
	// atomically and ONLY when metrics_locked is false (no-op, non-error, when missing or
	// locked). A sample <= 0 leaves that column unchanged; a stored 0 is seeded by the first
	// positive sample. Stamps metrics_source="opportunistic" + metrics_updated_at.
	UpdateMappingOpportunisticMetrics(ctx context.Context, id string, genSample, promptSample, alpha float64, at time.Time) error
	// UpdateMappingCapacityMetrics sets a mapping's measured concurrency capacity + provenance
	// from a capacity benchmark, atomically and ONLY when metrics_locked is false (a no-op,
	// non-error, when the mapping is missing or locked). Touches only the 3 capacity columns +
	// provenance, so it cannot clobber a concurrent edit of other fields.
	UpdateMappingCapacityMetrics(ctx context.Context, id string, maxConcurrency, recommendedConcurrency int, genTPSAtCapacity float64, at time.Time) error
	// UpdateMappingAudioMetrics writes one audio benchmark run's measurements
	// (migration 101), the audio counterpart of UpdateMappingBenchmarkMetrics:
	// atomically and ONLY when metrics_locked is false (a no-op, non-error, when
	// the mapping is missing or locked). A run writes only what it measured: a
	// rate of 0, or a TTFA or load time of 0 or below, keeps the stored
	// column, and a positive LoadTimeMS also writes load_time_ms. The ramp's
	// count and limit are one result, written together -- a 0 included --
	// when the run carries one (AudioMetrics.RampMeasured) and both kept
	// otherwise, so the stored pair never mixes two ramps. A write is
	// stamped with metrics_source = source and with at in both
	// metrics_updated_at and audio_metrics_updated_at, like the text writers'
	// at; a call that measured nothing (AudioMetrics.Measured) writes
	// nothing, provenance included. A negative or non-finite rate, and a
	// limit other than "" and the three stop reasons, are refused with an
	// error wrapping ErrAudioMetricsInvalid before anything is written
	// (ValidateAudioMetrics), also for a missing or locked mapping. It
	// touches only those columns, so it cannot clobber a concurrent edit of
	// other fields.
	UpdateMappingAudioMetrics(ctx context.Context, mappingID string, m AudioMetrics, source string, at time.Time) error
	// ClearMappingAudioConcurrency forgets a mapping's audio ramp result: it
	// writes the pair back to unknown (count 0, limit ""), atomically and ONLY
	// when metrics_locked is false (a no-op, non-error, when the mapping is
	// missing or locked). Nothing else is touched, provenance included. The
	// portal calls it when an operator changes whether the mapping's launch
	// spec is replicable: a ramp of a replicable spec counts instances, any
	// other counts streams inside one process, so a result measured for the
	// other shape no longer says what it claims.
	ClearMappingAudioConcurrency(ctx context.Context, mappingID string) error
	// UpdateMappingEnergyEWMA EWMA-blends energy_wh_per_token from a live per-request
	// energy sample (watt-hours/token), atomically and ONLY when metrics_locked is
	// false (no-op, non-error, when missing or locked). A sample <= 0 leaves the
	// coefficient unchanged; a stored <= 0 coefficient is seeded by the first
	// positive sample. Stamps metrics_source="energy" + metrics_updated_at. Used by
	// the energy reconciler to calibrate a mapping's coefficient from measured
	// results (Tier 1 in the attribution engine).
	UpdateMappingEnergyEWMA(ctx context.Context, id string, sampleWhPerToken, alpha float64, at time.Time) error
	// MappingCapabilities lists one mapping's capability rows. An absent
	// capability is UNKNOWN and simply has no row.
	MappingCapabilities(ctx context.Context, mappingID string) ([]CapabilityRow, error)
	// MappingCapabilitiesForMappings is the BULK reader: one query for many
	// parents, keyed by mapping id. A mapping with no rows contributes no key.
	//
	// This repo has no other batch child-collection reader -- child collections
	// are N+1 loops in Go. This one is not gratuitous: the model-servers
	// listing already costs ~31 queries at the documented scale, and two
	// multipliers would turn a per-row capability read into a real cost -- the
	// SSE stream recomputes the entire listing on every loaded-registry
	// change, and the model-group endpoint calls the whole listing once per
	// group member.
	MappingCapabilitiesForMappings(ctx context.Context, mappingIDs []string) (map[string][]CapabilityRow, error)
	// UpsertMappingCapabilities writes rows, replacing any row for the same
	// (mapping, capability), atomically as one set -- a caller passing several
	// verdicts must never observe some of them applied and others not. The
	// caller (WritableCapabilityRows) is the PRIMARY precedence check and the
	// only one that skips an unchanged write; the store then repeats the same
	// rank(incoming) >= rank(current) guard as a BACKSTOP (see
	// capabilitySourceRank), so a rank-3 manual verdict committed between a
	// probe's read and its write is not overwritten by that probe (issue #79).
	// It rejects (ValidateCapabilityRow),
	// without writing anything, a row whose Verdict is neither CapabilityYes
	// nor CapabilityNo or whose Capability or Source is empty.
	//
	// UNLIKE every metric writer above it carries NO metrics_locked guard and
	// never touches MetricsSource / MetricsUpdatedAt, and this doc comment is
	// the canonical statement of why -- the argument migrations 76/77/78, both
	// probe write paths and the ModelMapping capability fields all cite.
	// metrics_locked exists so an operator can pin NUMBERS THEY ANSWER FOR --
	// throughput, context size -- against automation. A capability is not such
	// a number: pinning it could only ever produce a wrong answer, and unlike
	// a pinned throughput a wrong capability has an operational consequence --
	// the feature it gates silently stays off, with no visible reason, until
	// someone thinks to unlock a mapping's metrics. And because it is a
	// capability rather than a metric, writing one must not restamp the metrics
	// provenance columns; doing so would misattribute this mapping's
	// throughput figures to a capability probe.
	//
	// What an operator gets INSTEAD of that lock is provenance, and it is a
	// strictly better trade: a row whose source is CapabilitySourceManual
	// outranks every other source (capabilitySourceRank) and so is never
	// overwritten by anything -- not a probe, and not the vision benchmark's
	// CapabilitySourceVisionBenchmark either, which itself outranks a probe
	// but not an operator. That is a per-capability guarantee rather than a
	// mapping-wide switch over numbers -- which is the whole reason the
	// pre-78 columns needed the lock argument in the first place -- and unlike
	// that lock it needs no separate flag: it falls out of provenance alone.
	//
	// An unknown mappingID is NOT the benign no-op every 0-rows-affected
	// write elsewhere in this file promises: model_mapping_capabilities.
	// mapping_id carries a real `references model_mappings(id) on delete
	// cascade` (migration 78), enforced on both SQL drivers (SQLite runs
	// with foreign_keys=ON), so this insert fails with a foreign-key
	// violation. MemoryStore mirrors that with its own hand-rolled
	// existence check (ErrNotFound), the same convention its sibling
	// mapping-child writers (UpsertRuntimeSpec, InsertBenchmarkRun) already
	// use -- silently fabricating a capabilities entry for a mapping that
	// does not exist was a driver divergence, not a considered choice, and
	// is fixed rather than merely documented. In practice this is reachable
	// only via a TOCTOU (the mapping is deleted between a caller's resolve
	// step and this write); every current caller is best-effort, so the
	// failure surfaces as one log line and never rejects the request or
	// telemetry sample that triggered it.
	UpsertMappingCapabilities(ctx context.Context, mappingID string, rows []CapabilityRow) error
	// DeleteMappingCapability returns one capability to UNKNOWN. Deleting a
	// row is how "not determined" is expressed -- the state the pre-78 bool
	// columns could not represent.
	DeleteMappingCapability(ctx context.Context, mappingID, capability string) error
	// MappingReasoning returns the reasoning levels a mapping offers
	// (migration 125). ok is false when the mapping has no row (automatic: not
	// probed yet, or the operator reset it); a row with empty Levels is the
	// operator's explicit "no reasoning".
	MappingReasoning(ctx context.Context, mappingID string) (ReasoningSetting, bool, error)
	// MappingReasoningForMappings is the bulk reader, keyed by mapping id; a
	// mapping without a row contributes no key. Chunked like
	// MappingCapabilitiesForMappings.
	MappingReasoningForMappings(ctx context.Context, mappingIDs []string) (map[string]ReasoningSetting, error)
	// UpsertMappingReasoning validates rs (ValidateReasoningSetting) and its
	// source (ValidateReasoningSource: manual or llama_cpp_props) and writes it, replacing the mapping's row only when
	// CapabilitySourceRank(rs.Source) >= the stored source's rank, so a probe
	// never overwrites a manual row. The guard sits inside the write (a
	// backstop for the interleaving a caller's read-then-write cannot see),
	// and a refused write is a silent no-op. An unknown mappingID fails (FK on
	// SQL, ErrNotFound on memory), like UpsertMappingCapabilities.
	UpsertMappingReasoning(ctx context.Context, mappingID string, rs ReasoningSetting) error
	// DeleteMappingReasoning removes the row ("automatisch"); deleting an
	// absent row is a benign no-op.
	DeleteMappingReasoning(ctx context.Context, mappingID string) error
	// UpsertModelMappingCache writes one cache row (migration 94, #251),
	// replacing any row for the same (mapping, cache type, scope key) in place.
	// The row is validated (ValidateModelMappingCacheRow) before anything is
	// written. An unknown MappingID is NOT a benign no-op: model_mapping_cache.
	// mapping_id carries a real `references model_mappings(id) on delete
	// cascade`, so the write fails with ErrNotFound on every driver (the SQL
	// drivers classify the foreign-key violation, MemoryStore does a hand-rolled
	// existence check) -- the same no-fabricated-orphan convention as
	// UpsertMappingCapabilities, whose doc carries the argument. In practice
	// this is reachable only via a TOCTOU (the mapping deleted between a
	// caller's resolve step and this write). The caller supplies UpdatedAt; the
	// store does not stamp it.
	UpsertModelMappingCache(ctx context.Context, row ModelMappingCacheRow) error
	// ModelMappingCache lists one mapping's cache rows of one cache type,
	// ordered by scope key. A mapping with no such rows yields an empty
	// (non-nil) slice -- nothing cached is simply nothing cached, not an error.
	ModelMappingCache(ctx context.Context, mappingID, cacheType string) ([]ModelMappingCacheRow, error)
	// ModelMappingCacheForMappings is the BULK reader for one cache type: one
	// query per chunk of ids instead of one per mapping, keyed by mapping id,
	// each mapping's rows ordered by scope key. A mapping with no rows
	// contributes NO key. Repeated ids are read once. The listing endpoints are
	// the intended caller (every mapping of a listing at once), which is the
	// same reason MappingCapabilitiesForMappings exists.
	ModelMappingCacheForMappings(ctx context.Context, mappingIDs []string, cacheType string) (map[string][]ModelMappingCacheRow, error)
	// DeleteModelMappingCache removes every cache row of one mapping, whatever
	// its cache type. Deleting where there is nothing is a benign no-op. This is
	// the explicit form of what UpdateMapping/UpdateMappingEditable do on an
	// app_model_name change and what the FK cascade does when the mapping goes.
	DeleteModelMappingCache(ctx context.Context, mappingID string) error
	MappingByID(ctx context.Context, id string) (ModelMapping, error)
	MappingsByApplication(ctx context.Context, applicationID string) ([]ModelMapping, error)
	MappingsByServer(ctx context.Context, serverID string) ([]ModelMapping, error)
	DeleteMapping(ctx context.Context, id string) error
	ActiveMappingsForModel(ctx context.Context, gatewayModel string, apiFlavor string) ([]MappingCandidate, error)
}

// ModelGroupStore is model groups (migration v22 — a named priority-failover
// group offered as a synthetic gateway model, with its ordered GroupMember
// list) plus per-model settings (currently just visibility) keyed by gateway
// model name.
type ModelGroupStore interface {
	// Model groups (migration v22). A group is offered as a synthetic gateway
	// model and routes to the first available member in priority order.
	CreateModelGroup(ctx context.Context, group ModelGroup) error
	UpdateModelGroup(ctx context.Context, group ModelGroup) error
	ModelGroupByID(ctx context.Context, id string) (ModelGroup, error)
	ModelGroups(ctx context.Context) ([]ModelGroup, error)
	DeleteModelGroup(ctx context.Context, id string) error
	// SetGroupMembers atomically REPLACES a group's members (delete-then-insert).
	// A duplicate MemberGatewayName within the set surfaces ErrConflict; an unknown
	// group id surfaces ErrNotFound.
	SetGroupMembers(ctx context.Context, groupID string, members []GroupMember) error
	GroupMembersByGroup(ctx context.Context, groupID string) ([]GroupMember, error)
	// Per-model settings (visibility). Keyed by gateway model name.
	ModelSettings(ctx context.Context) ([]ModelSetting, error)
	ModelSettingByName(ctx context.Context, name string) (ModelSetting, bool, error)
	UpsertModelSetting(ctx context.Context, setting ModelSetting) error
}

// ServiceStore is Service Account CRUD (Phase 1 service accounts, migration
// v40) plus its per-service admin surfaces (delegates, model allowlist,
// system-group containment, admin-group links) — mirroring ServerStore's
// shape for the Service principal. Service-TOKEN persistence
// (CreatePlainToken with Kind/ServiceID set, TokensByService) lives on the
// store package's plain TokenRecord surface, not here — routing cannot
// import store.TokenRecord (store already imports routing) without a cycle.
type ServiceStore interface {
	CreateService(ctx context.Context, svc Service) error
	UpdateService(ctx context.Context, svc Service) error
	ServiceByID(ctx context.Context, id string) (Service, error)
	Services(ctx context.Context) ([]Service, error)
	// ServicesByDelegate lists the services where userID is a delegate (either
	// stage — Token- or Full-Delegate).
	ServicesByDelegate(ctx context.Context, userID string) ([]Service, error)
	DeleteService(ctx context.Context, id string) error
	// SetServiceDelegates atomically REPLACES a service's delegate list
	// (delete-then-insert). An unknown service id is ErrNotFound (even for an
	// empty set, mirroring SetGroupMembers); a duplicate UserID within the set
	// is ErrConflict (mirrors the service_delegates primary key).
	SetServiceDelegates(ctx context.Context, serviceID string, delegates []ServiceDelegate) error
	ServiceDelegates(ctx context.Context, serviceID string) ([]ServiceDelegate, error)
	// SetServiceAllowedModels atomically REPLACES a service's model allowlist
	// (delete-then-insert). An unknown service id is ErrNotFound (even for an
	// empty set); a duplicate model name within the set is ErrConflict. An
	// empty allowlist means "every model is allowed" (the default) — enforced
	// by the caller (the admission gate), not by the store.
	SetServiceAllowedModels(ctx context.Context, serviceID string, models []string) error
	ServiceAllowedModels(ctx context.Context, serviceID string) ([]string, error)
	// UpdateServiceSystemGroup writes only system_group_id — the admin-group
	// permissions Phase C containment root (migration v52) — with a targeted
	// UPDATE (only that one column), so it cannot race a concurrent full-row
	// write. An unknown id is ErrNotFound.
	UpdateServiceSystemGroup(ctx context.Context, serviceID, systemGroupID string) error
	// SetServiceAdminGroup links serviceID to groupID (a service_admin_groups
	// row). Idempotent (on-conflict-do-nothing on the (service_id, group_id)
	// unique pair, mirrors SetServerAdminGroup); a missing serviceID or
	// groupID is ErrNotFound (FK violation).
	SetServiceAdminGroup(ctx context.Context, serviceID, groupID string) error
	// RemoveServiceAdminGroup unlinks serviceID from groupID. A no-op
	// (non-error) when the link does not exist.
	RemoveServiceAdminGroup(ctx context.Context, serviceID, groupID string) error
	// ServiceAdminGroups lists every admin-group id linked to serviceID,
	// ordered by created_at then group_id. Always non-nil, empty when none.
	ServiceAdminGroups(ctx context.Context, serviceID string) ([]string, error)
	// ServicesByAdminGroups returns every service linked to ANY of groupIDs
	// (deduped by service id). An empty groupIDs returns an empty slice
	// without issuing a query.
	ServicesByAdminGroups(ctx context.Context, groupIDs []string) ([]Service, error)
}

// ResourceGroupStore is Resource Groups (Phase 1 management structure,
// migration v54): CRUD, the admin-group MANAGEMENT linkage
// (resource_group_admin_groups), the server MEMBERSHIP linkage
// (resource_group_servers), the vendor-account linkage
// (resource_group_vendor_accounts, migration v92 — which shared vendor accounts
// are provisioned into the group), and Phase 2 provisioning
// (resource_group_provisions — which principals may USE the group's
// servers, distinct from management/membership).
type ResourceGroupStore interface {
	// CreateResourceGroup/UpdateResourceGroup/DeleteResourceGroup/
	// ResourceGroupByID/ResourceGroups mirror the AI-Server/Service CRUD
	// shape; UpdateResourceGroup writes name/status/updated_at only
	// (created_at and system_group_id are never touched by it — system_group_id
	// is written solely via UpdateResourceGroupSystemGroup).
	CreateResourceGroup(ctx context.Context, rg ResourceGroup) error
	UpdateResourceGroup(ctx context.Context, rg ResourceGroup) error
	DeleteResourceGroup(ctx context.Context, id string) error
	ResourceGroupByID(ctx context.Context, id string) (ResourceGroup, error)
	ResourceGroups(ctx context.Context) ([]ResourceGroup, error)
	// UpdateResourceGroupSystemGroup writes only system_group_id — the
	// containment root — with a targeted UPDATE (only that one column), so it
	// cannot race a concurrent full-row write. An unknown id is ErrNotFound.
	UpdateResourceGroupSystemGroup(ctx context.Context, rgID, systemGroupID string) error
	// SetResourceGroupAdminGroup links rgID to groupID (a
	// resource_group_admin_groups row: groupID may MANAGE the resource
	// group). Idempotent (on-conflict-do-nothing on the (resource_group_id,
	// group_id) unique pair, mirrors SetServiceAdminGroup); a missing rgID or
	// groupID is ErrNotFound (FK violation).
	SetResourceGroupAdminGroup(ctx context.Context, rgID, groupID string) error
	// RemoveResourceGroupAdminGroup unlinks rgID from groupID. A no-op
	// (non-error) when the link does not exist.
	RemoveResourceGroupAdminGroup(ctx context.Context, rgID, groupID string) error
	// ResourceGroupAdminGroups lists every admin-group id linked to rgID,
	// ordered by created_at then group_id. Always non-nil, empty when none.
	ResourceGroupAdminGroups(ctx context.Context, rgID string) ([]string, error)
	// ResourceGroupsByAdminGroups returns every resource group linked to ANY
	// of groupIDs (deduped by resource-group id). An empty groupIDs returns
	// an empty slice without issuing a query.
	ResourceGroupsByAdminGroups(ctx context.Context, groupIDs []string) ([]ResourceGroup, error)
	// SetResourceGroupServer links rgID to serverID (a resource_group_servers
	// row: serverID is a MEMBER of the resource group — membership, not
	// management). Idempotent (on-conflict-do-nothing on the
	// (resource_group_id, server_id) unique pair); a missing rgID or serverID
	// is ErrNotFound (FK violation).
	SetResourceGroupServer(ctx context.Context, rgID, serverID string) error
	// RemoveResourceGroupServer unlinks rgID from serverID. A no-op
	// (non-error) when the link does not exist.
	RemoveResourceGroupServer(ctx context.Context, rgID, serverID string) error
	// ResourceGroupServers lists every server id that is a member of rgID,
	// ordered by created_at then server_id. Always non-nil, empty when none.
	ResourceGroupServers(ctx context.Context, rgID string) ([]string, error)
	// ResourceGroupsByServer returns every resource group serverID is a
	// member of (deduped by resource-group id).
	ResourceGroupsByServer(ctx context.Context, serverID string) ([]ResourceGroup, error)
	// SetResourceGroupVendorAccount links rgID to accountID (a
	// resource_group_vendor_accounts row: the vendor account is PROVISIONED INTO
	// the resource group -- membership, not management; the vendor-account twin
	// of SetResourceGroupServer). Idempotent (on-conflict-do-nothing on the
	// (resource_group_id, vendor_account_id) unique pair); a missing rgID or
	// accountID is ErrNotFound (FK violation).
	SetResourceGroupVendorAccount(ctx context.Context, rgID, accountID string) error
	// RemoveResourceGroupVendorAccount unlinks rgID from accountID. A no-op
	// (non-error) when the link does not exist.
	RemoveResourceGroupVendorAccount(ctx context.Context, rgID, accountID string) error
	// ResourceGroupVendorAccounts lists every vendor-account id linked into
	// rgID, ordered by created_at then vendor_account_id. Always non-nil, empty
	// when none.
	ResourceGroupVendorAccounts(ctx context.Context, rgID string) ([]string, error)
	// ResourceGroupsByVendorAccount returns every resource group accountID is
	// linked into (deduped by resource-group id, ordered by id).
	ResourceGroupsByVendorAccount(ctx context.Context, accountID string) ([]ResourceGroup, error)

	// Resource Group provisioning (Phase 2, migration v55,
	// resource_group_provisions) — a resource group's "provisioned for" set:
	// which principals (user-groups/admin-groups/users/services) may USE the
	// resource group's servers. Distinct from the admin-group MANAGEMENT
	// linkage above (resource_group_admin_groups) and the server MEMBERSHIP
	// linkage (resource_group_servers); this is consumption authorization.
	//
	// SetResourceGroupProvision links rgID to one (kind, targetID) pair.
	// Idempotent (on-conflict-do-nothing on the (resource_group_id,
	// target_kind, target_id) unique triple); a missing rgID is ErrNotFound
	// (FK violation) — targetID carries no FK (polymorphic).
	SetResourceGroupProvision(ctx context.Context, rgID, kind, targetID string) error
	// RemoveResourceGroupProvision unlinks rgID from one (kind, targetID)
	// pair. A no-op (non-error) when the link does not exist.
	RemoveResourceGroupProvision(ctx context.Context, rgID, kind, targetID string) error
	// SetResourceGroupProvisions atomically REPLACES the whole provisioned-for
	// set of rgID with provisions (delete-then-insert in one transaction,
	// mirroring SetGroupMembers). An empty provisions clears the set. The
	// resource group must exist (ErrNotFound otherwise).
	SetResourceGroupProvisions(ctx context.Context, rgID string, provisions []ResourceGroupProvision) error
	// ResourceGroupProvisions lists every (kind, target) pair rgID is
	// provisioned for, ordered by (kind, target_id). Always non-nil, empty
	// when none.
	ResourceGroupProvisions(ctx context.Context, rgID string) ([]ResourceGroupProvision, error)
	// ResourceGroupIDsByProvisionTargets returns the ids of every resource
	// group provisioned for ANY of targetIDs under kind (deduped). An empty
	// targetIDs returns an empty result without issuing a query.
	ResourceGroupIDsByProvisionTargets(ctx context.Context, kind string, targetIDs []string) ([]string, error)
	// SetResourceGroupStorageProvisions atomically REPLACES the whole
	// storage-access set of rgID (resource_group_storage_provisions, migration
	// 126): the principals that may use the group's storage-role servers. It is
	// a separate set from the routing provisions above and never grants
	// routing. An unknown rgID is ErrNotFound; a duplicate pair collapses.
	SetResourceGroupStorageProvisions(ctx context.Context, rgID string, provisions []ResourceGroupProvision) error
	// ResourceGroupStorageProvisions lists rgID's storage-access pairs ordered
	// by (kind, target_id). Always non-nil, empty when none.
	ResourceGroupStorageProvisions(ctx context.Context, rgID string) ([]ResourceGroupProvision, error)
	// ResourceGroupIDsByStorageProvisionTargets is
	// ResourceGroupIDsByProvisionTargets over the storage-access set.
	ResourceGroupIDsByStorageProvisionTargets(ctx context.Context, kind string, targetIDs []string) ([]string, error)
	// ProvisionedResourceGroupIDs returns the set of every resource group id
	// that carries at least one provision (of any kind).
	ProvisionedResourceGroupIDs(ctx context.Context) (map[string]bool, error)
}

// LimitsStore is the principal rate/quota/budget limits surface (migration
// v41, principal_limits, Phase 2 of the service-accounts work) — a single,
// principal-generic admission-control config shared by BOTH Services and
// Users (see PrincipalType*). No FK to either target (a principal can be
// deleted while its limit row is orphaned — harmless, since a deleted
// principal never authenticates again; callers best-effort clean up via
// DeletePrincipalLimits on deletion anyway).
type LimitsStore interface {
	// PrincipalLimits reads a principal's config. ok is false when no row
	// exists for (principalType, principalID) — the caller should then treat
	// the principal as having no limits (a zero LimitConfig), not an error.
	PrincipalLimits(ctx context.Context, principalType, principalID string) (LimitConfig, bool, error)
	// SetPrincipalLimits upserts a principal's limit config (the composite
	// primary key principal_type+principal_id determines insert vs. update).
	SetPrincipalLimits(ctx context.Context, principalType, principalID string, cfg LimitConfig) error
	// DeletePrincipalLimits removes a principal's limit config, if any (a
	// missing row is a benign no-op, mirroring the store's other delete
	// methods' idempotent-on-retry convention).
	DeletePrincipalLimits(ctx context.Context, principalType, principalID string) error
	// UsageAggregateSince sums, for the principal identified by
	// (principalType, principalID), the request COUNT, total TOKEN count, and
	// price-weighted COST recorded in usage_events with created_at >= since
	// (inclusive — mirrors the query layer's other time-range filters):
	// principalType PrincipalTypeService matches usage_events.service_id,
	// PrincipalTypeUser matches usage_events.user_id (exact string match).
	// tokens is int64 (a period's token sum can exceed int32, same reasoning
	// as LimitConfig.TokenQuota). cost mirrors the portal layer's per-host
	// price weighting (energy_wh/1000 * that server's own price_per_kwh when
	// set, else the system-wide energy_default_price_per_kwh default), so a
	// CostBudget threshold compares apples-to-apples with the rest of the
	// app's cost displays. Used by the quota/budget admission check
	// (internal/gateway's principal limiter, a later task) to read the
	// current calendar-period aggregate; an unrecognized principalType is an
	// error. The memory store holds no usage_events (usage in memory/dev mode
	// lives in the separate, non-persistent usage.Recorder) and so always
	// returns a zero aggregate — an honest no-op for that driver, consistent
	// with quota/budget enforcement being a persistent-store (sqlite/postgres)
	// feature per the design spec.
	UsageAggregateSince(ctx context.Context, principalType, principalID string, since time.Time) (requests int64, tokens int64, cost float64, err error)
}

// CertificateStore is the ACME/Let's-Encrypt design surface (migration v57,
// certificates) — one row per managed FQDN. server_id carries a real FK ->
// ai_servers(id) ON DELETE CASCADE, so deleting a server takes its
// certificate row with it.
type CertificateStore interface {
	// UpsertCertificate inserts or replaces the row for cert.Domain (insert or
	// on-conflict-update, keyed on the domain primary key); created_at is
	// preserved on an update — only a fresh insert uses cert.CreatedAt.
	UpsertCertificate(ctx context.Context, cert Certificate) error
	// CertificateByDomain returns storeerr.ErrNotFound when no row exists for
	// domain.
	CertificateByDomain(ctx context.Context, domain string) (Certificate, error)
	// CertificateByServer returns storeerr.ErrNotFound when serverID is empty
	// or no row is linked to it.
	CertificateByServer(ctx context.Context, serverID string) (Certificate, error)
	// Certificates lists every managed certificate, ordered by domain. Always
	// non-nil, empty when none exist.
	Certificates(ctx context.Context) ([]Certificate, error)
	// DeleteCertificate removes the row for domain, if any (a missing row is a
	// benign no-op, mirroring the store's other delete methods).
	DeleteCertificate(ctx context.Context, domain string) error
}

// RuntimeSpec is a mapping's agent-managed launch spec (agent_runtime_specs,
// migration 65): 1:1 per ModelMapping (MappingID is unique), owned by the
// agent-runtime-manager feature. It tells a server's ServerAgent how to
// launch, health-check, and (un)load the model process backing that mapping.
type RuntimeSpec struct {
	ID        string
	MappingID string
	Enabled   bool
	Binary    string
	// Args is an opaque JSON array string (the netbird_group_ids pattern):
	// the store never parses it, just round-trips it.
	Args string
	// Env is an opaque JSON object string; values are ${AGENT_ENV:NAME}
	// placeholders resolved by the agent from its own environment — never
	// secrets at rest here.
	Env string
	// ConfigFiles is an opaque JSON array string of {name, content} objects
	// (the Args/Env pattern, "" = none): the files the agent writes before it
	// launches the child. Content is plain text, never a secret -- the portal
	// refuses the secret placeholders at write time.
	ConfigFiles string
	// LogFiles is an opaque JSON array string of {name, path} objects (the
	// ConfigFiles pattern, "" = none, #430): the log files the agent tails
	// besides the process output. Paths are not secrets; the portal refuses
	// the secret placeholders in them at write time.
	LogFiles                    string
	WorkDir                     string
	ListenPort                  int // 0 = agent picks a free loopback port
	HealthPath                  string
	HealthTimeoutSeconds        int
	StartupTimeoutSeconds       int
	IdleTimeoutSeconds          int // 0 = never unload; on a Replicable spec 0 = no manual value, and the timeout pushed is derived from the measured startup
	AdmissionWaitTimeoutSeconds int // 0 = wait until the client disconnects
	Pinned                      bool
	AdminState                  string // "" | "force_running" | "force_stopped"
	// RAMEstimateMB is the operator's estimate of this spec's resident host
	// RAM, in MB (agent_runtime_specs.ram_estimate_mb, migration 96). RAM is
	// HOST-scoped -- one process backs one spec, whatever GPUs it spans -- so
	// unlike VRAM (per-GPU rows in RuntimeSpecGPU) this is a single scalar on
	// the spec itself. 0 = no estimate / UNKNOWN demand, never "needs no RAM".
	// Operator-owned: written by UpsertRuntimeSpec.
	RAMEstimateMB int
	// RAMMeasuredMB is the agent's measured resident host RAM for this spec's
	// process, in MB (agent_runtime_specs.ram_measured_mb, migration 96). 0 =
	// nothing measured yet (an unmeasured spec, or an agent that predates the
	// measurement), never "uses no RAM". Agent-owned: written ONLY by
	// UpdateRuntimeSpecRAMMeasured. UpsertRuntimeSpec stores it on a fresh
	// insert and PRESERVES it on every later update, because the portal's
	// runtime-spec write is a full-document upsert built from the request alone
	// and would otherwise erase the measurement with a zero on each save --
	// the same never-clobber split as RuntimeSpecGPU's two VRAM fields.
	RAMMeasuredMB int
	// Replicable opts the spec into running more than one instance (#340;
	// agent_runtime_specs.replicable, migration 100): instance k >= 1 is
	// addressed `<app model name>#k` and started on demand. false -- every spec
	// that never opted in -- is one process, exactly today's behaviour, which is
	// why the column defaults to 0. Operator-owned: written by UpsertRuntimeSpec.
	Replicable bool
	// MinInstances is how many instances are kept warm (0 = none) and
	// MaxInstances caps how many may run (0 = unbounded; the agent's absolute
	// per-spec index cap, MaxInstanceIndex+1 instances, still applies). Both
	// only mean something while Replicable. Operator-owned (migration 100).
	MinInstances int
	MaxInstances int
	// InstanceParallelism is how many requests one instance serves at once
	// (0 = 1): the per-instance cap an instance candidate's in-flight count is
	// compared with. Gateway-only -- the agent never needs it, so it is never
	// pushed. Operator-owned (migration 100).
	InstanceParallelism int
	// StartupMeasuredMS is the agent's measured startup time for this spec, in
	// ms: process start to the first successful health probe of the most recent
	// successful start, the maximum over the spec's instances
	// (agent_runtime_specs.startup_measured_ms, migration 100; a Go int64, so
	// the column is ADR-005's bigint). 0 = nothing measured yet. Agent-owned,
	// the RAMMeasuredMB contract: written ONLY by
	// UpdateRuntimeSpecStartupMeasured, stored by UpsertRuntimeSpec on a fresh
	// insert and PRESERVED on every later update, so an operator's
	// full-document save -- which arrives with 0 -- never erases it.
	StartupMeasuredMS int64
	// ClusterEnabled marks a head spec that spans llama.cpp RPC members
	// (migration 103). Operator-owned.
	ClusterEnabled bool
	// MemberMode is how members are chosen for a head: "automatic" (the
	// default; the gateway selects them) or "manual" (migration 103).
	MemberMode string
	// ClusterNetwork is the network a head reaches its members on: "mesh" or
	// "lan"; "" = not chosen (migration 103).
	ClusterNetwork string
	// RPCTransport is how head and member talk: "direct" or "relay"; "" = not
	// chosen (migration 103).
	RPCTransport string
	// LANExposureAck records the operator's acknowledgement that a member
	// reachable on the LAN is exposed outside NetBird (migration 103).
	LANExposureAck bool
	// DeviceBackend is the GPU backend the binary was built for: "auto" (the
	// default), "cuda", "rocm", "vulkan", "metal" or "sycl" (migration 103).
	DeviceBackend string
	// ExecutionMode is where the agent runs the runtime: "native" (the default
	// and every pre-feature row) or "wsl" (migration 109). "" reads as native
	// to in-memory callers that never set it.
	ExecutionMode ExecutionMode
	// WSLDistro is the WSL distro a "wsl" spec runs in; always "" for native
	// (migration 109).
	WSLDistro string
	// ProcessTree is how the agent supervises a native spec's process tree on
	// Windows: "direct" (the default and every pre-feature row) or "job" (a
	// Windows Job Object; migration 113). "" reads as direct to in-memory
	// callers that never set it.
	ProcessTree ProcessTree
	// SetVisibleDevices asks the agent to CONSTRAIN the child to the cards in
	// this spec's GPU rows, by setting the vendor-appropriate visibility
	// variable (CUDA_VISIBLE_DEVICES on NVIDIA, ROCR_VISIBLE_DEVICES on AMD;
	// nothing on Apple or a host with no recognised GPU stack) from those
	// HOST indices. Off, the GPU rows remain a declaration that drives
	// admission arithmetic and the VRAM measurement mapping while nothing
	// stops the process from landing on a different card.
	//
	// The gateway is hardware-agnostic and never resolves the variable name;
	// it only carries the flag. The two invalid combinations it DOES refuse
	// at save time (on with no GPU rows; on together with a hand-set
	// visibility variable in Env) live in portal.PutRuntimeSpec, and the
	// agent refuses them again at launch — see that method for why both.
	SetVisibleDevices bool
	// VisibleDevicesMode selects HOW SetVisibleDevices is enforced: "env"
	// (inject the vendor visibility variable, today's behavior) or "args" (the
	// agent expands a ${..._DEVICES} placeholder in Args and injects no env
	// var). Only meaningful when SetVisibleDevices is on; default "env".
	VisibleDevicesMode VisibleDevicesMode
	// APITokenMode is "app"|"set"|"random"|"off": where the upstream API token
	// for this mapping's child comes from. Default "app" (reuse the app token).
	APITokenMode string
	// APIToken is the SEALED per-spec token (SealSecret envelope), used only by
	// "set"/"random". Routing NEVER decrypts it — the edge does.
	APIToken string
	// APITokenHeaderSource is "app"|"custom": inherit the app's transmission
	// header or use APITokenHeader below.
	APITokenHeaderSource string
	// APITokenHeader is the custom transmission header (source=="custom" only);
	// empty ⇒ Authorization: Bearer.
	APITokenHeader string
	// Type is the explicit runtime-server kind ("" | "vllm" | "llama_cpp" |
	// "tgi" | "ollama" | "custom"); "" (default, every pre-feature row)
	// auto-detects from Binary. Selects which per-kind metrics/context-probe
	// conventions the agent applies.
	Type string
	// MetricsPath is the path on the child's listen port serving its metrics
	// endpoint (e.g. a Prometheus-style /metrics for vllm); "" = none/the
	// default for Type.
	MetricsPath string
	// ContextProbePath is the path on the child's listen port the agent
	// probes to discover the model's actual context window; "" = none/the
	// default for Type.
	ContextProbePath string
	// APIFlavors / ResponsesMode / MessagesMode are the per-spec snapshot of the
	// API-variant capability + the two coding-agent endpoint modes (design
	// 2026-09-03). For a server_agent mapping the RESOLVED spec is the sole
	// authority for its model's flavors + modes; the parent application's values
	// are only the create-time template and the no-spec fallback. Gateway-side
	// only — never added to AgentRuntimeSpecDTO or the agent wire type.
	APIFlavors    []string
	ResponsesMode EndpointMode
	MessagesMode  EndpointMode
	// DecisionsMode / SystemOneMode are the spec's snapshot of the two
	// decision-endpoint modes, with the same authority as ResponsesMode: for a
	// server_agent mapping the resolved spec's values win over the
	// application's (see Application.DecisionsMode).
	DecisionsMode EndpointMode
	SystemOneMode EndpointMode
	// ResponsesLiveTimingsEnabled is this spec's own copy of the
	// per-application live-timings opt-in (migration 80), snapshotted from the
	// parent application at migration time and operator-owned thereafter. It
	// sits beside ResponsesMode for the same reason ResponsesMode does: for a
	// server_agent mapping the RESOLVED spec is the sole authority for its
	// model's endpoint behaviour, and a flag that qualifies "passthrough" must
	// be read from whichever row said "passthrough". Gateway-side only -- never
	// added to AgentRuntimeSpecDTO or the agent wire type.
	ResponsesLiveTimingsEnabled bool
	CreatedAt                   time.Time
	UpdatedAt                   time.Time
}

// MaxInstanceIndex is the highest instance index k an instance address
// (`<app model name>#k`) can carry, so a replicable spec has at most
// MaxInstanceIndex+1 instances, 0 to MaxInstanceIndex. It is a wire constant
// shared with the agent (server-agent/internal/runtime.MaxInstanceIndex), which
// this module cannot import, so both spell it.
const MaxInstanceIndex = 63

// RuntimeSpecGPU is one per-GPU VRAM demand row for a RuntimeSpec
// (agent_runtime_spec_gpus, migration 65), keyed by (SpecID, GPUVendor,
// GPUIndex) since migration 119: GPUVendor "" is the host's only vendor.
// VRAMEstimateMB is operator-owned (the portal writes it); VRAMMeasuredMB is
// agent-owned and written ONLY by UpdateRuntimeSpecGPUMeasured — the two
// never clobber each other.
type RuntimeSpecGPU struct {
	SpecID    string
	GPUVendor string
	GPUIndex  int
	// Position is the operator-chosen order of this GPU within its spec
	// (0-based, dense per spec). It is the sole ordering contract: both stores
	// read the rows `order by position`, and the DTO/wire layers keep the
	// resulting ARRAY order (no position field crosses the wire). The portal's
	// runtime-spec write (runtimeSpecGPURows) sets Position = the index in the
	// received req.GPUs array;
	// SetRuntimeSpecGPUs persists it verbatim (it does not renumber).
	Position       int
	VRAMEstimateMB int
	VRAMMeasuredMB int
}

// Key is the GPU the row is about.
func (g RuntimeSpecGPU) Key() GPUKey { return GPUKey{Vendor: g.GPUVendor, Index: g.GPUIndex} }

// CoResidencyRule is one EXPLICIT co-residency setting for a pair of model
// mappings on the same AI server (agent_coresidency_rules, migration 65 plus
// the verdict column of migration 98), composite primary key (application_id,
// mapping_a_id, mapping_b_id), all three columns FK on delete cascade.
//
// A pair is tri-state. A row carries a Verdict -- CoResidencyVerdictAllow
// (the two may be loaded together) or CoResidencyVerdictForbid (they may not)
// -- and the ABSENCE of a row is the third state, "default", which the
// application's CoResidencyMode resolves: opt_in forbids it (only allowed
// pairs are listed), opt_out allows it (only forbidden pairs are listed). The
// table therefore holds only what the operator said explicitly, and switching
// the mode never rewrites a row.
//
// Canonical ordering (MappingAID < MappingBID, so every unordered pair has
// exactly one row) is validated by the caller (the portal, Task 6): the
// store stays a dumb pair table and never sorts, rejects, or rewrites a pair.
// The verdict is the one exception, because it is the column's whole
// vocabulary: an empty Verdict is stored as allow (a rule written before the
// verdict existed meant exactly that) and anything outside the two values is
// rejected rather than persisted.
type CoResidencyRule struct {
	ApplicationID string
	MappingAID    string // canonical: MappingAID < MappingBID, enforced by the caller (portal)
	MappingBID    string
	// Verdict is CoResidencyVerdictAllow or CoResidencyVerdictForbid. Empty on
	// a write means allow; a read always returns one of the two.
	Verdict   string
	CreatedAt time.Time
}

// The two values of CoResidencyRule.Verdict and of agent_coresidency_rules.verdict.
const (
	CoResidencyVerdictAllow  = "allow"
	CoResidencyVerdictForbid = "forbid"
)

// NormalizeCoResidencyVerdict maps a rule's Verdict to the value the store
// persists: the empty string becomes CoResidencyVerdictAllow (the pre-verdict
// meaning of a row) and the two vocabulary values pass through. ok is false for
// anything else. It is the one implementation behind every store driver's write
// check, so memory, sqlite and postgres cannot disagree about which strings are
// a verdict.
func NormalizeCoResidencyVerdict(v string) (normalized string, ok bool) {
	switch v {
	case "":
		return CoResidencyVerdictAllow, true
	case CoResidencyVerdictAllow, CoResidencyVerdictForbid:
		return v, true
	}
	return "", false
}

// CoResidencyMode is the per-application (per-server) switch that decides what
// a pair with NO explicit CoResidencyRule means: CoResidencyModeOptIn forbids
// it (the original default-deny matrix: only allowed pairs are listed) and
// CoResidencyModeOptOut allows it (only forbidden pairs are listed). Explicit
// rows are untouched by a change of mode, so the switch is lossless. Stored as
// text in applications.coresidency_mode (migration 99); an application that
// existed before that migration is opt_in so nothing it already does changes,
// a new one is opt_out.
type CoResidencyMode string

const (
	CoResidencyModeOptIn  CoResidencyMode = "opt_in"
	CoResidencyModeOptOut CoResidencyMode = "opt_out"
)

// Valid reports whether m is one of the two modes. The empty string is not
// valid: a caller that has no mode to state must not call Set.
func (m CoResidencyMode) Valid() bool {
	return m == CoResidencyModeOptIn || m == CoResidencyModeOptOut
}

// ServerGPUBudget is a per-GPU VRAM budget for co-residency admission math
// (ai_server_gpu_budgets, migration 66, Task 3), keyed by (ServerID,
// GPUVendor, GPUIndex): how much VRAM (MB) the operator has allotted to agent-managed
// runtimes on that GPU. BudgetMB 0 means "no budget for this GPU" =
// unconstrained (also true for a GPU with no row at all) — which is why
// SetServerGPUBudgets accepts 0 and rejects only negatives. This meaning is
// consumed on the far side of the wire by the agent's admission policy:
// runtime.Admit / PolicySnapshot.Budgets in
// server-agent/internal/runtime/policy.go skips any index whose budget is
// <= 0 precisely to honour it. That Admit-side rule is unchanged, but on a
// host whose GPU total the agent can read it rarely sees a 0 any more: the
// agent's budget auto-detect (ADR-083) replaces a 0 or absent row with the
// detected device total (minus any configured VRAM headroom) before Admit
// runs, so 0 stays truly unconstrained only for a GPU-less host, an Apple
// GPU, or before the first hardware sample (a positive operator budget always
// wins verbatim). The two comments are a matched pair — changing what 0 means
// here without changing it there gives every model on a zero-budget GPU a
// permanent not_permitted, which is exactly the bug that pairing them
// documents. ExpectedUUID / ExpectedName are a purely descriptive drift
// detector: snapshotted when the row is created (by the portal, Task 6) and
// later compared against live telemetry to WARN that a card was renumbered —
// they never block anything; the store just persists them.
type ServerGPUBudget struct {
	ServerID string
	// GPUVendor is the budget's GPU vendor ("" = the host's only vendor); the
	// row is keyed by (ServerID, GPUVendor, GPUIndex) since migration 119.
	GPUVendor    string
	GPUIndex     int
	BudgetMB     int
	ExpectedUUID string
	ExpectedName string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ServerBinary is one entry of a server's llama.cpp binary inventory
// (server_binaries, migration 103). Source says who owns the row: "agent" rows
// are the agent's reported allowlist, replaced on every report; "manual" rows
// are operator entries. Version is the detected (or entered) version and
// VersionOverride the operator's correction of it, kept apart so a fresh
// agent report never erases it; use EffectiveVersion for the one to act on.
// VersionSource is how Version was determined: "agent", "path" or "manual".
// Allowed is the agent-reported allowlist status. RPCProtocol is the
// RPC protocol version ("X.Y.Z") the agent probed (migration 117): an
// rpc_server's own, a llama_server's taken from the rpc_server in its
// directory; "" = unknown, and always "" for manual rows.
type ServerBinary struct {
	ServerID        string
	Path            string
	Kind            string
	Version         string
	VersionOverride string
	Build           string
	Commit          string
	VersionSource   string
	Source          string
	Allowed         bool
	RPCProtocol     string
	ReportedAt      time.Time
}

// rpcProtocolPattern is the shape of a probed RPC protocol version.
var rpcProtocolPattern = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}$`)

// ValidRPCProtocol reports whether s is a well-formed RPC protocol version:
// exactly three dot-separated numbers of one to three digits ("10.0.2").
// Ingest stores anything else as "" and the portal matching trusts only a
// valid value.
func ValidRPCProtocol(s string) bool { return rpcProtocolPattern.MatchString(s) }

// The server_binaries.source values.
const (
	BinarySourceAgent  = "agent"
	BinarySourceManual = "manual"
)

// EffectiveVersion is the operator's override when set, else the detected
// version.
func (b ServerBinary) EffectiveVersion() string {
	if b.VersionOverride != "" {
		return b.VersionOverride
	}
	return b.Version
}

// ServerRuntimeReport is the latest agent-managed runtime configuration
// reported UPWARD by a server's ServerAgent when it is configured from a
// local file on the AI server instead of from the gateway
// (server_runtime_reports, migration 67). 1:1 per server, upsert-overwrite —
// shaped exactly like ServerHardware. ReportJSON is a validated canonical
// JSON blob, opaque to the store: the gateway's ingest layer (a later task)
// parses, sanitizes, and redacts environment-variable values before the
// report ever reaches here. The portal displays it read-only (a later
// task); the store never parses, validates, or inspects it.
type ServerRuntimeReport struct {
	ServerID string
	// CollectedAt is when the agent gathered the report; UpdatedAt is when
	// the gateway wrote it. Both are supplied by the caller.
	CollectedAt time.Time
	ReportJSON  string
	UpdatedAt   time.Time
}

// RuntimeStore is the agent-runtime-manager persistence surface: per-mapping
// launch specs and their per-GPU VRAM demand rows, the pairwise co-residency
// matrix (Task 2), per-GPU VRAM budgets (Task 3), and file-mode runtime
// reports (Task 4) — all on tables created by migration 65
// (specs/GPUs/co-residency), migration 66 (GPU budgets + the ai_servers
// runtime columns), and migration 67 (runtime reports).
type RuntimeStore interface {
	// UpsertRuntimeSpec inserts or replaces the spec for spec.MappingID (1
	// spec per mapping — the unique key is mapping_id, not id): a fresh
	// insert uses spec.CreatedAt, an overwrite preserves the existing
	// created_at. The two agent-owned measurements, RAMMeasuredMB and
	// StartupMeasuredMS, are likewise stored on a fresh insert and PRESERVED
	// on every overwrite -- only UpdateRuntimeSpecRAMMeasured and
	// UpdateRuntimeSpecStartupMeasured move them -- because the portal's
	// full-document save builds the row from the request alone and would
	// otherwise reset both to 0 on every save. A missing MappingID is
	// ErrNotFound (FK violation).
	UpsertRuntimeSpec(ctx context.Context, spec RuntimeSpec) error
	// RuntimeSpecByMapping returns the spec for mappingID; ok is false when
	// no spec has been created for that mapping yet (not an error).
	RuntimeSpecByMapping(ctx context.Context, mappingID string) (RuntimeSpec, bool, error)
	// RuntimeSpecByID returns the spec for id, keyed by its own primary key
	// rather than its owning mapping (RuntimeSpecByMapping's key). Added for
	// the telemetry write-back paths (agent-runtime-manager Task 9): a runtime
	// sample carries only spec_id, and resolving which server owns the spec
	// requires a point read by that id. ok is false when no spec has that id
	// (e.g. deleted out from under an in-flight sample) -- not an error,
	// mirroring RuntimeSpecByMapping's absent-read contract.
	RuntimeSpecByID(ctx context.Context, id string) (RuntimeSpec, bool, error)
	// RuntimeSpecsByApplication lists every spec belonging to a mapping of
	// appID, ordered by spec id. Always non-nil, empty when none.
	RuntimeSpecsByApplication(ctx context.Context, appID string) ([]RuntimeSpec, error)
	// DeleteRuntimeSpec removes the spec by id, cascading its GPU rows. An
	// unknown id is ErrNotFound.
	DeleteRuntimeSpec(ctx context.Context, id string) error
	// SetRuntimeSpecGPUs atomically REPLACES the whole set of per-GPU VRAM
	// rows for specID (delete-then-insert in one transaction, mirroring
	// SetGroupMembers). An empty gpus clears the set. specID must exist
	// (ErrNotFound otherwise).
	SetRuntimeSpecGPUs(ctx context.Context, specID string, gpus []RuntimeSpecGPU) error
	// RuntimeSpecGPUs lists specID's per-GPU VRAM rows, ordered by position
	// (the operator order), then vendor and index. Always non-nil, empty
	// when none.
	RuntimeSpecGPUs(ctx context.Context, specID string) ([]RuntimeSpecGPU, error)
	// UpdateRuntimeSpecGPUMeasured writes back one agent measurement to the
	// row of exactly (specID, key.Vendor, key.Index); ErrNotFound when that
	// row does not exist (an empty vendor matches only the empty-vendor row).
	// Callers pass a strictly positive measurement: a zero is "unknown" and is
	// dropped before it reaches the store.
	UpdateRuntimeSpecGPUMeasured(ctx context.Context, specID string, key GPUKey, measuredMB int) error
	// UpdateRuntimeSpecRAMMeasured writes back the agent's measured host RAM
	// for the spec, touching only RAMMeasuredMB (RAMEstimateMB, operator-owned,
	// is never written here); ErrNotFound when the spec does not exist. Spec-
	// level, so unlike UpdateRuntimeSpecGPUMeasured it takes no GPU index.
	// Callers pass a strictly positive measurement: a zero is "unknown" and is
	// dropped before it reaches the store.
	UpdateRuntimeSpecRAMMeasured(ctx context.Context, specID string, measuredMB int) error
	// UpdateRuntimeSpecStartupMeasured writes back the agent's measured startup
	// time for the spec, touching only StartupMeasuredMS (the operator-owned
	// instance settings are never written here); ErrNotFound when the spec does
	// not exist. Same contract as UpdateRuntimeSpecRAMMeasured: callers pass a
	// strictly positive measurement (a zero is "unknown" and is dropped before it
	// reaches the store), and UpsertRuntimeSpec never overwrites what this wrote.
	UpdateRuntimeSpecStartupMeasured(ctx context.Context, specID string, ms int64) error
	// SetCoResidencyRules atomically REPLACES the whole set of EXPLICIT
	// co-residency pair rows for appID (delete-then-insert in one transaction,
	// mirroring SetRuntimeSpecGPUs/SetGroupMembers). Each rule carries a verdict
	// (allow or forbid; empty is stored as allow, anything else is rejected
	// before the set is touched). An empty/nil rules clears the set. appID must
	// exist (ErrNotFound, checked inside the transaction before the delete); a
	// rule naming a mapping id that does not exist is also ErrNotFound (FK
	// violation). The store does NOT enforce or rewrite the MappingAID <
	// MappingBID canonical ordering — that validation belongs to the portal
	// (Task 6).
	SetCoResidencyRules(ctx context.Context, appID string, rules []CoResidencyRule) error
	// CoResidencyRulesByApplication lists appID's explicit co-residency pair
	// rows of BOTH verdicts, ordered by mapping_a_id then mapping_b_id. A caller
	// that wants only the allowed (or only the forbidden) pairs filters on
	// Verdict. Always non-nil, empty when none.
	CoResidencyRulesByApplication(ctx context.Context, appID string) ([]CoResidencyRule, error)
	// GetCoResidencyMode returns appID's co-residency mode: how a pair with no
	// explicit rule resolves. A new application is opt_out. ErrNotFound when
	// appID does not exist.
	GetCoResidencyMode(ctx context.Context, appID string) (CoResidencyMode, error)
	// SetCoResidencyMode changes appID's co-residency mode and nothing else —
	// the explicit pair rows are untouched, so the switch is lossless. A mode
	// outside CoResidencyMode.Valid is rejected without writing. ErrNotFound
	// when appID does not exist.
	SetCoResidencyMode(ctx context.Context, appID string, mode CoResidencyMode) error
	// SetServerGPUBudgets atomically REPLACES the whole set of per-GPU VRAM
	// budgets for serverID (delete-then-insert in one transaction, mirroring
	// SetRuntimeSpecGPUs/SetCoResidencyRules above). An empty/nil budgets
	// clears the set. serverID must exist (ErrNotFound, checked inside the
	// transaction before the delete).
	SetServerGPUBudgets(ctx context.Context, serverID string, budgets []ServerGPUBudget) error
	// ServerGPUBudgets lists serverID's per-GPU VRAM budgets, ordered by GPU
	// vendor, then index. Always non-nil, empty when none.
	ServerGPUBudgets(ctx context.Context, serverID string) ([]ServerGPUBudget, error)
	// BackfillServerGPUVendor makes the legacy empty GPU vendor of serverID
	// explicit: in one transaction it rewrites gpu_vendor "" to vendor in
	// the GPU rows of the server's runtime specs (spec -> mapping ->
	// application -> server), its GPU budgets, the GPU rows of the manual
	// member specs on it and the cluster member GPU rows on it. Where a row
	// with vendor already carries the same key the empty one is deleted
	// instead (the explicit row wins and keeps its values). rewritten counts
	// the rows rewritten or deleted.
	//
	// On every call it sets the server's GPULegacyVendor to vendor (also when
	// rewritten is 0); when rewritten > 0 and noteMixed it also raises
	// GPUVendorNote. vendor must be a non-empty valid vendor, else an error is
	// returned and nothing is written; an unknown serverID is ErrNotFound. Every
	// call rewrites the empty rows present at that moment; once none is left it
	// rewrites 0 and leaves the note as it is.
	BackfillServerGPUVendor(ctx context.Context, serverID, vendor string, noteMixed bool) (rewritten int, err error)
	// ClearServerGPUVendorNote lowers GPUVendorNote and keeps
	// GPULegacyVendor. An unknown serverID is ErrNotFound.
	ClearServerGPUVendorNote(ctx context.Context, serverID string) error
	// UpsertServerRuntimeReport stores the latest file-mode runtime report
	// for its server (1:1, upsert-overwrite — mirrors UpsertServerHardware).
	// An unknown ServerID is ErrNotFound (FK violation).
	UpsertServerRuntimeReport(ctx context.Context, report ServerRuntimeReport) error
	// ServerBinaries lists serverID's binary inventory (agent-reported and
	// manual rows), ordered by path. Always non-nil, empty when none.
	ServerBinaries(ctx context.Context, serverID string) ([]ServerBinary, error)
	// ReplaceAgentServerBinaries makes rows the complete set of
	// source='agent' entries for serverID in one transaction: agent rows
	// absent from rows are deleted, the rest are inserted or refreshed. It
	// never touches source='manual' rows, never changes VersionOverride of a
	// surviving row, and skips a reported path a manual row already owns.
	// rows' ServerID and Source are ignored (forced to serverID and 'agent').
	// Unknown serverID is ErrNotFound.
	ReplaceAgentServerBinaries(ctx context.Context, serverID string, rows []ServerBinary) error
	// UpsertManualServerBinary inserts or updates the operator-entered row at
	// (b.ServerID, b.Path) with source='manual' and version_source='manual'.
	// A path an agent row owns is ErrConflict (override its version with
	// SetServerBinaryVersionOverride instead); unknown server is ErrNotFound.
	UpsertManualServerBinary(ctx context.Context, b ServerBinary) error
	// DeleteManualServerBinary removes the manual row at (serverID, path);
	// ErrNotFound when there is none (an agent row is never deleted here).
	DeleteManualServerBinary(ctx context.Context, serverID, path string) error
	// SetServerBinaryVersionOverride sets (or, with "", clears) the operator's
	// version correction on the row at (serverID, path) of either source;
	// ErrNotFound when the row does not exist.
	SetServerBinaryVersionOverride(ctx context.Context, serverID, path, version string) error
	// ServerRuntimeReportByServer returns the latest runtime report for
	// serverID; ok is false when no report has ever been stored for that
	// server (not an error) — mirrors ServerHardwareByServer.
	ServerRuntimeReportByServer(ctx context.Context, serverID string) (ServerRuntimeReport, bool, error)
	// DeleteServerRuntimeReport removes serverID's stored runtime report, if
	// any. Idempotent: deleting when no report is stored is not an error. Only
	// a file-mode agent ever stores one, so the gateway clears it once the agent
	// is known to run in gateway mode (it fetches its gateway runtime config),
	// which would otherwise leave the last file-mode report showing as current
	// forever (issue #260).
	DeleteServerRuntimeReport(ctx context.Context, serverID string) error
}

// VendorAccountStore is per-user external-vendor-account CRUD. Credentials ride
// sealed; the cipher-holding layers open them at dispatch.
//
// UpdateVendorAccount rewrites auth_type, name, status, api_key, oauth_tokens,
// model_prefix and updated_at; the account's identity — id, owner_user_id,
// vendor and created_at — and its base_url are immutable, so every driver
// ignores a changed value there. An unknown id is ErrNotFound on Update and Delete, a duplicate id is
// ErrConflict on Create. Deleting an account (or its owning user) cascades its
// dependent rows -- including its vendor_account_admin_groups and
// resource_group_vendor_accounts links.
//
// UpdateVendorAccount is a FULL-ROW write, credentials included, so it is for a
// caller that is entitled to write them (a credential PATCH, a connect). A caller
// that only changes name, status or model_prefix uses
// UpdateVendorAccountOperateFields, which cannot carry a stale credential back.
//
// Sharing (migrations 91 and 92): share_level and system_group_id are fields of
// VendorAccount (ShareLevel, SystemGroupID) and every reader returns them, but
// they have their own narrow writers: Create starts every account at the column
// DEFAULTs ('none' and the empty string) whatever the struct carries, and Update
// never writes them. Only UpdateVendorAccountShareLevel,
// UpdateVendorAccountSystemGroup and ClearVendorAccountSharing change them.
type VendorAccountStore interface {
	CreateVendorAccount(ctx context.Context, acc VendorAccount) error
	UpdateVendorAccount(ctx context.Context, acc VendorAccount) error
	// UpdateVendorAccountOperateFields writes ONLY the operate columns the patch
	// names (name, status, model_prefix; nil = untouched) plus updated_at, with one
	// targeted UPDATE ... WHERE id. It exists alongside the full-row
	// UpdateVendorAccount for the same reason the two token/status writers below do:
	// a portal PATCH that only renames, disables or re-prefixes an account must not
	// carry the credential columns of its stale copy back into the row, which would
	// silently revert a concurrent api key rotation, refresh-token rotation or
	// needs_reconnect flip. It never writes api_key, oauth_tokens, auth_type or the
	// identity and sharing columns. An unknown id is ErrNotFound.
	UpdateVendorAccountOperateFields(ctx context.Context, accountID string, patch VendorAccountOperatePatch) error
	// SetVendorAccountOAuthTokens writes ONLY the oauth_tokens column (plus
	// updated_at) of an existing account. It exists alongside the full-row
	// UpdateVendorAccount so a dispatch-time token refresh persists the resealed
	// blob without clobbering a concurrent rename/status change: the two writers
	// touch disjoint columns. sealed is the already-sealed envelope (enc:/plain:).
	// An unknown id is ErrNotFound.
	SetVendorAccountOAuthTokens(ctx context.Context, accountID, sealed string) error
	// SetVendorAccountStatus writes ONLY the status column (plus updated_at) of an
	// existing account — the narrow writer the dispatch path uses to flip an
	// account to needs_reconnect after a refresh rejection, again without
	// clobbering a concurrent full-row update. An unknown id is ErrNotFound.
	SetVendorAccountStatus(ctx context.Context, accountID, status string) error
	VendorAccountByID(ctx context.Context, id string) (VendorAccount, error)
	VendorAccounts(ctx context.Context) ([]VendorAccount, error)
	VendorAccountsByOwner(ctx context.Context, userID string) ([]VendorAccount, error)
	DeleteVendorAccount(ctx context.Context, id string) error

	// UpdateVendorAccountShareLevel writes only share_level (migration 91) with a
	// targeted UPDATE of that one column, so it cannot race a concurrent
	// full-row write; updated_at is deliberately left alone, like
	// UpdateServerSystemGroup. The level is stored verbatim -- validating it and
	// deciding who may change it is the service's job. An unknown id is
	// ErrNotFound.
	UpdateVendorAccountShareLevel(ctx context.Context, id, level string) error
	// UpdateVendorAccountShareUsage writes only share_usage_with_members (migration
	// 110) with a targeted UPDATE of that one column; updated_at is left alone.
	// Who may change it is the service's job. An unknown id is ErrNotFound.
	UpdateVendorAccountShareUsage(ctx context.Context, id string, enabled bool) error
	// UpdateVendorAccountDecisionEmulation writes only decision_emulation
	// (migration 120) with a targeted UPDATE of that one column; updated_at is
	// left alone. Who may change it is the service's job. An unknown id is
	// ErrNotFound.
	UpdateVendorAccountDecisionEmulation(ctx context.Context, id string, enabled bool) error
	// SetVendorAccountAutoUsageRefresh writes only auto_usage_refresh (migration
	// 122) with a targeted UPDATE of that one column; updated_at is left alone.
	// An unknown id is ErrNotFound.
	SetVendorAccountAutoUsageRefresh(ctx context.Context, accountID string, on bool) error
	// UpdateVendorAccountSystemGroup writes only system_group_id -- the
	// containment root (migration 91) -- with a targeted UPDATE of that one
	// column, mirroring UpdateServerSystemGroup. An unknown id is ErrNotFound.
	UpdateVendorAccountSystemGroup(ctx context.Context, id, systemGroupID string) error
	// SetVendorAccountAdminGroup links accountID to groupID (a
	// vendor_account_admin_groups row: groupID may MANAGE the account).
	// Idempotent (on-conflict-do-nothing on the (vendor_account_id, group_id)
	// unique pair, mirrors SetServerAdminGroup); a missing accountID or groupID
	// is ErrNotFound (FK violation). The in-memory driver keeps groupID opaque --
	// it holds no user groups to check it against.
	SetVendorAccountAdminGroup(ctx context.Context, accountID, groupID string) error
	// RemoveVendorAccountAdminGroup unlinks accountID from groupID. A no-op
	// (non-error) when the link does not exist.
	RemoveVendorAccountAdminGroup(ctx context.Context, accountID, groupID string) error
	// VendorAccountAdminGroups lists every admin-group id linked to accountID,
	// ordered by created_at then group_id. Always non-nil, empty when none.
	VendorAccountAdminGroups(ctx context.Context, accountID string) ([]string, error)
	// VendorAccountsByAdminGroups returns every vendor account linked to ANY of
	// groupIDs (deduped by account id, ordered by id). An empty groupIDs returns
	// an empty slice without issuing a query.
	VendorAccountsByAdminGroups(ctx context.Context, groupIDs []string) ([]VendorAccount, error)
	// ClearVendorAccountSharing returns accountID to a private account in ONE
	// transaction: share_level is set to 'none' FIRST, then every
	// vendor_account_admin_groups link and every resource_group_vendor_accounts
	// link of the account is deleted, then system_group_id is cleared to ''. The
	// order is load-bearing: the account is already owner-only before any link
	// row disappears, so no concurrent routing read can see a live non-'none'
	// level over half-deleted links. Idempotent on an already-private account;
	// an unknown id is ErrNotFound.
	ClearVendorAccountSharing(ctx context.Context, accountID string) error

	// VendorAccountModels returns the models accountID serves, sorted by
	// gateway_model. Always non-nil (empty when the account has none, or does
	// not exist).
	VendorAccountModels(ctx context.Context, accountID string) ([]VendorAccountModel, error)
	// SetVendorAccountModels atomically REPLACES accountID's whole model set
	// (delete-then-insert; a rejected set leaves the previous one in place).
	// Every row is stored under accountID whatever its own AccountID says. An
	// unknown account is ErrNotFound (even for an empty set); a duplicate
	// GatewayModel within the set is ErrConflict.
	SetVendorAccountModels(ctx context.Context, accountID string, models []VendorAccountModel) error

	// UpsertVendorAccountUsage inserts or replaces the single rate-limit usage
	// snapshot row for u.AccountID (one row per account). The account must exist --
	// an unknown id is ErrNotFound (the FK). The whole row is overwritten on
	// conflict, so an UNKNOWN field must be passed as -1 / nil / "" (never a
	// fabricated 0), matching the snapshot's own unknown convention. Called
	// best-effort by the usage scraper; a failure is logged, never propagated into
	// the inference request.
	UpsertVendorAccountUsage(ctx context.Context, u VendorAccountUsage) error
	// VendorAccountUsageByID returns accountID's usage snapshot. ok is false when
	// no snapshot has been scraped for that account yet (not an error), mirroring
	// RuntimeSpecByMapping's absent-read contract.
	VendorAccountUsageByID(ctx context.Context, accountID string) (VendorAccountUsage, bool, error)

	// VendorAccountPrices lists accountID's subscription price history, ValidFrom
	// ascending. Always non-nil (empty when none, or the account does not exist).
	VendorAccountPrices(ctx context.Context, accountID string) ([]VendorAccountPrice, error)
	// AddVendorAccountPrice appends one price-history entry (p.AccountID must
	// exist, else ErrNotFound; a duplicate ID is ErrConflict).
	AddVendorAccountPrice(ctx context.Context, p VendorAccountPrice) error
	// AppendVendorCreditReading stores one spend reading; the account must exist
	// (else ErrNotFound). A second reading at the same (account, At) is ErrConflict.
	AppendVendorCreditReading(ctx context.Context, r VendorCreditReading) error
	// VendorCreditReadings lists accountID's readings with At in [from, to], At
	// ascending. Always non-nil.
	VendorCreditReadings(ctx context.Context, accountID string, from, to time.Time) ([]VendorCreditReading, error)
	// PruneVendorCreditReadings deletes every reading with At before the cutoff,
	// of every account.
	PruneVendorCreditReadings(ctx context.Context, before time.Time) error

	// VendorAccountCostLimits lists accountID's cost limits: 0..2 rows, ordered
	// per_user then total. Always non-nil.
	VendorAccountCostLimits(ctx context.Context, accountID string) ([]VendorAccountCostLimit, error)
	// SetVendorAccountCostLimit upserts the limit on (AccountID, Scope); the
	// store stamps UpdatedAt. An unknown account is ErrNotFound.
	SetVendorAccountCostLimit(ctx context.Context, l VendorAccountCostLimit) error
	// DeleteVendorAccountCostLimit removes one scope's limit; a missing row is nil.
	DeleteVendorAccountCostLimit(ctx context.Context, accountID string, scope VendorCostLimitScope) error
}

// Store is the full routing persistence surface: the composition of every
// role-scoped sub-interface above, grouped by concern. *MemoryStore (this
// package) and *store.SQLStore implement Store by implementing each
// sub-interface; a consumer that only needs a narrow slice (e.g. the
// routing package's own resolverStore in resolver.go) should depend on that
// narrower interface instead of the full Store — both MemoryStore and
// SQLStore satisfy it structurally, with no change at the call site.
type Store interface {
	ServerStore
	LANInterfacesStore
	ServerRolesStore
	StorageCatalogStore
	InstalledPackageStore
	MirrorStore
	NetbirdStateStore
	AgentTokenStore
	TelemetryStore
	SampleStore
	BenchmarkStore
	AffinityStore
	ApplicationStore
	MappingStore
	ModelGroupStore
	ServiceStore
	ResourceGroupStore
	LimitsStore
	CertificateStore
	RuntimeStore
	RPCClusterStore
	VendorAccountStore
	VendorAccountGroupStore
}

// applicationHasAPIFlavor reports whether the application serves the flavor.
func applicationHasAPIFlavor(app Application, apiFlavor string) bool {
	for _, candidate := range app.APIFlavors {
		if candidate == apiFlavor {
			return true
		}
	}
	return false
}

// applicationServesEndpoint refines applicationHasAPIFlavor with the per-endpoint
// mode for the two coding-agent endpoints. For an openai_responses request an
// ORDINARY app must carry the openai flavor AND not have ResponsesMode==disabled;
// anthropic_messages is the anthropic/MessagesMode analogue. A server_agent app is
// gated on the coarse flavor only here — its authoritative per-model mode lives on
// the resolved RuntimeSpec and is enforced at dispatch (native_passthrough), so
// candidacy must not exclude it on the app-level fallback. Any other flavor value
// (openai_chat_completions, or an already-coarse openai/anthropic) uses the plain
// flavor gate, so plain chat-completions is never removed by a disabled Codex
// endpoint.
func applicationServesEndpoint(app Application, fineFlavor string) bool {
	switch fineFlavor {
	case inference.APIFlavorOpenAIResponses:
		if !applicationHasAPIFlavor(app, APIFlavorOpenAI) {
			return false
		}
		return app.Type == ProviderServerAgent || app.ResponsesMode != EndpointModeDisabled
	case "anthropic_messages":
		if !applicationHasAPIFlavor(app, APIFlavorAnthropic) {
			return false
		}
		return app.Type == ProviderServerAgent || app.MessagesMode != EndpointModeDisabled
	case APIFlavorOpenAIDecisions:
		if !applicationHasAPIFlavor(app, APIFlavorDecisions) {
			return false
		}
		return app.Type == ProviderServerAgent || app.DecisionsMode != EndpointModeDisabled
	case APIFlavorDecisions:
		if !applicationHasAPIFlavor(app, APIFlavorDecisions) {
			return false
		}
		return app.Type == ProviderServerAgent || app.SystemOneMode != EndpointModeDisabled
	default:
		return applicationHasAPIFlavor(app, NormalizeAPIFlavor(fineFlavor))
	}
}

// RPCMemberSpec is an operator-defined (manual) llama.cpp RPC member: one
// member process on ServerID (rpc_member_specs, migration 104). Binary, Args
// and Env are the operator's launch settings; AllowedHeadGroups is the member
// side's consent, an opaque JSON array of user-group ids.
type RPCMemberSpec struct {
	ID                string
	ServerID          string
	Enabled           bool
	Binary            string
	Args              string
	Env               string
	CacheEnabled      bool
	DeviceBackend     string
	RAMEstimateMB     int
	AllowedHeadGroups string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// RPCMemberSpecGPU is one GPU a manual member serves, keyed by (SpecID,
// GPUVendor, GPUIndex); GPUVendor "" is the host's only vendor.
type RPCMemberSpecGPU struct {
	SpecID         string
	GPUVendor      string
	GPUIndex       int
	Position       int
	VRAMEstimateMB int
}

// ClusterMember is one member of a cluster head's membership
// (rpc_cluster_members), keyed and ordered by (HeadSpecID, Position) since
// migration 119: one server may serve a head more than once (one member per
// GPU vendor of a mixed host), so the server no longer names a member.
// MemberSpecID names the manual member spec; "" is an automatic
// member, whose settings (Threads, CacheEnabled, DeviceBackend, RAMEstimateMB)
// and Port live here instead. The measured and run-peak fields are usage the
// agent reported for this head; the zero time means "not yet".
type ClusterMember struct {
	HeadSpecID      string
	Position        int
	ServerID        string
	MemberSpecID    string
	Threads         int
	CacheEnabled    bool
	DeviceBackend   string
	RAMEstimateMB   int
	Port            int
	RAMMeasuredMB   int
	MeasuredAt      time.Time
	Stale           bool
	RunPeakRAMMB    int
	RunHeadInstance int
	RunStartedAt    time.Time
}

// ClusterMemberGPU is one GPU of a membership row (rpc_cluster_member_gpus),
// keyed by (HeadSpecID, MemberPosition, GPUVendor, GPUIndex); it belongs to
// the member at MemberPosition and disappears with it. ServerID is that
// member's server, kept and written alongside (a writer must pass the same
// server as the member's, see SetClusterMembers).
type ClusterMemberGPU struct {
	HeadSpecID     string
	MemberPosition int
	ServerID       string
	GPUVendor      string
	GPUIndex       int
	Position       int
	VRAMEstimateMB int
	VRAMMeasuredMB int
	RunPeakVRAMMB  int
}

// RPCSession records that head instance Instance of HeadSpecID used
// MemberServerID from Since; Until is nil while the session is open.
type RPCSession struct {
	HeadSpecID     string
	Instance       int
	MemberServerID string
	Since          time.Time
	Until          *time.Time
}

// RPCClusterStore persists llama.cpp RPC cluster members, membership and
// sessions (migration 104).
type RPCClusterStore interface {
	// UpsertRPCMemberSpec inserts or updates the manual member spec by ID,
	// keeping CreatedAt on update. An unknown ServerID is ErrNotFound.
	UpsertRPCMemberSpec(ctx context.Context, s RPCMemberSpec) error
	// RPCMemberSpecByID returns the spec; ok is false when it does not exist.
	RPCMemberSpecByID(ctx context.Context, id string) (RPCMemberSpec, bool, error)
	// RPCMemberSpecsByServer lists serverID's member specs ordered by ID.
	// Always non-nil.
	RPCMemberSpecsByServer(ctx context.Context, serverID string) ([]RPCMemberSpec, error)
	// DeleteRPCMemberSpec removes the spec and its GPU rows; ErrNotFound when
	// it does not exist.
	DeleteRPCMemberSpec(ctx context.Context, id string) error
	// SetRPCMemberSpecGPUs atomically replaces specID's GPU rows. An unknown
	// spec is ErrNotFound, a duplicate (GPUVendor, GPUIndex) ErrConflict.
	SetRPCMemberSpecGPUs(ctx context.Context, specID string, gpus []RPCMemberSpecGPU) error
	// RPCMemberSpecGPUs lists specID's GPU rows ordered by position, then
	// vendor and index. Always non-nil.
	RPCMemberSpecGPUs(ctx context.Context, specID string) ([]RPCMemberSpecGPU, error)
	// ReplaceRPCMemberSpec is UpsertRPCMemberSpec and SetRPCMemberSpecGPUs
	// in one transaction: the spec and exactly gpus as its GPU rows are
	// stored together, or nothing is. An unknown ServerID is ErrNotFound, a
	// duplicate (GPUVendor, GPUIndex) ErrConflict.
	ReplaceRPCMemberSpec(ctx context.Context, s RPCMemberSpec, gpus []RPCMemberSpecGPU) error
	// SetClusterMembers atomically replaces every membership row (and its GPU
	// rows) of headSpecID. Carrying measured fields over per (member, vendor,
	// index) is the caller's job. Each GPU row names its member by
	// MemberPosition and carries that member's ServerID; a GPU row without a
	// member of that position and server in members, an unknown head or an
	// unknown member server is ErrNotFound. A duplicate position, a duplicate
	// (member position, vendor, index), or a manual member spec already used
	// by another membership row is ErrConflict. One server may hold several
	// members of a head.
	SetClusterMembers(ctx context.Context, headSpecID string, members []ClusterMember, gpus []ClusterMemberGPU) error
	// SetClusterMembersIf is SetClusterMembers, but only while the stored
	// rows still carry what the caller read them as: exactly the membership
	// rows of expect (by position) with the same RAMMeasuredMB, Stale,
	// RunPeakRAMMB, RunHeadInstance and RunStartedAt, and exactly the GPU
	// rows of expectGPUs (by member position, vendor and index) with the same
	// VRAMMeasuredMB and RunPeakVRAMMB. A usage write, a run begun or ended, or any other
	// rewrite since then makes it store nothing and report applied false, so
	// a caller that carries measured values over never writes back an older
	// read of them. MeasuredAt is not compared: it only moves with the
	// values. Errors are SetClusterMembers'.
	SetClusterMembersIf(ctx context.Context, headSpecID string, expect []ClusterMember, expectGPUs []ClusterMemberGPU, members []ClusterMember, gpus []ClusterMemberGPU) (applied bool, err error)
	// ClusterMembers returns headSpecID's membership ordered by position and
	// its GPU rows ordered by member position, position, vendor, index. Both
	// always non-nil.
	ClusterMembers(ctx context.Context, headSpecID string) ([]ClusterMember, []ClusterMemberGPU, error)
	// ClusterMembershipsByServer is the reverse index: every membership row
	// whose member is serverID, ordered by head spec ID. Always non-nil.
	ClusterMembershipsByServer(ctx context.Context, serverID string) ([]ClusterMember, error)
	// ClusterMemberBySpec returns the membership row that uses the manual
	// member spec; ok is false when none does.
	ClusterMemberBySpec(ctx context.Context, memberSpecID string) (ClusterMember, bool, error)
	// UpdateClusterMemberUsage writes the measured fields (RAMMeasuredMB,
	// MeasuredAt, Stale, RunPeakRAMMB) of the existing membership row m
	// (addressed by m.HeadSpecID and m.Position) and the measured fields
	// (VRAMMeasuredMB, RunPeakVRAMMB) of each given GPU row of that member
	// (addressed by m.Position, GPUVendor and GPUIndex), but only while the stored row is still in the run the caller read:
	// its run_started_at equals m.RunStartedAt (the zero time matches no run).
	// It never writes the run identity (RunStartedAt, RunHeadInstance). A
	// membership rewrite in between that reset the run -- a change of the
	// distribution, which also marks the values stale -- makes it write
	// nothing and report applied false, so a value read before that rewrite
	// is never written back over it. A missing row is ErrNotFound; a GPU row
	// that does not exist is skipped.
	UpdateClusterMemberUsage(ctx context.Context, m ClusterMember, gpus []ClusterMemberGPU) (applied bool, err error)
	// BeginClusterMemberRun stamps every membership row of headSpecID with a
	// new run (RunStartedAt = startedAt, RunHeadInstance = headInstance) and
	// clears the run peaks of the rows and their GPU rows.
	BeginClusterMemberRun(ctx context.Context, headSpecID string, startedAt time.Time, headInstance int) error
	// EndClusterMemberRun clears the run of headSpecID's membership row at
	// position (RunStartedAt, RunHeadInstance and the run peaks of the row
	// and its GPU rows) when the row is in the run that started at
	// startedAt; ended reports whether it was. A missing row is ErrNotFound.
	EndClusterMemberRun(ctx context.Context, headSpecID string, position int, startedAt time.Time) (ended bool, err error)
	// OpenRPCSession appends an open session.
	OpenRPCSession(ctx context.Context, s RPCSession) error
	// CloseRPCSessions sets Until on every open session of (headSpecID,
	// instance, memberServerID); closing none is not an error.
	CloseRPCSessions(ctx context.Context, headSpecID string, instance int, memberServerID string, until time.Time) error
	// RPCSessionsAt lists the sessions of (headSpecID, instance) in force at
	// at: Since <= at and (Until nil or Until >= at), ordered by Since, then
	// member server ID. Always non-nil.
	RPCSessionsAt(ctx context.Context, headSpecID string, instance int, at time.Time) ([]RPCSession, error)
	// OpenRPCSessionsByMember lists the open sessions (Until nil) on
	// memberServerID, of every head and instance, ordered by head spec ID,
	// then instance, then Since. Always non-nil.
	OpenRPCSessionsByMember(ctx context.Context, memberServerID string) ([]RPCSession, error)
	// OpenRPCSessions lists every open session (Until nil), ordered by member
	// server ID, then head spec ID, instance and Since. Always non-nil.
	OpenRPCSessions(ctx context.Context) ([]RPCSession, error)
	// PruneRPCSessions deletes every closed session whose Until is before
	// before; an open session is never pruned. Sessions are kept like
	// telemetry: the telemetry retention loop calls it with its cutoff.
	PruneRPCSessions(ctx context.Context, before time.Time) error
}

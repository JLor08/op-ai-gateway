// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import "time"

const (
	UserStatusActive   = "active"
	UserStatusDisabled = "disabled"
	UserStatusInvited  = "invited"

	TokenStatusActive   = "active"
	TokenStatusDisabled = "disabled"
	TokenStatusExpired  = "expired"

	// TokenKindUser / TokenKindService distinguish a normal user-owned token
	// (UserID set, ServiceID empty) from a service token (ServiceID set,
	// UserID empty) — see routing.Service (Phase 1 service accounts).
	TokenKindUser    = "user"
	TokenKindService = "service"

	// User-group tiers and membership states.
	GroupTierSystem = "system"
	GroupTierAdmin  = "admin"
	GroupTierUser   = "user"

	GroupStateMember  = "member"
	GroupStateInvited = "invited"

	// Fixed, well-known ids for the migration-seeded default groups so the
	// seed is idempotent and the two groups are referenceable.
	DefaultSystemGroupID = "ugrp_default_system"
	DefaultAdminGroupID  = "ugrp_default_admin"
)

// UserGroup is one node in the system→admin→user group tree.
type UserGroup struct {
	ID            string
	Tier          string
	Name          string
	ParentGroupID string // "" for system tier (NULL in DB)
	OwnerUserID   string // "" for system tier + migration defaults (NULL in DB)
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// UserGroupMembership is a content/peer membership row.
type UserGroupMembership struct {
	GroupID   string
	UserID    string
	State     string // GroupStateMember | GroupStateInvited
	InvitedBy string // "" unless an invitation (user tier)
	CreatedAt time.Time
}

// UserGroupManagerPerm is a co-manager row's per-permission flags
// (per-Admin-Group co-manager permissions, spec 2026-08-10 + Phase B
// 2026-08-10 + Phase C 2026-08-10 + Resource Groups Phase 1 2026-08-11):
// CanManageUsers gates managing the group's users, CanManageGroup gates
// managing the group itself (rename/members/etc), CanManageServers gates
// managing the AI-servers linked to the group's admin tier (Phase B),
// CanManageServices gates managing the services linked to the group's admin
// tier (Phase C), CanManageResources gates managing the resources linked to
// the group's admin tier (Resource Groups Phase 1), CanManageVendorAccounts
// gates managing the vendor accounts shared with the group's admin tier
// (shared vendor accounts via resource groups, #183). A row inserted by
// SetUserGroupManager defaults all six to true via the column default
// (migration v48 for the first two, v49 for CanManageServers, v51 for
// CanManageServices, v53 for CanManageResources, v90 for
// CanManageVendorAccounts) — today's "a co-manager can do everything"
// behavior, preserved byte-for-byte until a caller narrows them via
// SetUserGroupManagerPermissions.
type UserGroupManagerPerm struct {
	UserID                  string
	CanManageUsers          bool
	CanManageGroup          bool
	CanManageServers        bool
	CanManageServices       bool
	CanManageResources      bool
	CanManageVendorAccounts bool
	// CanManageStorageServers gates managing the storage-role servers linked
	// to the group's admin tier (migration 126). Unlike the six flags above it
	// defaults to false: a new write right is granted explicitly.
	CanManageStorageServers bool
}

// Project groups work across people; users + user-groups are assigned to it,
// and a member may attach their own API tokens to it (usage attribution).
type Project struct {
	ID          string
	Name        string
	Description string
	OwnerUserID string // "" only via ON DELETE SET NULL of a removed user, OR always "" for a coupled project (owner derived from the coupled group)
	// CoupledGroupID, when non-empty, couples the project to exactly one
	// user-group: no individual members, owner = the group's owner (derived on
	// read). "" for a normal project. FK -> user_groups(id) ON DELETE SET NULL.
	CoupledGroupID string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type User struct {
	ID                string
	Email             string
	DisplayName       string
	Role              string
	Status            string
	PreferredLanguage string
	// ChatLogCommunication / ChatSecret are the token-less session-chat capture
	// flags carried on the user profile (Feature 5). They mirror the api_tokens
	// log_communication / secret flags and feed the session principal.
	ChatLogCommunication bool
	ChatSecret           bool
	// ChatVendorAccess is the token-less chat session's vendor-access policy in
	// the api_tokens.vendor_provider_access JSON encoding. '' means unset (all
	// own accounts, groups included); see ChatSessionVendorAccess.
	ChatVendorAccess  string
	TOTPSecret        string
	TOTPPendingSecret string
	TOTPEnabled       bool
	TOTPConfirmedAt   *time.Time
	PasswordHash      string
	PasswordSetAt     *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type TokenRecord struct {
	ID            string
	UserID        string
	Name          string
	SecretHash    string
	SecretPrefix  string
	Status        string
	Scopes        string
	ExpiresAt     *time.Time
	LastUsedAt    *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	ModelOverride string
	// ModelOverrideMap is the per-requested-model override map (requested -> gateway
	// model), stored as a JSON object string in the api_tokens.model_override_map
	// column. Empty string = no per-model entries. ModelOverride stays the catch-all.
	ModelOverrideMap string
	// VendorProviderAccess is the per-token vendor-account (Anbieter) access policy,
	// stored as a JSON object string in api_tokens.vendor_provider_access.
	// "" = the strict default (no vendor access). Decoded/encoded at the edges by
	// DecodeVendorAccess / EncodeVendorAccess.
	VendorProviderAccess string
	LogCommunication     bool
	Secret               bool
	// ServiceID / Kind identify a SERVICE token (Kind==TokenKindService): it
	// belongs to a routing.Service, not a user — UserID is then empty and
	// ServiceID is the owning service's id. Kind==""/TokenKindUser is a normal
	// user token (ServiceID empty). A row's kind/service association is set
	// once at creation and never changes.
	ServiceID string
	Kind      string
	// ProjectID is the optional project this token is attached to for usage
	// attribution ("" = no project; nullable FK in DB, ON DELETE SET NULL).
	ProjectID string
	// ServerOverride is the id of an AI-server this token forces every request
	// onto, bypassing provisioning/affinity/maintenance-status ("" = no
	// override; see the server-override design). ServerOverrideForceUnreachable,
	// when true, allows the override to route even to an unhealthy/unreachable
	// server (else an unhealthy override server is refused).
	ServerOverride                 string
	ServerOverrideForceUnreachable bool
	// LastUsedModel is the gateway model or group name of this token's last
	// SUCCESSFULLY ROUTED request ("" = none yet). Kept for every token, not
	// only those using the redirect below, because the token list shows it.
	LastUsedModel string
	// UnknownModelRedirect turns on the unknown-model redirect: a requested
	// model that does not apply falls back to LastUsedModel, then to
	// UnknownModelFallback. An exact override row and the catch-all both win
	// over it.
	UnknownModelRedirect bool
	// UnknownModelRedirectBlocked widens what counts as "does not apply": with
	// it, a model that exists but this token may not use (allowlist, resource
	// group visibility) is redirected too, instead of being refused.
	UnknownModelRedirectBlocked bool
	// UnknownModelFallback is the model or group used when LastUsedModel is
	// empty or no longer offered ("" = none, the request then fails as before).
	UnknownModelFallback string
	// ClaudeModelAliases is the opt-in (default false) that auto-exposes this
	// token's eligible local models and groups under stable
	// `anthropic-local-<hash>` ids, so Claude-compatible clients that filter
	// model ids by family can still select them. Stored as
	// api_tokens.claude_model_aliases; off means no behaviour change.
	ClaudeModelAliases bool
	// ClaudeEffortCompatibility (api_tokens.claude_effort_compatibility) is
	// retired: no effect since per-model reasoning levels, kept stored and
	// returned for API compatibility. Nothing on the request path reads it.
	ClaudeEffortCompatibility bool
	// DecisionsConfidenceNormalize is the opt-in (default false) that makes the
	// gateway recompute `confidence` on a /v1/decisions answer for this token
	// (ADR-098). Stored as api_tokens.decisions_confidence_normalize; off means
	// no behaviour change. Ungated, like ClaudeModelAliases.
	DecisionsConfidenceNormalize bool
	// ClaudeCodeUsageDisplay is the opt-in (default false) that gives the
	// token's secret the Claude Code shape (a JWT-looking prefix around the
	// opaigw_ secret) so Claude Code shows the usage limits. Stored as
	// api_tokens.claude_code_usage_display. It changes only through secret
	// rotation (RotateUserTokenSecret): UpdateTokenMetadata never writes it,
	// because the secret has to change with it.
	ClaudeCodeUsageDisplay bool
	// SendUsageLimits is the opt-in (default false) that lets the gateway send
	// its usage-limit headers to a coding client on this token (#420). Stored
	// as api_tokens.send_usage_limits; ungated and editable through
	// UpdateTokenMetadata.
	SendUsageLimits bool
	// CodexModelSwitchPrompt is the opt-in (default false) that lets the Codex
	// CLI show its model-switch popup for this token (#420). Stored as
	// api_tokens.codex_model_switch_prompt; ungated, like SendUsageLimits.
	CodexModelSwitchPrompt bool
	// DecisionsEmulation is the opt-in (default false) that lets this token use
	// the emulated decision endpoints on an OpenAI subscription vendor account
	// (#380). Stored as api_tokens.decisions_emulation; ungated and editable
	// through UpdateTokenMetadata.
	DecisionsEmulation bool
}

// UserUIPreference is one per-user UI preference: an opaque JSON value stored
// under a string key at the user profile. It mirrors the system_settings
// key/value store but is scoped to a single user.
type UserUIPreference struct {
	UserID    string
	Key       string
	ValueJSON string
	UpdatedAt time.Time
}

type Session struct {
	ID            string
	UserID        string
	SecretHash    string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	LastSeenAt    time.Time
	ElevatedUntil time.Time
}

type SetPasswordToken struct {
	ID         string
	UserID     string
	SecretHash string
	ExpiresAt  time.Time
	UsedAt     *time.Time
	CreatedAt  time.Time
}
